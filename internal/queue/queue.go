// Package queue holds the landing queue's durable state: one file per
// repository inside its bare mirror, replaced atomically under a flock, one
// entry per registered PR (spec/action/arch_action.md, "The landing queue").
// The order and every lease are re-derived from the file and a clock on each
// read; nothing is carried in a process.
package queue

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/dmitriyb/portitor/internal/flock"
)

const (
	// FileName is the state file inside the bare mirror.
	FileName = "portitor-landing-queue.json"
	// LockName is the flock writers take beside it; readers never take it.
	LockName = "portitor-landing-queue.lock"
	// DefaultLeaseSeconds applies when landing_queue.lease_seconds is absent.
	DefaultLeaseSeconds = 120
	// MaxLeaseSeconds is the largest lease a time.Duration holds.
	MaxLeaseSeconds = math.MaxInt64 / int64(time.Second)
	// lockTimeout bounds a writer's wait: the lock covers only a local
	// read-modify-write, never a network call.
	lockTimeout = 10 * time.Second
)

// Config is the repo config's landing_queue block. Absent (nil) means no queue,
// no merge precondition, and no mechanical-merge rule.
type Config struct {
	// LeaseSeconds is the lease length; nil means DefaultLeaseSeconds, and a
	// present value must be positive (config.Validate).
	LeaseSeconds *int `json:"lease_seconds"`
	// MechanicalMerge lets a merge_signers key sign a merge the gate reproduces.
	MechanicalMerge bool `json:"mechanical_merge"`
	// MergeSigners is the allowed-signers file of landing keys — a
	// gate-integrity path, never overridden from the environment.
	MergeSigners string `json:"merge_signers"`
}

// Lease returns the effective lease length.
func (c *Config) Lease() time.Duration {
	if c == nil || c.LeaseSeconds == nil {
		return DefaultLeaseSeconds * time.Second
	}
	return time.Duration(*c.LeaseSeconds) * time.Second
}

// Entry is one registered PR.
type Entry struct {
	PR         int       `json:"pr"`
	HeadRef    string    `json:"head_ref"`
	Registered time.Time `json:"registered"`
	Refreshed  time.Time `json:"refreshed"`
}

// State is the whole file: entries in registration order.
type State struct {
	Entries []Entry `json:"entries"`
}

// Path is the state file of the bare mirror at dir.
func Path(dir string) string { return filepath.Join(dir, FileName) }

// Read loads the state without the lock: writers replace the file by rename,
// so a reader sees one complete version. An absent file is an empty queue.
func Read(dir string) (State, error) {
	var s State
	b, err := os.ReadFile(Path(dir))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("read landing queue: %w", err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("parse landing queue %s: %w", Path(dir), err)
	}
	return s, nil
}

// Update takes the lock, re-reads the state, applies fn, and writes the result
// atomically. It returns the state as written.
func Update(dir string, fn func(*State) error) (State, error) {
	release, err := flock.AcquireTimeout(filepath.Join(dir, LockName), lockTimeout)
	if err != nil {
		return State{}, err
	}
	defer release()
	s, err := Read(dir)
	if err != nil {
		return State{}, err
	}
	if err := fn(&s); err != nil {
		return State{}, err
	}
	if err := write(dir, s); err != nil {
		return State{}, err
	}
	return s, nil
}

func write(dir string, s State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encode landing queue: %w", err)
	}
	tmp, err := os.CreateTemp(dir, FileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("write landing queue: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("write landing queue: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write landing queue: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write landing queue: %w", err)
	}
	if err := os.Rename(tmp.Name(), Path(dir)); err != nil {
		return fmt.Errorf("write landing queue: %w", err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("write landing queue: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("write landing queue: %w", err)
	}
	return nil
}

// Prune drops entries whose lease lapsed at now, and those whose PR number is
// in gone (merged or closed, as the caller read from GitHub).
func (s *State) Prune(now time.Time, lease time.Duration, gone map[int]bool) {
	kept := s.Entries[:0]
	for _, e := range s.Entries {
		if gone[e.PR] || !live(e, now, lease) {
			continue
		}
		kept = append(kept, e)
	}
	s.Entries = kept
}

// Live returns the entries with a live lease at now, in order; the first is
// the head. It does not modify s.
func (s State) Live(now time.Time, lease time.Duration) []Entry {
	var out []Entry
	for _, e := range s.Entries {
		if live(e, now, lease) {
			out = append(out, e)
		}
	}
	return out
}

func live(e Entry, now time.Time, lease time.Duration) bool {
	return now.Before(e.Refreshed.Add(lease))
}

// Register appends pr, or refreshes its lease (and head ref) in place.
func (s *State) Register(pr int, headRef string, now time.Time) {
	for i := range s.Entries {
		if s.Entries[i].PR == pr {
			s.Entries[i].Refreshed = now
			s.Entries[i].HeadRef = headRef
			return
		}
	}
	s.Entries = append(s.Entries, Entry{PR: pr, HeadRef: headRef, Registered: now, Refreshed: now})
}

// Remove drops pr's entry, if any.
func (s *State) Remove(pr int) {
	kept := s.Entries[:0]
	for _, e := range s.Entries {
		if e.PR != pr {
			kept = append(kept, e)
		}
	}
	s.Entries = kept
}

// Status is the register verb's answer, and the merge precondition's input.
type Status struct {
	PR           int `json:"pr"`
	Position     int `json:"position"` // 0 is the head; -1 is absent
	Head         int `json:"head"`     // the head's PR number; 0 for an empty queue
	Length       int `json:"length"`
	LeaseSeconds int `json:"lease_seconds"`
}

// StatusOf reports pr's place among the live entries at now.
func (s State) StatusOf(pr int, now time.Time, lease time.Duration) Status {
	entries := s.Live(now, lease)
	st := Status{PR: pr, Position: -1, Length: len(entries), LeaseSeconds: int(lease / time.Second)}
	if len(entries) > 0 {
		st.Head = entries[0].PR
	}
	for i, e := range entries {
		if e.PR == pr {
			st.Position = i
			break
		}
	}
	return st
}
