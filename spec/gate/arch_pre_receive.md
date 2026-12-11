# Gate (pre-receive)

The verification core: the checks a git `pre-receive` runs against an incoming push. It inspects
the *result* (the objects and refs being landed), never a command, so enforcement holds regardless
of how the agent produced the push (git, plumbing, libgit2, REST).

## Responsibilities

- Parse ref updates (`<old> <new> <ref>`) from `pre-receive` stdin, **validating shape**: each
  line is `<old> <new> <ref>` where each SHA is exactly 40 hex chars or the all-zero id, and the
  ref is `refs/`-prefixed with no control bytes. A malformed line rejects the whole push (an
  input the gate cannot fully understand is never partially enforced).
- Determine the protected default branch (config, else the receiving repo's HEAD).
- For each update, evaluate the policy and collect **all** violations.
- Reject the whole push atomically (non-zero exit) with a complete, actionable `remote:` report;
  accept (exit 0) only when there are zero violations.
- Delegate cryptographic verification to git (`git verify-commit` + `allowed_signers`).

## Deterministic verification environment

The gate's verdict must be a function of the push, the repo, and the config — never of ambient
machine state. Three environment invariants hold for every git subprocess the gate runs:

- **Replace-object substitution is disabled** (`-c core.useReplaceRefs=false`, applied by the
  shared git wrapper to *every* portitor git call, gate and forwarder alike). Without this, a
  `refs/replace/*` ref landed in the repo would make every later `git show` / `rev-list` silently
  verify a *substituted* object in place of the pushed one.
- **Fact-gathering calls are hermetic**: the gate's git subprocesses run with the global and
  system git config masked out (`GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_SYSTEM=/dev/null`),
  so an ambient `~/.gitconfig` (e.g. one written by `gh auth setup-git`) can never contribute a
  trust root, a `gpg.ssh.program`, or any other verification input. The receiving repo's own
  config (operator territory) remains honored. Forwarding's `git push` is deliberately **not**
  config-masked — it legitimately needs the proxy's credential helpers — but it still runs with
  replace-objects disabled.
- **The trust root is pinned unconditionally**: `-c gpg.ssh.allowedSignersFile=<path>` is passed
  on every verification call *even when the configured path is empty*. An empty value makes git
  report every signature as untrusted (`%G? == U`, verified empirically), so an unconfigured
  `allowed_signers` deterministically rejects — it never falls back to an ambient
  `allowedSignersFile` from machine config.

Every subprocess (git, gh, ssh-keygen) runs under a deadline. A hung subprocess is an
operational error, and the gate's error direction is rejection — a push is never accepted
because a check could not complete.

## Model

```
type RefUpdate struct { OldSHA, NewSHA, Ref string }   // one stdin line
type Config    struct { DefaultBranch, AllowedSigners string }
type Violation struct { Ref, Rule, Detail string }     // Rule = stable id; Detail = human-facing

Check(repoDir string, updates []RefUpdate, cfg Config) ([]Violation, error)
```

`Check` is a pure function of its inputs (it only shells out to `git` for facts), which makes the
gate testable in isolation with ephemeral keys and a throwaway bare repo.

## Rules (initial)

### ref-namespace

Only branch refs are accepted: every update's ref must be `refs/heads/<name>` with a non-empty
name. Any other namespace — `refs/tags/*`, `refs/notes/*`, and especially `refs/replace/*`
(whose objects would substitute for others in later git reads) — is a violation named
`ref-namespace`, for creates, updates, and deletions alike. A ref the gate refuses gets no
further evaluation (there is nothing meaningful to sign- or role-check on a refused namespace);
the push as a whole is rejected. This allowlist is deliberately mechanism-level: portitor
mediates *branch landing*, and no supported flow pushes anything but branches.

### no-push-to-default

If an update targets `refs/heads/<default>` it is rejected — whether a push or a deletion. The
default branch is `Config.DefaultBranch`, or derived from `git symbolic-ref --short HEAD` on the
receiving repo.

### unsigned-or-untrusted-commit

Every commit an update *introduces* must carry a good signature from a signer listed in
`allowed_signers`. New commits are enumerated with `git rev-list <old>..<new> --not <default>`
(or `git rev-list <new> --not --all` for a branch creation, so pre-existing history isn't
re-checked). The `--not <default>` term (dropped when the default branch does not exist yet)
excludes what the default already holds: those commits landed through the merge gate — GitHub
made them, with a key no `allowed_signers` lists — so a merge of the default into a branch, or a
rebase onto it, introduces only the branch's own commits. (v0.4.0 enumerated `<old>..<new>` alone
and refused such a push as `unsigned-or-untrusted-commit`.) Each is verified with:

```
git -C <repo> -c gpg.ssh.allowedSignersFile=<allowed_signers> show -s --format=%G?%n%GF%n%GS%n%ce <sha>
```

