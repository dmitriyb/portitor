# Action (GitHub-action mediation)

portitor is more than a git proxy: it is the **only** component with a GitHub credential, and it
mediates every GitHub action the agent might want. The agent holds no `gh` and no token; it reaches
GitHub solely through portitor over the **same SSH channel** it uses for git.

The governing rule mirrors the gate's: **never trust the request — re-derive authority from verified
state.** There is no `gh` passthrough. Each action is one of:

- **performed by portitor as a consequence of verified git state** (auto-open PR on forward), or
- **a narrow, role-validated operation** whose target portitor can tie to managed work (the `pr` API).

## One key, two surfaces (`portitor shell`)

An agent's key is installed with a forced command:

```
command="portitor shell <fingerprint>",restrict ssh-ed25519 AAAA… agent-key
```

`portitor shell` reads `$SSH_ORIGINAL_COMMAND` and `classify()`s it (a pure function):

| original command | route | effect |
|---|---|---|
| `git-receive-pack '<path>'` / `git-upload-pack '<path>'` | `git` | exec the real pack command (so pre/post-receive = the gate runs); `<path>` confined to the repo root, `*.git`, no `..` |
| `portitor pr <action> …` | `pr` | run the role-gated action API; role = `Config.Roles[fingerprint]` |
| `portitor mcp` (exactly two tokens) | `mcp` | splice stdio to the `portitor-mcp` mediator (see `spec/mcp/arch_mcp.md`) |
| anything else — including `git-upload-archive` | reject | refused |

