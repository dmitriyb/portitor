# Gate test scenarios

Integration tests over real git with ephemeral SSH keys (no YubiKey, no real credentials): a
throwaway bare "server" repo, a work repo that signs with a generated key, and an `allowed_signers`
listing that key. Each scenario constructs commits, then calls `Check` and asserts the violation
rules.

## Scenarios

1. **signed feature update accepted** — a feature branch update (`old..new`) whose new commit is
   signed by the allowed key, targeting a non-default ref → zero violations.

2. **push to default branch rejected** — the same signed update but targeting `refs/heads/main` (the
   derived default) → exactly one violation, rule `no-push-to-default`.

3. **unsigned commit rejected** — a commit made with `--no-gpg-sign` on a feature branch → one
   violation, rule `unsigned-or-untrusted-commit`.

4. **untrusted signer rejected** — a commit signed by a key *not* in `allowed_signers` → one
   violation, rule `unsigned-or-untrusted-commit`.

5. **branch creation path** — `old` is the zero SHA; new commits are enumerated with
   `rev-list <new> --not --all`. To mimic pre-receive's pre-update state in a test, the branch is
   pushed and its ref deleted on the bare side (objects remain, ref gone); a signed new branch →
   zero violations.

6. **committer email allowlist** — with `allowed_committer_emails` set, a signed commit whose
   committer email is listed → zero violations; an unlisted email → one violation, rule
   `committer-email-not-allowed`, detail naming the email; an *unsigned* commit with an unlisted
   email → both violations on the same commit (the email check is verdict-independent); an empty
   list → the check never fires, unlisted emails land.

6a. **merge of the default into a branch** (`introduced_test.go`) — the default gains a commit
   signed by a key not in `allowed_signers` (GitHub's merge); a signing role merges the default
   into its branch → zero violations (red on v0.4.0, which re-checked the default's commits as
   `unsigned-or-untrusted-commit`); the same untrusted commit off the default is still refused.

## Landing merges (`landing_test.go`)

A merger key in `merge_signers` (bound to an identity-only role), a queue file whose head entry is
the feature branch with a live lease, `mechanical_merge` on, and a semantic file declared with a
test-authored JSON-lines check command:

- **accepted**: a merger-signed merge of the current default into the head's branch with a clean
  textual merge; the same where the record file changed on adjacent lines for two different
  records, one of them a close by a reviewer on the default.
- **refused, one case per condition** (`landing-merge-not-mechanical` unless noted): the tree
  differs from the recomputed merge by one line; the first parent is not the old tip; the second
  parent is not the current default tip; the ref is not the head's; the head's lease lapsed; a
  merger-signed non-merge commit; two merger-signed commits in one push; one record changed
  differently on both sides; a conflict in an undeclared file; any merger-signed commit with
  `mechanical_merge` off (`unsigned-or-untrusted-commit`).
- **content rules**: in a merge, a record equal to its value in the second parent is not
  evaluated; a record matching no parent is, so a merger merge that also closes the head's own
  record is refused by the reviewer-only close rule.

## Content rules (`role_test.go`, `content_test.go`)

Two identities (implementer + reviewer keys, each in `allowed_signers`), `Roles` mapping each key
fingerprint to a role, and generic content rules (see `arch_content_rules.md`): a semantic rule
gating a record field's arrival at a protected value (roles `[reviewer, owner]`), backed by a
**test-authored check command** (a trivial script — proving the seam takes any filler), plus
structural rules gating delete/rename of a protected path:

7. **implementer moves the gated field to the protected value** (signed by the implementer key)
   → violation named by the rule.
8. **reviewer makes the same transition** → zero violations.
9. **implementer changes an unrelated file / an unnamed field** → zero violations.
10. **structural**: implementer deletes or renames a protected file → violation; reviewer → none.
11. **check-command failure**: content the check command rejects (non-zero exit) → violation on
    either side of the delta; a command that cannot run at all → operational error. Both reject.

These confirm role attribution is by signing **key** (the implementer can't masquerade as reviewer
without the reviewer key), that verdicts come from extracted record deltas and name-status facts
(never portitor-side format parsing), and that the check seam is fail-closed regardless of filler.

## End-to-end (real push)

Beyond the unit tests, `TestEndToEndRealPush` (`cmd/portitor/e2e_test.go`) builds the `portitor`
binary and installs it as an actual `pre-receive` hook on a bare repo, then drives it with real
`git push`:

- push to `main` → declined, with `remote: … [no-push-to-default] …`;
- signed feature → accepted;
- unsigned feature → declined, with `remote: … [unsigned-or-untrusted-commit] …`.

This confirms stdin parsing, `GIT_DIR`/`PORTITOR_CONFIG` handling through the hook shim, the
exit-code → push-rejection mapping, and that the rejection reasons surface to the pusher as
`remote:` lines. It is skipped under `go test -short` (it compiles the binary).

## Rejection message carries the fingerprint

An `unsigned-or-untrusted-commit` violation for a commit git reports as `U` (good signature,
signer not in `allowed_signers`) includes the signer's `%GF` fingerprint in the detail — exactly
the value the operator adds to `allowed_signers` or the `roles` map to resolve the rejection.

## Provisioning and serving

- `init-repo` whose fetch fails leaves no repo at the target path and no servable path; the next
  `init-repo` removes the leftover temporary path and succeeds.
- `init-repo` on an existing target that is not provisioned refuses and leaves its contents
  untouched.
- `init-repo` names the upstream remote by the config's `upstream_remote`.
- `portitor shell` refuses `git-receive-pack` and `git-upload-pack` on a repo missing either
  shim, or with `core.hooksPath` set, with exit 1 and no git process started.
- `git-upload-pack` on a provisioned repo without an upstream remote skips the refresh and
  serves; with an upstream whose fetch fails it still fails the clone.

The container-level checks of the entrypoint run in the docker tier (spec/delivery/test_deploy.md).
