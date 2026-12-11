# The landing queue's state

The landing queue (spec/action/arch_action.md, *The landing queue*) is state the gate owns: the
action API writes it, and `pre-receive` reads it to decide a landing merge (`arch_pre_receive.md`,
*landing-merge-not-mechanical*). `internal/queue` holds it, with the `landing_queue` config type
both sides read (`arch_config.md`).

## The file

One file per repository, `portitor-landing-queue.json` inside the bare mirror, holds the entries in
registration order, one per PR: number, head ref, registration time, last lease refresh. An absent
file is an empty queue.

- **Writers** take the flock `portitor-landing-queue.lock` beside it (bounded wait), re-read the
  file, apply their change, and replace the file atomically: a temp file in the same directory,
  fsync, rename, then fsync of the directory.
- **Readers** never take the lock. A rename replaces the file whole, so a reader — the gate in
  `pre-receive` — sees one complete version.

## Re-derivation

Nothing is carried in a process; the file, a clock and GitHub are the whole state, so a restarted
gate rebuilds nothing.

- An entry is **live** while `now < last refresh + lease`, the lease being
  `landing_queue.lease_seconds` (default 120). The head is the first live entry; a PR's position
  is its index among the live entries, `-1` when it has none.
- Every `register` and `merge` first reads GitHub for the live entries **ahead of** the caller's
  PR — the only ones that decide its position — and, under the lock, drops the lapsed entries and
  the ones GitHub reported merged or closed. `register --leave` reads GitHub for none. A merged or
  closed entry behind the caller stays until it lapses or a later caller stands behind it; an entry
  GitHub cannot answer for blocks only the callers behind it, and never `--leave`. GitHub is read
  before the lock is taken, so the lock covers only a local read-modify-write.
- `register` appends an absent PR, or refreshes a present one's lease and head ref in place;
  `--leave` removes it; a successful `merge` removes its entry. A failed removal after a merge
  heals: the next caller behind it reads the PR as merged and drops it.
- The gate reads the file only and decides liveness by the clock; it does not call GitHub, so a
  head merged outside portitor stays head for the gate until its lease lapses.