This table is **closed**: exactly the two pack commands, `portitor pr`, and `portitor mcp`.
`git-upload-archive` is deliberately rejected (no supported flow needs archives; the narrowest
surface wins). So a single key grants **gated git push/clone + the narrow action API + the
shape-validated MCP splice and nothing else** — no interactive shell, no arbitrary commands. The
dispatcher exports the caller's key fingerprint to the pack subprocess environment, so the hooks
can attribute the push in the audit trail; on the `mcp` route it asserts the same fingerprint in
the splice header (the mediation itself — role check, schema validation, audit — is the `mcp`
module's, at its own, weaker guarantee tier).

## Auto-open PR (post-receive)

After the gate accepts a push and `Forward` mirrors a feature branch upstream, portitor opens the PR
itself — the agent never asks. Head = the gated branch, base = the default branch, **title** from the
branch's tip commit subject, **body** from the branch's commit messages (`git log <default>..<branch>`).
It is **idempotent**: if an open PR already exists for the branch (a self-correction re-push), the
existing number is returned — including under the check-then-act race (two forwards racing: if the
create call fails because the PR already exists, portitor re-queries and returns the existing number
as success rather than surfacing a spurious error). The receipt (`PR #N <url>`) is printed back over
the push.

## The `pr` action API

`portitor pr <action> --repo R --pr N` (bodies read from stdin so multi-line markdown survives transport).

**The action verbs are a closed mechanism set** — `fetch | comment | review | reply | resolve | describe | checks | rerun | logs | register | merge | close` —
but **who may perform each is per-repo config, default-deny**: `action_roles` maps each verb to
the roles allowed to invoke it, and a verb not listed (or listed with no roles, or an absent
`action_roles` altogether) is refused for everyone. Every action is privileged, so the default is
the opposite of L1 content (which defaults to allow outside protected paths). Roles are free-form
opaque strings, consistent with the rest of the system; `validate-config` rejects an
`action_roles` key that is not one of the closed verbs.

```jsonc
"action_roles": {
  "fetch":    ["implementer", "fixer", "reviewer", "merger", "owner"],
  "comment":  ["implementer", "fixer", "reviewer", "merger", "owner"],
  "review":   ["reviewer", "owner"],
  "reply":    ["implementer", "fixer", "owner"],
  "resolve":  ["reviewer", "owner"],
  "describe": ["implementer", "owner"],
  "checks":   ["implementer", "fixer", "reviewer", "merger", "owner"],
  "logs":     ["implementer", "fixer", "reviewer", "merger", "owner"],
  "rerun":    ["merger", "owner"],
  "register": ["merger"],
  "merge":    ["merger", "owner"],
  "close":    ["merger", "owner"]
}
```

The table above is the **recommended** deployment policy (landing authority isolated in a
dedicated identity, thread resolution isolated in the reviewing identity so a fixer can never
grade its own answers), not a built-in: portitor ships no role names.

### `describe` overwrites the PR body

`describe --pr N` reads a markdown body from stdin and **overwrites** the PR's body/description
(`gh pr edit --body`) — modeled exactly on `comment` (same stdin-read, same gh-shell structure),
differing only in the gh call it makes and the `action_roles` key it checks
(`action_roles["describe"]`, default-deny like every other verb). It replaces whatever is
currently there — the commit-derived body auto-open PR set (see below), or a prior `describe` —
with the caller's text, so an agent can land one clean description instead of the commit-derived
default plus a redundant summary comment. The author of the work is the natural grantee: the
recommended policy above grants `describe` to `implementer` (and `owner`), not to `reviewer`/
`merger` — describing the change is not a review or landing action.

### Review threads (`fetch` + `reply` + `resolve`)

`fetch` includes the PR's review threads — id, resolved-state, path/line, and the comment chain —
via one GraphQL query (`reviewThreads`) merged into the existing JSON, so a fix step sees inline
feedback deterministically and addressed-state is data, not inference. `reply --pr N --thread
<id>` answers INTO a thread (body on stdin; GraphQL `addPullRequestReviewThreadReply`).
`resolve --pr N --thread <id>` resolves one (`resolveReviewThread`); `resolve --pr N
--gate-threads` resolves every unresolved thread the gate's own reviews created — the gate's own
identified by author (the gate's PAT account), so human-authored threads are never auto-resolved
by the gate. Thread enumeration reads the first
100 threads per query (no pagination in this pass): beyond that, resolution may take another
round — merge stays safe regardless, gated by the mandatory `CLEAN` check.

### review is a transparent GitHub passthrough

`review --event <approve|request-changes|comment>` submits the caller's **real** GitHub review
event and holds no gate state — portitor forwards the action, it does not record a verdict. With
`--inline`, stdin is a JSON document `{"body": <md>, "comments": [{"path", "line", "body"}, ...]}`
carried on that one native review so an agent raises real inline threads; without it, stdin is the
plain markdown body. If the forge refuses the event — GitHub returns HTTP 422 when the PAT account
approves its own PR — the gate fails loudly and forwards the error verbatim; a single account
approving its own PR is a topology/config problem, not one portitor papers over with invented
state. (`comment` is always self-account-safe, so the inline-thread feedback channel works in every
deployment; only `approve`/`request-changes` require a distinct reviewer account.) `review --event
approve` additionally auto-resolves the gate's own unresolved threads on that PR — the gate's own
identified by author (the gate's PAT account), not from any stored record.

The approval verdict therefore lives in a source of truth, never in portitor: on GitHub (a native
review, read by `merge_gate.review: github`) or in git (a signed commit — e.g. a reviewer-signed
bead-close — read by a `merge_gate.checks` predicate). A gate-proxy holding the authoritative
"approved" bit in its own `reviews_log` was a dual-write with no atomicity (a crash between the
append and the GitHub post, or a lost file, and the only record of approval is gone); it is
retired (see 2026-08-05-transparent-approve).

## The Actions surface (`checks` + `rerun` + `logs`)

Three verbs proxy the GitHub Actions API — the only route a box has to CI state,
since its egress reaches GitHub solely through the gate (see
2026-08-12-actions-proxy). The governing rule is the same as everywhere else:
**the box names the PR; the gate resolves the run.** No verb accepts a run id,
job id, or workflow name — the gate derives the workflow run(s) from the PR's
head SHA, exactly the discipline `-R` encodes for the repo. A caller-supplied
run id would let a box re-run e.g. a release workflow, publishing artifacts
outside the review path. `workflow_dispatch` (arbitrary caller inputs — a
code-execution primitive) is permanently out of the verb set; re-run only
replays an already-defined workflow on an already-pushed commit, so its blast
radius is compute.

- **`checks --pr N`** returns, in one JSON response, per-check state (`name`,
  `status`, `conclusion`, `startedAt`, `completedAt`, `workflowName`), the
  owning run id / job id and the run's `run_attempt`, the check's resolved budget in
  seconds
  (`checks.budgets` per-name, else the default — data for the caller's
  stuck-detection; deciding *when* to re-run stays client-side), plus
  `mergeStateStatus` and `headRefOid`. `fetch` stays the PR-conversation
  domain; CI and merge-readiness state live here — two verbs, two domains, no
  overlapping views to drift apart. `run_attempt` matters because callers may
  be stateless: "have I already re-run this twice?" must be a fact read from
  GitHub, not a counter held by the caller.
- **`rerun --pr N`** re-runs the failed/cancelled jobs of the PR head's
  non-green run(s), cancelling an in-flight run first and waiting for the
  cancel to complete (the GitHub API has no per-job cancel — the stuck path is
  run-level: cancel, then re-run failed/cancelled jobs; completed green jobs
  are not re-run). The gate refuses — each with a distinct, attributable,
  audited message — when a targeted run's head no longer matches the
  re-derived PR head (stale), when its `run_attempt` has reached
  `checks.max_attempts` (the cap that bounds every case), when every job of it
  completed `FAILURE` and `checks.allow_rerun_failed` is false, and when
  nothing is a target at all (every run green). Enforcement is gate-side
  because box-side limits are advisory — the same reasoning that makes
  `merge_gate` re-derive state rather than trust the request. The gate cannot
  distinguish an automation prelude from an agent (same role), so "re-run only
  stuck jobs automatically" is client-side policy, never a gate guarantee. On
  success it returns the new attempt number per re-run run, so a caller
  confirms the re-run took.
- **`logs --pr N`** returns the logs of **failed jobs only**, each tailed and
  byte-capped gate-side at `checks.log_tail_bytes` — a caller cannot request
  the full log (Actions logs reach tens of megabytes; the cap is enforced
  where the box cannot override it, and it is the natural redaction point).
  The gate returns bytes; agents interpret them — no log parsing or failure
  classification in portitor.

The `checks` config block (beside `merge_gate`) carries the policy:
per-check-name `budgets` (+ `default_budget`; budgets are per name because
healthy checks legitimately differ by an order of magnitude), `max_attempts`
(default 3), `allow_rerun_failed` (default false), `log_tail_bytes` (default
64 KiB). All three verbs are `action_roles`-gated, default-deny like every
other verb; the recommended policy grants `rerun` only to the landing identity
(`merger`, `owner`) and the read verbs to every working role
(`identity_only_roles` constrains commit-signing trust, not API actions — no
conflict).

## Reading checks with a fine-grained PAT

GitHub refuses the Checks API to fine-grained PATs, and `statusCheckRollup` reads check runs
through it, so portitor never asks for it. A head's checks are read from the two sources a
fine-grained PAT can read: the Actions jobs of the head's workflow runs (each job one check, its
run, job and attempt ids taken directly from the Actions API) and the head's commit statuses (each
context one check). Statuses and conclusions are upper-cased so both look alike. Check runs that
other GitHub Apps post are visible only through the Checks API and are therefore not seen; a
`required_checks` entry names an Actions job or a commit-status context. The gate's PAT needs
Contents and Pull requests (read/write), Actions (read for `checks` and `logs`, write for `rerun`)
and Commit statuses (read).

## Merge preconditions (re-derived, never trusted; review source configurable)

`merge` re-derives every precondition from authoritative GitHub state — one query for
`mergeStateStatus`, `headRefName`, `headRefOid` and `reviewDecision`, plus the head's checks when
`required_checks` is set — and the local repo, and refuses with the full list of unmet conditions:

- **review** — per the config's `merge_gate.review`, one of `github | none` (default `none` when
  the block or field is absent):
  `github`: GitHub's native `reviewDecision == "APPROVED"` — separated-account deployments, where
  GitHub itself enforces required approvals, refuses self-approval, and dismisses stale approvals
  on push. `none`: no review precondition here; the review gate, if any, is expressed as a
  `merge_gate.checks` predicate over git content (below). Default `none` because portitor invents
  no gate: an absent `merge_gate` requires only `CLEAN` + `required_checks`, and a deployment that
  wants a review precondition declares `github` or a `checks` predicate. (The retired `internal`
  source recorded a gate-owned verdict to fake native approval inside a single account; that state
  is gone — single-account deployments express the reviewer's verdict as a signed commit read by a
  `checks` predicate. See 2026-08-05-transparent-approve.)