run hermetically (see *Deterministic verification environment*): replace-objects disabled,
global/system config masked, and the `allowedSignersFile` pin passed **unconditionally** — an
empty configured path yields `%G? == U` for every commit, so a missing trust root fails closed.

`%G?` must be `G` (good signature from a trusted/allowed signer); anything else — `N` (none),
`B` (bad), `U` (good but signer not in `allowed_signers`), `E` (error) — is a violation, with one
opt-in exception: a commit `merge_signers` verifies under `landing_queue.mechanical_merge` is
decided by *landing-merge-not-mechanical* below instead. The same
call yields `%GF` (the signer key fingerprint, used for role mapping below), `%GS` (the matched
principal), and `%ce` (the committer email, consumed by the email rule below). A *failure of the
verification subprocess itself* (git exits non-zero, or the deadline expires) is distinguished
from a signature verdict: it surfaces as an operational error that rejects the push, not as a
synthetic "unsigned" violation.

### committer-email-not-allowed

When `allowed_committer_emails` is non-empty, every commit an update introduces must carry a
committer email (`%ce`) from that list; any other email is a violation naming the offending
commit and email. The check runs for every new commit *independently* of the signature verdict —
an unsigned commit with a bad email yields both violations, so the agent fixes everything in one
correction pass. An empty or absent list disables the check entirely.

Rationale: the signature check is key-based, so a commit whose committer email is a
misconfigured placeholder signs fine and lands — and only later surfaces on the upstream forge,
where signature verification is tied to a registered account email (an unresolvable address can
never show as verified). The gate is the repo's policy chokepoint, so the email policy lives
here. portitor stays mechanism: entries are opaque strings compared byte-exact; which addresses
verify on which forge is the operator's business. The field is additive (no `format_version`
bump): the strict decode already makes an older binary refuse a config carrying it — fail-closed
on mixed versions.

### landing-merge-not-mechanical

Opt-in via `landing_queue.mechanical_merge` (see `arch_config.md`). A landing identity is
identity-only: it authors no change. It may sign one kind of commit — a merge of the current
default into the branch at the head of the landing queue (`arch_landing_queue.md`), which the gate
reproduces: byte-exact outside the conflicted record files, and record-exact inside them. A commit whose verdict against `allowed_signers` is not
`G` is verified a second time, against `merge_signers` (the same hermetic call, the pin swapped).
If that verdict is `G`, the commit is accepted only when every condition below holds; each failed
condition is one `landing-merge-not-mechanical` violation naming it:

- **alone** — it is the only commit the update introduces (a landing identity's push carries one
  merge and nothing else);
- **a merge** — it has exactly two parents;
- **on reviewed work** — its first parent is the update's old tip (`RefUpdate.OldSHA`; a branch
  creation fails this), so nothing rides along under the landing key;
- **of the current default** — its second parent is the receiving repo's current default tip.
  The mirror refreshes that ref from upstream before every served fetch, so a box that fetched
  through portitor merged exactly that tip; if upstream moved outside portitor since, the merge is
  still accepted here, GitHub then reports the PR behind, and `pr merge` refuses it as not `CLEAN`;
- **on the head's branch** — the ref is `refs/heads/<head ref>` of the queue's first entry whose
  lease is live. The gate reads the queue file only (it does not call GitHub), so a head merged
  outside portitor stays head until its lease lapses;
- **reproduced** — its tree is the merge the gate recomputes (below).

Everything else applies as to any commit: the committer-email allowlist, and the content rules
under the role `Config.Roles` gives the merge signer's fingerprint. With `mechanical_merge` off (or
the block absent) `merge_signers` is never read, and such a commit is `unsigned-or-untrusted-commit`.

**The recomputed merge** compares records, not bytes, and parses no format.
`git merge-tree --write-tree -z --no-messages <first> <second>` (git ≥ 2.38) yields the merged
tree and, for each conflicted path, its stage entries. Then:

- every path of the commit's tree outside the conflicted set must equal merge-tree's tree
  (`git diff-tree -r --no-renames` between the two lists nothing else);
- each conflicted path must be a file declared under `content_rules.semantic`, with stages 1, 2
  and 3 (base, ours, theirs) all present under one mode, and the commit must carry the file with
  that mode; any other conflict — an undeclared path, an add/delete or mode conflict — refuses;
