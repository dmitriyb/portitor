package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dmitriyb/portitor/internal/queue"
)

// queueFixture is a registry repo with a landing_queue block, its bare mirror
// dir, and a fake gh whose PR states are files the test rewrites.
type queueFixture struct {
	t      *testing.T
	bare   string
	states string
	log    string
	merger string
	impl   string
}

func newQueueFixture(t *testing.T, landingQueue string) *queueFixture {
	t.Helper()
	f := &queueFixture{t: t,
		merger: "SHA256:" + strings.Repeat("M", 43),
		impl:   "SHA256:" + strings.Repeat("I", 43)}
	reposDir, root, bin := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PORTITOR_REPOS_DIR", reposDir)
	t.Setenv("PORTITOR_REPO_ROOT", root)
	f.bare = filepath.Join(root, "r.git")
	if err := os.Mkdir(f.bare, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"format_version":1,"default_branch":"main","upstream_slug":"o/r",` +
		`"roles":{"` + f.merger + `":"merger","` + f.impl + `":"implementer"},` +
		`"action_roles":{"register":["merger"],"merge":["merger"]}` + landingQueue + `}`
	if err := os.WriteFile(filepath.Join(reposDir, "r.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	f.states = t.TempDir()
	f.log = filepath.Join(bin, "calls")
	script := `#!/bin/sh
printf '%s\n' "$*" >>'` + f.log + `'
case "$*" in
  "pr view "*" --json state,headRefName,headRefOid -R o/r") cat '` + f.states + `'/"$3" ;;
  "pr view "*" --json reviewDecision,mergeStateStatus,headRefName,headRefOid -R o/r") echo '{"mergeStateStatus":"CLEAN","headRefName":"feat","headRefOid":"abc"}' ;;
  "pr merge "*) ;;
  *) echo "fake gh: unexpected $*" >&2; exit 9 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

func (f *queueFixture) setState(pr int, state string) {
	f.t.Helper()
	body := `{"state":"` + state + `","headRefName":"feat-` + strconv.Itoa(pr) + `","headRefOid":"abc"}`
	if err := os.WriteFile(filepath.Join(f.states, strconv.Itoa(pr)), []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *queueFixture) run(fp, act string, pr int, leave bool) (int, string, string) {
	f.t.Helper()
	var out, errb bytes.Buffer
	code := prRun(fp, []string{act}, prOptions{Repo: "r", PR: pr, Leave: leave}, strings.NewReader(""), &out, &errb)
	return code, out.String(), errb.String()
}

// register runs register as the merger and decodes its answer.
func (f *queueFixture) register(pr int, leave bool) queue.Status {
	f.t.Helper()
	code, out, errs := f.run(f.merger, "register", pr, leave)
	if code != 0 {
		f.t.Fatalf("register %d (leave=%v) = %d: %s", pr, leave, code, errs)
	}
	var st queue.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		f.t.Fatalf("register output %q: %v", out, err)
	}
	return st
}

func (f *queueFixture) calls() string {
	b, _ := os.ReadFile(f.log)
	return string(b)
}