- `mergeStateStatus == CLEAN` — **mandatory and non-configurable**; one field covers
  up-to-date-with-base (`BEHIND`), conflict-free (`DIRTY`), and blocked (`BLOCKED`, which
  inherits every GitHub branch rule including required conversation resolution). Portitor is a
  strict superset of GitHub's own rules, never a bypass.
- **required checks green** — the config's `required_checks` list; each named check must appear
  among the head's checks with a successful conclusion. An empty list makes checks advisory
  (deliberate: repos without CI yet) and skips reading checks at all.
- **command predicates** — `merge_gate.checks`: named commands under the same hermetic execution
  contract as content-rule check commands (explicit argv from config, no shell, deadline,
  bounded output), run in the bare repo dir with the PR number and head SHA appended as the
  final two argv elements. Exit 0 = met; nonzero = unmet, named in the refusal; failure to RUN
  is an operational error (fail-closed). This is the seam for repo-policy predicates (e.g. a
  beads-state check) without portitor learning any domain word.
- **landing queue head** — only when the config carries `landing_queue` (see *The landing queue*
  below): the PR is the queue's head, with a live lease. The refusal names the head and the
  caller's position. Without the block, the precondition does not exist.
Separation of duties is **not** a portitor-enforced precondition — the hardcoded rule ("the
requesting key must not have signed any commit the PR introduces", formerly guarding both
`review --event approve` and `merge`) is removed. Reviewer-≠-author integrity lives in the source
of truth instead: GitHub's own branch protection for separated accounts, and, for single-account
git-content, the push-time `content_rules` that already gate a bead-close to the reviewer key (so a
closed bead is reviewer-attested by construction). See 2026-08-05-transparent-approve.

