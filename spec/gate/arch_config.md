# Per-repo configuration: identity, versioning, decode discipline

The per-repo JSON config is portitor's trust root: it names the allowed signers, the role map,
the content rules, the action policy, and the audit trail. This document pins three properties
of how that file is *found* and *read* — each one fail-closed, because a config that is
misresolved, partially understood, or silently mis-keyed is a weakened control, not a smaller
one.

## One canonical identity: the registry

Every consumer of a repo's config reads **the same file**: `<ReposDir>/<name>.json`
(`config.ReposDir()`, default `/etc/portitor/repos.d`, `PORTITOR_REPOS_DIR`-aware).

- `add-repo` has always used the registry. `init-repo` without `--config` now defaults to the
  registry path too, deriving `<name>` from the bare path's basename (a basename that fails
  `ValidName` is a usage error asking for an explicit `--config` — never a silently different
  location). The previous default (`<bare>/portitor.json`) is retired: it made the gate enforce
  one file while `add-role`/`pr` edited another, so role grants made through the supported tool
  never reached the push gate.
- The hook shims bake the config path at provisioning time. `add-role` cross-checks: after
  editing `<ReposDir>/<name>.json` it reads the target repo's baked `pre-receive` shim and
  **warns** when the shim's `PORTITOR_CONFIG` differs from the file it just edited (a repo
  provisioned before this convention, or with an explicit divergent `--config`). A warning, not
  an error — the operator may run a deliberate split — but the divergence is never silent.
- `--config` remains available for deliberate exceptions; whoever uses it owns keeping the
  consumers aligned.

- The hook consumers refuse to run at all when `PORTITOR_CONFIG` is unset (its absence means a
  broken or bypassed provisioning; a gate running with a zero config would not be uniformly
  fail-closed — a deletion-only push introduces no commits to distrust).
- `readInto` rejects trailing content after the config object (a concatenated or merge-damaged
  file must never have half of itself silently dropped).

## Format version (fail-closed, both directions)

The config carries a **`format_version`** stamp. This binary understands exactly version 1.

- `format_version` missing, lower, or higher than the supported version makes every consumer
  **refuse to operate** at load time — the gate rejects every push (loudly), `add-role`/`pr`/
  `validate-config` refuse. A newer-format config on an older binary must never gate with the
  subset it understands: silently dropping an unknown rule type is a weakened security control.
- The schema version is **independent of the application version** — bumped only when the
  on-disk format actually changes incompatibly, so the guard trips only on a real format change.
  (Purely additive fields do not bump it; the strict decode below rejects unknown keys on an
  older binary anyway, which is the additive-change guard.)
- Migrations / backward-compat readers are deliberately out of scope: across a bump the operator
  re-provisions (`init-repo`/`add-repo` + `add-role` are re-runnable). There is no silent
  auto-migration.

## Decode discipline (strict, token-level)

`readInto` applies three layers before a config is used, all fail-closed:

1. **Token-level key check** over the raw JSON, before any decode:
   - the top level must be an object whose keys are exactly the known set (byte-exact — `Roles`
     is not `roles`; Go's case-insensitive field matching must never resurrect a revoked binding
     from a stale differently-cased key);
   - within **every** object, duplicate keys are errors (JSON's silent last-wins is how a stale
     binding shadows a live one);
   - within every *schema* object, keys must be lowercase (the whole schema is lowercase
     snake_case, so a differently-cased key is at best a typo and at worst a shadow — reject).
     The two **data maps** — the values of `roles` (fingerprint keys, inherently mixed-case) and
     `action_roles` — are exempt from the lowercase rule; they keep the duplicate check.
2. **Strict decode**: `DisallowUnknownFields` — an unknown key anywhere is an error (the retired
   `role_rules` key remains *known* so its dedicated migration message fires instead of a
   generic unknown-key error).
3. **Version check**: `format_version == 1` exactly, per the section above.

