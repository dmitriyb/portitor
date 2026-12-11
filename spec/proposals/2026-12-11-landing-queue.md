# Change Proposal: a landing queue, and mechanical merges by the landing identity

## Context

Several task PRs of one epic are now implemented and reviewed at once, but they must still land
one at a time, each tested on the main it lands on. Three rules make that costly today:

- `stale-base` refuses any push whose tip does not contain the current default
  (`require_up_to_date_with_default`).
- `pr merge` requires `mergeStateStatus == CLEAN`, so a PR behind main cannot land.
- The landing identity is identity-only (`identity_only_roles`): it cannot sign commits, so
  bringing a branch up to date takes a fixer, a reopened task and a second review.

portitor already performs every merge. This change lets it also order them: a landing identity
registers its PR, and only the head of the queue may merge. The head merges the current default
into its branch, waits for CI on that result and merges. Nobody merges main into a branch that
is not about to land, and every landing is tested on the main it lands on.

### A pre-existing defect

The gate enumerates an update's new commits with `git rev-list <old>..<new>`. A merge of the
default into a feature branch therefore re-checks every commit the default gained since the
branch forked. Those commits landed through `pr merge`; GitHub made them, with a key no
`allowed_signers` lists. So on v0.4.0 such a merge, signed by a signing role, is refused as
`unsigned-or-untrusted-commit`. A rebase onto a moved default is refused the same way.

## Decisions

1. **New commits exclude what the default already holds.** An update introduces
   `git rev-list <old>..<new> --not <default>`; a create keeps `<new> --not --all`, which
   already excludes it. A commit reachable from the default tip has already landed through the
   merge gate. This applies to every update, with or without the new block.
2. **One config block, off when absent.** `landing_queue` has three fields:
   - `lease_seconds`: a positive integer, 120 when absent.
   - `mechanical_merge`: a boolean, false when absent.
   - `merge_signers`: the path to an allowed-signers file holding the landing identities' keys.

   Without the block, v0.4.0's behaviour is unchanged apart from decisions 1 and 8. Decision 8
   also reads every parent's copy of a declared file through its check command, so a merge whose
   second parent carries content the check command rejects is now refused. `merge_signers` is
   a gate-integrity field with no env override. When `mechanical_merge` is true it must be
   readable, and every key in it must map, through `roles`, to a role in `identity_only_roles`.
   A key of a signing role, an unmapped key or a `cert-authority` line is a config error, so
   the two signer files never overlap. Fingerprints are computed in Go, with no `ssh-keygen`.
3. **The verb `register`.** `portitor pr register --repo R --pr N` is a new verb, gated by
   `action_roles` like every other verb (default-deny).
   - It reads the PR from GitHub and refuses one that is not open.
   - It appends an absent PR, or refreshes the lease of a present one without reordering.
   - It prints `{"pr":N,"position":P,"head":H,"length":L,"lease_seconds":S}`, where position 0
     is the head.
   - `--leave` removes the PR at once and prints the same object with `position: -1`.

   A box polls `register`; portitor has no channel to a box.
4. **Queue state is durable and re-derived on every operation.** There is one file per
   repository inside the bare mirror, written atomically under its own flock. Each entry holds
   the PR number, its head ref, the registration time and the last lease refresh. The state
   belongs to the gate module, since the push rule reads it.
   - Every `register` and `pr merge` first drops the lapsed entries, and the live entries ahead
     of the caller that GitHub reports merged or closed. GitHub is read outside the lock, and the
     update is applied under it.
   - Only the entries ahead of the caller are read from GitHub, since they alone decide its
     position. So one entry GitHub cannot answer for blocks only the callers behind it, and a
     poll costs one GitHub read per entry ahead.
   - `register --leave` reads GitHub for no entry.
   - A successful `pr merge` removes its entry.
   - The file and GitHub are the whole state, so a restarted gate rebuilds nothing.
5. **The queue binds the merge.** With the block present, `pr merge` adds one precondition: the
   PR is the head, with a live lease. A refusal names the head and the caller's position, in the
   same unmet-preconditions list.
6. **The push rule for a landing identity's commit.** With `mechanical_merge` on, a commit that
   fails `allowed_signers` but verifies against `merge_signers` is accepted only when all of
   the following hold:
   - It is the only commit the update introduces.
   - It has exactly two parents.
   - Its first parent is the update's old tip.
   - Its second parent is the mirror's current default tip.
   - The ref is the head ref of the queue's head entry, and that entry has a live lease. The
     gate reads the file only; it does not call GitHub.
   - Its tree is the merge the gate recomputes (decision 7).

   Otherwise it is refused as `landing-merge-not-mechanical`, one violation per failed
   condition. The committer-email allowlist and the content rules apply to it as to any
   commit, under the signer's role. With `mechanical_merge` off, a merge-signer commit is
   refused as untrusted, as on v0.4.0.
7. **The recomputed merge compares records, not bytes.** The gate runs
   `git merge-tree --write-tree` on the two parents.
   - Every path must equal merge-tree's tree, except conflicted paths that are declared
     semantic files.
   - For such a path, merge-tree's conflict stages give the base, ours and theirs blobs. All
     three must be present, with one mode. Each blob is read through the file's check command,
     as are the pushed blob's records.
   - The pushed records must equal the record-wise merge, decided per id. Changed on one side
     only: that side's record, including adding or removing it. Changed on both sides to the
     same value: that value. Changed on both sides differently: a conflict, and the push is
     refused.
   - Any other conflict refuses the push.

   portitor parses no file format: records come only from the configured check command.
8. **Content rules on a merge: a record that came from a parent.** The blob-level rule, that a
   side which came from an already-authorized parent is not evaluated, is generalised to
   records. In a merge, a change unit is not evaluated when its record equals that record's
   value in some parent. For a removal, the record must be absent in some parent. This applies
   to every merge. A landing merge then brings in records other reviewers closed on main
   without being denied for them. A record matching no parent is still evaluated.
9. **add-role for landing keys.** With `mechanical_merge` on, `add-role --pub` for an
   identity-only role checks the key's fingerprint and appends the key to `merge_signers`;
   `allowed_signers` is untouched. With it off, the refusal stays. `add-role` also refuses to
   bind a fingerprint present in `merge_signers` to a signing role.
10. **Unchanged:** `stale-base` stays on, and the head's branch contains the default by
    construction. The `CLEAN` precondition, the review precondition, `--match-head-commit`, the
    other push rules, and `identity_only_roles` for every other purpose stay as they are.
11. **Release as v0.5.0:** a new verb and a new config block. The image's git must support
    `git merge-tree --write-tree` (2.38 or later).

Out of scope: the box side (the poll loop, the git merge driver and the policy changes, which
land in dot after this release).

## Impact expectation

- **gate**:
  - commit enumeration (decision 1);
  - the landing queue's state (`arch_landing_queue.md`);
  - the `landing_queue` config and `merge_signers` validation;
  - the mechanical-merge rule and the record-wise merge;
  - the record-level parent rule in content rules;
  - `add-role` for landing keys.
- **action**: the `register` verb and the merge precondition.
- **docs**: `docs/commands.md`, `docs/configuration.md`, `docs/architecture.md`.