**Enforcement is hybrid, and the merge is head-pinned:** portitor re-derives for a clear verdict
and an actionable error, and the final `gh pr merge --match-head-commit <head>` lands exactly the
head the preconditions — the git-content predicates in particular — were evaluated against:
GitHub's atomic re-check covers only GitHub-enforced rules, so without the pin a push racing the
merge window could land a head a `merge_gate.checks` predicate never evaluated. A moved head fails
the merge (TOCTOU closed for both rule sources). Operators should additionally enable GitHub branch
protection (required checks + require-up-to-date) as defense in depth.

The **merge method** is config, not hardcoded: `merge_gate.merge_method` selects `squash`
(default), `merge`, or `rebase`, mapped to the corresponding `gh pr merge` flag (the head-pin
applies to all three). The method decides the default branch's landed history — a squash lands one
GitHub-signed commit and collapses the branch's commits, while `merge`/`rebase` preserve them
(including any role-key-signed commits) with their signatures. The repo must allow the chosen
method; GitHub's refusal (e.g. `--merge` with merge commits disabled) is forwarded verbatim. See
2026-08-05-configurable-merge-method.

## The landing queue (`register`)

With the `landing_queue` block present, portitor orders the merges it performs. A landing
identity registers its PR when its merge step starts; the first registered is the head; only the
head may merge (the precondition above). The head merges the current default into its branch
(the one commit the gate lets a landing identity sign, see spec/gate/arch_pre_receive.md,
*landing-merge-not-mechanical*), waits for CI on that result, and merges. So every landing is
tested on the default it lands on, and nobody merges the default into a branch that is not about
to land.