`validate-config` (and `add-role`'s post-write check) additionally verify content: gate-integrity
fields present, `allowed_signers` readable, the roles map non-empty with **fingerprint-shaped
keys** (`SHA256:` + 43 base64 chars — the shape git reports via `%GF`; anything else can never
match a real signer, so it is dead weight that hides a typo'd revocation or grant) and non-empty
role values, `action_roles` verbs from the closed set, `content_rules` compiling cleanly,
`allowed_committer_emails` entries non-empty (an optional list; when present, the gate's
committer-email rule compares against it byte-exact), `merge_gate.review` from
`github|none` (default `none`) with every `merge_gate.checks` entry carrying a name and a
non-empty argv, and `merge_gate.merge_method` from `squash|merge|rebase` (default `squash`;
see 2026-08-05-configurable-merge-method), and the `checks` block (the Actions-proxy policy, see
2026-08-12-actions-proxy) carrying `budgets` entries with non-empty, unique names and valid
positive Go-duration budgets, a valid positive `default_budget` when set, and non-negative
`max_attempts`/`log_tail_bytes`. The retired `internal` review source and its `reviews_log` key are rejected by
strict decode: a config still carrying `review: "internal"` or a `reviews_log` field fails to
load (the upgrade-binary-first rule), since portitor no longer keeps a gate-owned verdict —
approval is native GitHub (`review: github`) or a git-content `merge_gate.checks` predicate (see
2026-08-05-transparent-approve).

## `serve_refresh_timeout`

An optional per-repo field, a Go duration string (e.g. `"30s"`, `"2m"`), defaulting to **30s**
when absent — kept old configs working without a re-provision. It bounds
gate/mirror-refresh-on-serve's per-repo flock-acquire-plus-fetch that runs before serving a
`git-upload-pack` clone/fetch (spec/cli/arch_machine_entrypoints.md, "shell &lt;fingerprint&gt;"):
the whole wait-for-the-lock-then-fetch-upstream's-default-branch window, after which the
dispatcher fails the clone loudly rather than serve stale or hang. `Validate` rejects a value that
fails to parse as a Go duration or is not positive, the same fail-loud discipline as the rest of
this file. It is a **mechanism** knob (bounds a network wait), not gate policy, so it lives in this
per-repo config rather than `policy.json` — a repo whose first fetch legitimately runs long (a big
upstream) can raise it per-repo.

## `landing_queue`

An optional block; absent, nothing below applies and the gate and `pr merge` behave as without
it. It configures the landing queue (spec/action/arch_action.md) and the mechanical-merge push
rule (`arch_pre_receive.md`, *landing-merge-not-mechanical*):

```jsonc
"landing_queue": {
  "lease_seconds": 120,            // positive integer; 120 when absent
  "mechanical_merge": true,        // false when absent
  "merge_signers": "/etc/portitor/merge_signers"  // allowed-signers file of landing keys
}
```

`Validate` rejects a `lease_seconds` that is present but not positive. `merge_signers` is a
gate-integrity field like `allowed_signers` — no env override — and when `mechanical_merge` is true
it must be set and readable. Every key in it must map, through `roles`, to a role listed in
`identity_only_roles`: a key bound to a signing role, a key bound to no role, and a
`cert-authority` line (whose certified keys cannot be enumerated) are each a config error, so the
two signer files never overlap. `Validate` enforces this where it runs — `validate-config`, the
gate's boot, `add-role` — not in `pre-receive`; a later hand edit of `merge_signers` is caught at the
next of those. Even then no key gains authorship: a key in both files verifies against
`allowed_signers` first, and `merge_signers` is consulted only for a commit that failed it. Fingerprints are computed in Go from each line's key blob
(`SHA256:` + unpadded base64 of the blob's SHA-256, the form `%GF` reports), parsing the line with
the same grammar `add-role` uses — no `ssh-keygen` call.

## Boundaries

Environment overrides remain operational-only (`PORTITOR_UPSTREAM_REMOTE`, `PORTITOR_UPSTREAM_SLUG`,
`PORTITOR_REPOS_DIR`, `PORTITOR_REPO_ROOT`, `PORTITOR_CONFIG` as the hook-baked path); no
gate-integrity field — `landing_queue.merge_signers` included — has an env override. The config file itself is operator trust-root material,
read as one atomically-renamed snapshot.