- the stage blobs and the commit's blob are each read through the file's check command (the
  content rules' record extraction, `arch_content_rules.md`), and the commit's records must equal
  the **record-wise merge**, decided per id: changed on one side only → that side's record
  (adding or removing it included); changed on both sides to the same value → that value; changed
  on both sides differently → a conflict, and the push is refused naming the id.

What the record comparison does not see is the landing identity's to choose: whatever of a
record file its check command does not surface (line order, formatting, ignored content), and the
commit message. A deployment that needs those fixed has its check command reject a non-canonical
file, which then fails on the pushed side.

The box applies the same rule as a git merge driver. The gate is the arbiter: if the two ever
diverge, the push is refused and the PR goes to a fixer — a wrong merge never lands.

## Atomicity & reporting

`pre-receive` runs once per push over git's object quarantine: if the hook exits non-zero, *nothing*
is migrated. portitor therefore collects every violation across all refs/commits and prints them
together, e.g.:

```
remote: portitor: push rejected
remote:   [no-push-to-default] refs/heads/main: push to the default branch "main" is not allowed — use a feature branch and open a PR
remote:   [unsigned-or-untrusted-commit] refs/heads/feature: commit a1b2c3d4e5f6 is not signed by an allowed signer (no valid signature)
```

The agent reads these and fixes everything in one correction pass.

## Role-gated content rules

Identity is a **credential, not a label**: each commit's signer key fingerprint (`%GF`) maps to a
**role** via `Config.Roles` (fingerprint → role). A container holding only one role's key cannot
sign as another role, so the role is unforgeable.

Content protection is two rule families evaluated per introduced commit, after the signature
check (an untrusted commit is rejected before any content rule — its role can't be trusted):

- **structural rules** — file-level operations (add/modify/delete/rename) × path glob × role,
  computed from git name-status over the full, rename-aware commit diff;
- **semantic rules** — record-level transitions inside a protected structured file, extracted
  by an **operator-configured check command** (portitor never parses the format itself; any
  script, tool wrapper, or service client fills that seam interchangeably) and evaluated
  generically over record deltas.

Both share one `match/effect/default` model with a fixed precedence (first-match, then per-path
default, then global allow) and a **versioned rule schema** that fails closed on anything this
binary does not fully understand. The full design — schema, glob semantics, matcher vocabulary,
merge handling, the check-command contract and its isolation bounds — is specified in
`arch_content_rules.md`. Example (domain policy supplied externally, never hardcoded): *"moving
a record's `stage` field to `approved` requires an elevated role"* → a semantic rule matching
`stage → approved` with `roles {not_in: [reviewer, owner]} → deny`. The mechanism's only
external dependency is git; every domain name above comes from config.

The former textual `RoleRule` (regex over added diff lines) is **retired**; a config still
carrying `role_rules` fails validation loudly rather than having its rules silently dropped.

## Ancestry / fresh base

Opt-in via `Config.RequireUpToDateWithDefault`. For a non-default ref update, the new tip must be a
descendant of the current default branch (`git merge-base --is-ancestor <default> <new>`); otherwise
a `stale-base` violation forces a rebase before the work can land. The default branch is exempt, and
the check is skipped entirely when the flag is unset. A landing merge (above) satisfies it by
construction: its second parent is the default tip.

## Forwarding (`post-receive`)

After `pre-receive` accepts a push, `gate.Forward` (run by `portitor post-receive`) pushes each
accepted, **non-default, non-deletion** ref to the configured upstream remote (`Config.UpstreamRemote`,
default `upstream`) using credentials held only by the proxy — the agent never sees an upstream
credential. Only `refs/heads/*` refs are ever forwarded (the gate refuses other namespaces; the
forwarder independently skips them as defense in depth). The remote name is validated before use
(non-empty, no leading `-`, no whitespace/control bytes) so a malformed configured value can never
be read as a git option, and the refspec is built only from a validated 40-hex SHA and a
`refs/heads/`-prefixed ref. The default branch is never forwarded (it is PR/owner territory and
`pre-receive` rejects pushes to it).

**Every update yields a reported outcome — nothing is silently dropped.** Each result carries a
status:

- `forwarded` — pushed to upstream.
- `already-upstream` — the push was rejected but the upstream branch already **contains** the new
  tip (a later, containing push forwarded first — out-of-order forwarding). This is **success**:
  the content the update carried is upstream. Containment is proven locally (the remote tip is an
  ancestor-or-equal of the new tip, using the remote tip object that a received push left in the
  repo); if it cannot be proven, the failure stands (fail-closed).
- `skipped-default` — the ref is (now) the default branch. Reported explicitly so a default-branch
  change **between** pre- and post-receive cannot silently drop an accepted ref (the earlier
  fail-open where Forward exited 0 with no output).
- `skipped-non-branch` / `skipped-deletion` — a non-`refs/heads` ref or a deletion.
- `skipped-no-upstream` — the receiving repo has no remote by the configured upstream name (a gate
  provisioned without `--upstream`). Nowhere to forward to is a reported skip, not a failure, and
  no PR is opened; `reconcile` reports the same. Only git's definite "unset" answer counts as
  absent — any other error reading the remote fails the forward loudly.
- `failed` — the push failed and upstream does not contain the tip; post-receive exits non-zero
  and points the operator at `portitor reconcile`.

## Recovery (`reconcile`)

An upstream-forward failure cannot be recovered by a re-push: pre-receive accepts an already-present
tip with zero new commits, so post-receive's forward never re-fires. `portitor reconcile --repo <name>`
re-forwards every local non-default branch that upstream does not already contain (idempotent — a
branch already upstream is a no-op) and re-attempts the auto-open PR for each. It reads the same
per-repo config and uses the same ancestor-aware forward.

## Provisioning (`init-repo`) and deployment

`portitor init-repo --bare <path> [--default <branch>] [--upstream <url>] [--config <json>]` creates
the gated bare repo, optionally adds and fetches the upstream remote and seeds the default branch
from it (so agents clone the default from the proxy with no upstream credential), and installs the
`pre-receive`/`post-receive` hook shims (each exports `PORTITOR_CONFIG` and execs the matching
subcommand). Without `--config` the path defaults to the **registry** —
`<ReposDir>/<name>.json`, the single canonical per-repo config identity every consumer reads
(see `arch_config.md`).

Provisioning is fail-loud, not best-effort: a remote-add / fetch / seed error aborts (never bakes a
gate that cannot forward); the default branch is seeded only when upstream actually has it. It is
also **atomic**: the repo is built at a temporary path in the target's parent (`.<name>.provisioning`,
which never ends in `.git` and so is never servable), fetched, seeded and given its hooks there, and
renamed into place only when all of that succeeded. A leftover temporary path is removed by the next
provisioning under a per-repo flock; an existing target that is not provisioned is refused, never
overwritten, because it may hold accepted, unforwarded branches. The upstream remote is named by the
config's `upstream_remote` (default `upstream`), the name forwarding and the serve refresh read. A
repo is **provisioned** when both hook shims are portitor shims (`bakedHookConfig` on each) and no
`core.hooksPath` overrides them; `portitor shell` refuses every other repo (see
`spec/cli/arch_machine_entrypoints.md`). The hook
shims are written **atomically** (temp-then-rename) so a partial write can never leave an executable
stub that exits 0 and accepts every push, and each shim carries a **version marker**
(`# portitor-hook-version: N`) — a frozen compatibility surface. If the baked config is present it
must load and validate here (a known-bad config fails at provisioning, not silently at every later
push); an absent config is a loud warning (a bootstrap may place it next).

`portitor upgrade-repo --repo <name>` (or `--bare <path>`) re-bakes the hook shims to the current
version idempotently, reading the config path from the existing shim — the re-provisioning path
when the CLI's shim contract evolves. The hook subcommand names (`pre-receive`, `post-receive`) are
a frozen compatibility surface: renaming one would strand every already-provisioned repo. The gate runs as **its own container**, built and replaced by `portitor deploy` (see
`spec/delivery/arch_deploy.md`), separate from the agent image, which holds no upstream credential.
Its only mounts are the mirror volume (`/srv/git`) and the host-key volume; the config is image
content at `/etc/portitor`. The embedded entrypoint, run as root under tini:

1. refuses to boot when `/run/secrets/gh_token` is absent or empty, otherwise hands it and its
   directory to `git` (`0400`, `0700`);
2. sets `git`'s global `credential.https://github.com.helper` to the absolute
   `/usr/local/bin/portitor git-credential` (network git calls are the non-hermetic ones and honor
   it; the verdict calls mask global config);
3. generates the ed25519 host key into the host-key volume only when it is absent;
4. installs `AGENT_AUTHORIZED_KEY` with the forced command, as before;
5. validates every repo config, as `git`;
6. as `git` (`setpriv --reuid --regid --init-groups`, with `HOME`, `USER`, `LOGNAME` set),
   provisions every `repos.d/<repo>.json` whose repo is not provisioned: `add-repo --ensure`,
   which takes the config's default branch and, when `upstream_slug` is set,
   `https://github.com/<slug>.git` (without it the repo is provisioned with no upstream, and it
   logs that), and leaves a provisioned repo alone; a failure refuses to boot;
7. execs sshd in the foreground.

It never logs in to GitHub: portitor reads the token per call (see spec/action/arch_action.md), so
boot contacts GitHub only to provision a missing mirror. `GH_TOKEN` in the container env is not
read.

Once a repo is provisioned, `portitor add-role` fills in its role map re-runnably — binding a signer
fingerprint to a role (and optionally trusting a signing role's public key in `allowed_signers`)
without re-provisioning. See `arch_add_role.md`.

## Boundaries

The gate is generic: it knows nothing of any domain format or third-party tool; domain rules
(content rules, the role map, the record-extraction command) are external config, and the
mechanism's only external dependency is git. GitHub actions (PR open/comment/review/merge/close + read-side fetch) are handled
by the **action** module over the same SSH channel — NOT via intent artifacts, and never as a `gh`
passthrough (see `spec/action`).