- `portitor pr register --repo R --pr N` reads the PR from GitHub (`state`, `headRefName`,
  `headRefOid`) and refuses one that is not open. An absent PR is appended; a present one has its
  lease refreshed without moving. It prints one JSON object,
  `{"pr":N,"position":P,"head":H,"length":L,"lease_seconds":S}`: position 0 is the head, `head`
  is the head's PR number (0 for an empty queue), `length` counts the live entries. The box polls
  it; portitor has no channel to a box.
- `--leave` removes the PR at once and prints the same object with `position: -1`. A red CI or a
  conflict hands the PR to a fixer this way, freeing the head without waiting for the lease.
- A lease is `landing_queue.lease_seconds` (default 120). Each poll refreshes it, so a box that
  dies at the head blocks the queue for one lease at most.

**State is durable and re-derived.** The queue is one file per repository inside the bare mirror,
owned by the gate module (spec/gate/arch_landing_queue.md): every `register` and `merge` first drops
the lapsed entries and those ahead of the caller that GitHub reports merged or closed, and a
successful `merge` removes its entry. Nothing is carried in a process: the file and GitHub are the
whole state.

The order is held at the trust boundary: `merge` refuses any PR that is not the head, whatever a
box does.

## Audit trail

Every L1 gate decision (accept/reject/operational error, malformed hook stdin included), every
forward outcome, every L2 action decision (allow/deny/error, with the reason), and every
auto-open outcome appends one JSON line to the config's `audit_log` path (fsync'd; file created
0600, missing parent directories 0700). Event kinds: `gate`, `forward`, `action`, `auto-pr`.
Events carry time, kind, repo, the caller's key fingerprint + role where known (the shell
dispatcher exports the fingerprint to the hook environment for push attribution), action/PR/
refs, verdict, and reason. The one inherently unauditable failure is a config that cannot be
loaded — no audit path is known then. An unset `audit_log` disables the trail (operator choice);
a **write failure never changes a verdict** — it is loudly reported to stderr instead, so an
audit-disk problem cannot block landing work (the trade-off is deliberate and visible).

### The landing identity

Merge/close are the most dangerous capabilities, so the recommended policy gives them to a
**dedicated landing identity**: a separate SSH key whose fingerprint maps to a landing-only role
(conventionally `merger`) in `Config.Roles`, granted `merge`/`close` in `action_roles`. That role
**never authors a commit** — the key exists to authorize landing over the action channel. The one
exception is opt-in: with `landing_queue.mechanical_merge`, the landing key, listed in
`merge_signers` (never `allowed_signers`), may sign a merge of the current default into the queue
head's branch, and the gate accepts it only when it reproduces that merge exactly (see
spec/gate/arch_pre_receive.md, *landing-merge-not-mechanical*). It is
**optional**: with no such key provisioned (or no role granted `merge` in `action_roles`),
merge/close are simply unavailable through portitor (a human lands out-of-band).

## Boundaries

`internal/action` constructs all `gh` arguments and is the only place portitor shells to `gh`; a
swappable `Runner` keeps it unit-testable. Deployment wiring lives in the gate's entrypoint (see
spec/gate/arch_pre_receive.md): it installs each agent/role key into `authorized_keys` with the
`command="portitor shell <fp>"` forced wrapper (`restrict`ed). portitor never logs in to GitHub. Its
credential is the file `/run/secrets/gh_token`, which `portitor deploy` copies into the created
container (never an env var, never an image layer), read per call: the default `Runner` sets
`GH_TOKEN` on the `gh` child only, network `git` (`git push upstream`, the fetches) authenticates
through the `portitor git-credential` helper, and `merge_gate.checks` predicates get `GH_TOKEN`
through the check trampoline. One PAT serves all three. An empty file fails the call loudly; with
no file at all — `reconcile` or `pr` run on an operator machine — `gh` and `git` keep their
ambient authentication. Richer review payloads
(inline review comments) extend the `pr review` action without changing this model.
