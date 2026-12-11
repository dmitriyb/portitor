// Package flock is portitor's bounded exclusive advisory file lock, shared by
// every per-repo serialization (mirror refresh, provisioning, the landing queue).
package flock

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

// AcquireTimeout takes an exclusive advisory flock on path (created if
// absent, 0600), bounded by timeout. flock(2) has no built-in timeout, so the
// blocking acquire races in a goroutine against a timer: on timeout this
// returns immediately with an error, WITHOUT stopping the goroutine — it is
// left blocked on LOCK_EX (and f stays open) until the current holder
// releases, at which point the acquire silently succeeds into a value
// nothing reads and f is never closed here (reclaimed only when the process
// exits, or whenever the GC finalizer happens to close the now-unreferenced
// *os.File). That leak is safe ONLY because every caller is a one-shot
// portitor process — one per SSH connection or hook run — that exits soon
// after; the leaked fd and goroutine die with it. Reusing
// this helper from a long-lived process would leak a real fd and goroutine
// per timeout and must not be done without adding cancellation.
func AcquireTimeout(path string, timeout time.Duration) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	acquired := make(chan error, 1)
	go func() { acquired <- syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }()
	select {
	case err := <-acquired:
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		return func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		}, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("lock %s: timed out after %s waiting for the current holder", path, timeout)
	}
}
