package queue

import (
	"os"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

const lease = 120 * time.Second

func TestStatusOfOrderAndHead(t *testing.T) {
	var s State
	s.Register(7, "feat/a", t0)
	s.Register(9, "feat/b", t0.Add(time.Second))
	now := t0.Add(2 * time.Second)

	st0 := s.StatusOf(7, now, lease)
	if st0.Position != 0 || st0.Head != 7 || st0.Length != 2 || st0.LeaseSeconds != 120 || st0.PR != 7 {
		t.Fatalf("first PR status = %+v", st0)
	}
	st1 := s.StatusOf(9, now, lease)
	if st1.Position != 1 || st1.Head != 7 || st1.Length != 2 {
		t.Fatalf("second PR status = %+v", st1)
	}
	if got := s.StatusOf(9, now, 30*time.Second).LeaseSeconds; got != 30 {
		t.Fatalf("LeaseSeconds = %d, want 30", got)
	}
}

func TestRegisterRefreshesInPlace(t *testing.T) {
	var s State
	s.Register(7, "feat/a", t0)
	s.Register(9, "feat/b", t0.Add(time.Second))
	later := t0.Add(time.Minute)
	s.Register(7, "feat/a-renamed", later)

	if len(s.Entries) != 2 || s.Entries[0].PR != 7 || s.Entries[1].PR != 9 {
		t.Fatalf("order changed: %+v", s.Entries)
	}
	e := s.Entries[0]
	if !e.Refreshed.Equal(later) {
		t.Fatalf("Refreshed = %v, want %v", e.Refreshed, later)
	}
	if !e.Registered.Equal(t0) {
		t.Fatalf("Registered = %v, want %v (unchanged)", e.Registered, t0)
	}
	if e.HeadRef != "feat/a-renamed" {
		t.Fatalf("HeadRef = %q, want refreshed value", e.HeadRef)
	}
}

func TestPrune(t *testing.T) {
	var s State
	s.Register(1, "a", t0)                    // lapses: refreshed at t0, now = t0+lease
	s.Register(2, "b", t0.Add(time.Second))   // live
	s.Register(3, "c", t0.Add(2*time.Second)) // gone
	s.Register(4, "d", t0.Add(3*time.Second)) // live
	now := t0.Add(lease)                      // entry 1: Refreshed+lease == now -> lapsed
	s.Prune(now, lease, map[int]bool{3: true})

	var got []int
	for _, e := range s.Entries {
		got = append(got, e.PR)
	}
	if len(got) != 2 || got[0] != 2 || got[1] != 4 {
		t.Fatalf("after Prune entries = %v, want [2 4]", got)
	}
}

func TestLiveDoesNotModify(t *testing.T) {
	var s State
	s.Register(1, "a", t0)
	s.Register(2, "b", t0.Add(time.Minute))
	now := t0.Add(lease + time.Second) // 1 lapsed
	live := s.Live(now, lease)
	if len(live) != 1 || live[0].PR != 2 {
		t.Fatalf("Live = %+v, want only PR 2", live)
	}
	if len(s.Entries) != 2 || s.Entries[0].PR != 1 || s.Entries[1].PR != 2 {
		t.Fatalf("Live modified state: %+v", s.Entries)
	}
}

func TestStatusOfAbsentAndEmpty(t *testing.T) {
	var s State
	st := s.StatusOf(5, t0, lease)
	if st.Position != -1 || st.Head != 0 || st.Length != 0 {
		t.Fatalf("empty queue status = %+v", st)
	}
	s.Register(1, "a", t0)
	st = s.StatusOf(5, t0, lease)
	if st.Position != -1 || st.Head != 1 || st.Length != 1 {
		t.Fatalf("absent PR status = %+v", st)
	}
	// A lapsed entry is not in the queue.
	if st := s.StatusOf(1, t0.Add(lease), lease); st.Position != -1 || st.Length != 0 || st.Head != 0 {
		t.Fatalf("lapsed PR status = %+v", st)
	}
}

func TestRemoveDropsOnlyNamedPR(t *testing.T) {
	var s State
	s.Register(1, "a", t0)
	s.Register(2, "b", t0)
	s.Register(3, "c", t0)
	s.Remove(2)
	if len(s.Entries) != 2 || s.Entries[0].PR != 1 || s.Entries[1].PR != 3 {
		t.Fatalf("after Remove(2): %+v", s.Entries)
	}
	s.Remove(99)
	if len(s.Entries) != 2 {
		t.Fatalf("Remove of absent PR changed state: %+v", s.Entries)
	}
}

func TestReadAbsentFileIsEmpty(t *testing.T) {
	s, err := Read(t.TempDir())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(s.Entries) != 0 {
		t.Fatalf("entries = %+v, want none", s.Entries)
	}
}

func TestUpdateWritesAndReadReturns(t *testing.T) {
	dir := t.TempDir()
	written, err := Update(dir, func(s *State) error {
		s.Register(7, "feat/a", t0)
		s.Register(9, "feat/b", t0.Add(time.Second))
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, err := Read(dir)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got.Entries) != 2 || len(written.Entries) != 2 {
		t.Fatalf("read %+v, written %+v", got.Entries, written.Entries)
	}
	for i, e := range got.Entries {
		w := written.Entries[i]
		if e.PR != w.PR || e.HeadRef != w.HeadRef || !e.Registered.Equal(w.Registered) || !e.Refreshed.Equal(w.Refreshed) {
			t.Fatalf("entry %d: read %+v != written %+v", i, e, w)
		}
	}
	if got.Entries[0].PR != 7 || got.Entries[1].PR != 9 || got.Entries[0].HeadRef != "feat/a" {
		t.Fatalf("entries = %+v", got.Entries)
	}
}

func TestUpdateErrorLeavesFileUntouched(t *testing.T) {
	dir := t.TempDir()
	if _, err := Update(dir, func(s *State) error { s.Register(1, "a", t0); return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(dir, func(s *State) error { s.Register(2, "b", t0); return os.ErrInvalid }); err == nil {
		t.Fatal("fn error must be returned")
	}
	got, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 1 || got.Entries[0].PR != 1 {
		t.Fatalf("failed Update changed the file: %+v", got.Entries)
	}
}

func TestReadCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir); err == nil {
		t.Fatal("corrupt state file must be a Read error")
	}
	if _, err := Update(dir, func(s *State) error { return nil }); err == nil {
		t.Fatal("corrupt state file must be an Update error, not silently reset")
	}
}

func TestConcurrentUpdatesLoseNothing(t *testing.T) {
	dir := t.TempDir()
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 1; i <= n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := Update(dir, func(s *State) error {
				s.Register(i, "ref", t0)
				return nil
			})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
	}
	s, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for _, e := range s.Entries {
		seen[e.PR] = true
	}
	if len(s.Entries) != n || len(seen) != n {
		t.Fatalf("entries = %d, distinct = %d, want %d (lost update)", len(s.Entries), len(seen), n)
	}
}

func TestConfigLease(t *testing.T) {
	var nilCfg *Config
	if got := nilCfg.Lease(); got != 120*time.Second {
		t.Fatalf("nil Config lease = %v, want 120s", got)
	}
	if got := (&Config{}).Lease(); got != 120*time.Second {
		t.Fatalf("nil LeaseSeconds lease = %v, want 120s", got)
	}
	thirty := 30
	c := &Config{LeaseSeconds: &thirty}
	if got := c.Lease(); got != 30*time.Second {
		t.Fatalf("lease = %v, want 30s", got)
	}
}