func TestRegisterOrdersTheQueue(t *testing.T) {
	f := newQueueFixture(t, `,"landing_queue":{}`)
	for _, pr := range []int{3, 4, 5, 6, 7} {
		f.setState(pr, "OPEN")
	}

	if st := f.register(3, false); st != (queue.Status{PR: 3, Position: 0, Head: 3, Length: 1, LeaseSeconds: 120}) {
		t.Fatalf("first register = %+v", st)
	}
	if st := f.register(4, false); st.Position != 1 || st.Head != 3 || st.Length != 2 {
		t.Fatalf("second register = %+v", st)
	}
	if st := f.register(3, false); st.Position != 0 || st.Length != 2 {
		t.Fatalf("re-register must refresh without reordering: %+v", st)
	}
	q, err := queue.Read(f.bare)
	if err != nil || len(q.Entries) != 2 || q.Entries[0].HeadRef != "feat-3" {
		t.Fatalf("queue file = %+v, %v", q, err)
	}

	t.Run("a role not granted register is refused", func(t *testing.T) {
		code, _, errs := f.run(f.impl, "register", 5, false)
		if code == 0 || !strings.Contains(errs, `may not "register"`) {
			t.Fatalf("implementer register = %d: %s", code, errs)
		}
	})
	t.Run("a closed PR cannot register", func(t *testing.T) {
		f.setState(5, "CLOSED")
		code, _, errs := f.run(f.merger, "register", 5, false)
		if code == 0 || !strings.Contains(errs, "only an open PR can register") {
			t.Fatalf("closed register = %d: %s", code, errs)
		}
	})
	t.Run("a non-head PR cannot merge", func(t *testing.T) {
		code, _, errs := f.run(f.merger, "merge", 4, false)
		if code == 0 || !strings.Contains(errs, "PR #4 is at position 1 of the landing queue; the head is PR #3") {
			t.Fatalf("non-head merge = %d: %s", code, errs)
		}
		if strings.Contains(f.calls(), "pr merge") {
			t.Fatalf("a refused merge called gh pr merge:\n%s", f.calls())
		}
	})
	t.Run("the head merges and the next PR becomes head", func(t *testing.T) {
		code, _, errs := f.run(f.merger, "merge", 3, false)
		if code != 0 || !strings.Contains(f.calls(), "pr merge 3") {
			t.Fatalf("head merge = %d: %s\ncalls:\n%s", code, errs, f.calls())
		}
		if q, err := queue.Read(f.bare); err != nil || len(q.Entries) != 1 || q.Entries[0].PR != 4 {
			t.Fatalf("a merged head must leave the queue file: %+v, %v", q, err)
		}
		f.setState(3, "MERGED")
		if st := f.register(4, false); st.Position != 0 || st.Length != 1 {
			t.Fatalf("after the head merged, register 4 = %+v", st)
		}
	})
	t.Run("a PR merged or closed outside portitor drops out", func(t *testing.T) {
		f.register(6, false)
		f.register(7, false)
		f.setState(4, "MERGED")
		f.setState(6, "CLOSED")
		if st := f.register(7, false); st.Position != 0 || st.Length != 1 {
			t.Fatalf("register 7 after 4 merged and 6 closed = %+v", st)
		}
	})
	t.Run("leave frees the head at once", func(t *testing.T) {
		f.setState(8, "OPEN")
		if st := f.register(8, false); st.Position != 1 {
			t.Fatalf("register 8 = %+v", st)
		}
		if st := f.register(7, true); st.Position != -1 || st.Head != 8 {
			t.Fatalf("leave 7 = %+v", st)
		}
		if st := f.register(8, false); st.Position != 0 {
			t.Fatalf("after 7 left, register 8 = %+v", st)
		}
	})
	t.Run("a head whose lease lapsed is refused the merge", func(t *testing.T) {
		if _, err := queue.Update(f.bare, func(q *queue.State) error {
			for i := range q.Entries {
				q.Entries[i].Refreshed = time.Now().Add(-time.Hour)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		code, _, errs := f.run(f.merger, "merge", 8, false)
		if code == 0 || !strings.Contains(errs, "PR #8 is not registered in the landing queue, which is empty") {
			t.Fatalf("lapsed-lease merge = %d: %s", code, errs)
		}
	})
}

func TestRegisterNeedsTheBlock(t *testing.T) {
	f := newQueueFixture(t, "")
	f.setState(3, "OPEN")
	if code, _, errs := f.run(f.merger, "register", 3, false); code == 0 || !strings.Contains(errs, "no landing_queue block") {
		t.Fatalf("register without the block = %d: %s", code, errs)
	}
	// Without the block a merge has no queue precondition, as on v0.4.0.
	if code, _, errs := f.run(f.merger, "merge", 3, false); code != 0 {
		t.Fatalf("merge without the block = %d: %s", code, errs)
	}
	if code, _, _ := f.run(f.merger, "merge", 3, true); code != 2 {
		t.Fatalf("--leave on merge = %d, want a usage error", code)
	}
}

// An entry GitHub cannot answer for blocks nobody it does not stand ahead of,
// and --leave reads GitHub not at all.
func TestUnanswerableEntryDoesNotWedgeTheQueue(t *testing.T) {
	f := newQueueFixture(t, `,"landing_queue":{}`)
	f.setState(10, "OPEN")
	f.register(10, false)
	// 99 lapsed ahead of 10, 98 live behind it; the fake gh has no state for
	// either, so reading them fails.
	if _, err := queue.Update(f.bare, func(q *queue.State) error {
		old := time.Now().Add(-time.Hour)
		q.Entries = append([]queue.Entry{{PR: 99, HeadRef: "x", Registered: old, Refreshed: old}}, q.Entries...)
		q.Entries = append(q.Entries, queue.Entry{PR: 98, HeadRef: "y", Registered: time.Now(), Refreshed: time.Now()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st := f.register(10, false); st.Position != 0 || st.Length != 2 {
		t.Fatalf("register 10 = %+v", st)
	}
	if strings.Contains(f.calls(), "pr view 99") || strings.Contains(f.calls(), "pr view 98") {
		t.Fatalf("read GitHub for an entry not ahead of the caller:\n%s", f.calls())
	}
	if err := os.Remove(f.log); err != nil {
		t.Fatal(err)
	}
	if st := f.register(10, true); st.Position != -1 || st.Head != 98 {
		t.Fatalf("leave 10 = %+v", st)
	}
	if strings.Contains(f.calls(), "pr view") {
		t.Fatalf("--leave read GitHub:\n%s", f.calls())
	}
}
