// Command portitor is the git-gateway binary. Git hooks invoke it by subcommand:
// `pre-receive` (the gate), `post-receive` (forward accepted refs + auto-open a
// PR). `init-repo` provisions a bare repo. `shell` is the SSH forced command
// that dispatches a connection to either the git pack commands or the role-gated
// `pr` action API; `pr` performs a single validated GitHub action.
//
// Per-repo configuration is loaded from the JSON file named by PORTITOR_CONFIG
// (set in the hook shim / authorized_keys command), with env overrides.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dmitriyb/portitor/internal/action"
	"github.com/dmitriyb/portitor/internal/audit"
	"github.com/dmitriyb/portitor/internal/check"
	"github.com/dmitriyb/portitor/internal/config"
	"github.com/dmitriyb/portitor/internal/gate"
	"github.com/dmitriyb/portitor/internal/git"
	"github.com/dmitriyb/portitor/internal/queue"
	"github.com/dmitriyb/portitor/internal/rules"
)

func main() {
	root := newRootCommand()
	if err := root.Execute(); err != nil {
		// A command that ran carries its own exit code (and has already emitted
		// its own diagnostics); anything else is a cobra usage error — unknown
		// subcommand, bad flag, wrong arg count — which maps to exit 2, matching
		// the hand-rolled dispatcher's usage-error code.
		var ee *exitError
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

// validateConfigRun checks a repo config up front (at container boot / by an
// operator) so a missing or malformed config fails LOUDLY here instead of
// silently rejecting every push later (an empty config makes the gate distrust
// all commits). Exit 0 = valid, non-zero = problems printed to stderr.
func validateConfigRun(cfgPath string) int {
	if cfgPath == "" {
		fmt.Fprintln(os.Stderr, "validate-config: no config path (set $PORTITOR_CONFIG or pass --config)")
		return 2
	}
	s, err := config.LoadFile(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "validate-config: %v\n", err)
		return 1
	}
	problems := config.Validate(s)
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "validate-config: %s is INVALID:\n", cfgPath)
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  - %s\n", p)
		}
		return 1
	}
	fmt.Printf("validate-config: %s OK (%d role(s)%s)\n", cfgPath, len(s.Roles), contentSummary(s.Content))
	return 0
}

// contentSummary renders a short content-rules count for the OK line.
func contentSummary(cr *rules.ContentRules) string {
	if cr == nil {
		return ", no content rules"
	}
	structural := 0
	if cr.Structural != nil {
		structural = len(cr.Structural.Rules)
	}
	semantic := 0
	if cr.Semantic != nil {
		for _, f := range cr.Semantic.Files {
			semantic += len(f.Rules)
		}
	}
	return fmt.Sprintf(", %d structural + %d semantic rule(s)", structural, semantic)
}

func repoDir() string {
	if d := os.Getenv("GIT_DIR"); d != "" {
		return d
	}
	return "."
}

// preReceive runs the gate; exit 0 accepts the push, non-zero rejects it.
// Every decision (accept, reject, operational error — malformed stdin
// included) lands in the audit trail; an audit write failure never changes the
// verdict — it is reported loudly. The one inherently unauditable failure is a
// config that cannot be loaded (no audit path is known then).
func preReceive(r io.Reader, w io.Writer) int {
	s, err := config.Load()
	if err != nil {
		fmt.Fprintf(w, "portitor: %v\n", err)
		return 1
	}
	updates, err := parseUpdates(r)
	if err != nil {
		auditGate(w, s, nil, nil, err)
		fmt.Fprintf(w, "portitor: %v\n", err)
		return 1
	}
	vs, err := gate.Check(repoDir(), updates, s.Config)
	auditGate(w, s, updates, vs, err)
	if err != nil {
		fmt.Fprintf(w, "portitor: %v\n", err)
		return 1
	}
	if len(vs) == 0 {
		return 0
	}
	fmt.Fprintln(w, "portitor: push rejected")
	for _, v := range vs {
		fmt.Fprintf(w, "  [%s] %s: %s\n", v.Rule, v.Ref, v.Detail)
	}
	return 1
}

// auditGate records one gate decision. The pusher fingerprint comes from the
// environment the shell dispatcher exports; direct hook invocations without it
// simply omit the attribution.
func auditGate(w io.Writer, s config.Settings, updates []gate.RefUpdate, vs []gate.Violation, checkErr error) {
	refs := make([]string, 0, len(updates))
	for _, u := range updates {
		refs = append(refs, u.Ref)
	}
	fp := os.Getenv("PORTITOR_FINGERPRINT")
	e := audit.Event{
		Kind:        "gate",
		Repo:        repoName(),
		Fingerprint: fp,
		Role:        s.Roles[fp],
		Refs:        refs,
	}
	switch {
	case checkErr != nil:
		e.Verdict = "error"
		e.Reason = checkErr.Error()
	case len(vs) > 0:
		e.Verdict = "reject"
		parts := make([]string, 0, len(vs))
		for _, v := range vs {
			parts = append(parts, fmt.Sprintf("[%s] %s: %s", v.Rule, v.Ref, v.Detail))
		}
		e.Reason = strings.Join(parts, "; ")
	default:
		e.Verdict = "accept"
	}
	if err := audit.Append(s.AuditLog, e); err != nil {
		fmt.Fprintf(w, "portitor: audit: %v\n", err)
	}
}

// repoName derives the repo's name from the receiving repo dir (best-effort,
// audit attribution only).
func repoName() string {
	dir := repoDir()
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return strings.TrimSuffix(filepath.Base(dir), ".git")
}

// postReceive forwards accepted feature refs upstream, then auto-opens a PR for
// each (idempotent) and prints the receipt.
func postReceive(r io.Reader, w io.Writer) int {
	// Config first so a malformed-stdin rejection is auditable (parity with
	// preReceive); a config that cannot load is the one unauditable failure.
	s, err := config.Load()
	if err != nil {
		fmt.Fprintf(w, "portitor: %v\n", err)
		return 1
	}
	updates, err := parseUpdates(r)
	if err != nil {
		if aerr := audit.Append(s.AuditLog, audit.Event{Kind: "forward", Repo: repoName(),
			Fingerprint: os.Getenv("PORTITOR_FINGERPRINT"), Verdict: "error", Reason: err.Error()}); aerr != nil {
			fmt.Fprintf(w, "portitor: audit: %v\n", aerr)
		}
		fmt.Fprintf(w, "portitor: %v\n", err)
		return 1
	}
	def := s.DefaultBranch
	results, err := gate.Forward(repoDir(), updates, gate.ForwardConfig{
		UpstreamRemote: s.UpstreamRemote,
		DefaultBranch:  def,
	})
	fp := os.Getenv("PORTITOR_FINGERPRINT")
	auditEvent := func(w io.Writer, e audit.Event) {
		e.Repo = repoName()
		e.Fingerprint = fp
		if aerr := audit.Append(s.AuditLog, e); aerr != nil {
			fmt.Fprintf(w, "portitor: audit: %v\n", aerr)
		}
	}
	if err != nil {
		auditEvent(w, audit.Event{Kind: "forward", Verdict: "error", Reason: err.Error()})
		fmt.Fprintf(w, "portitor: %v\n", err)
		return 1
	}
	rc := 0
	gh := ghClient(s)
	for _, res := range results {
		switch res.Status {
		case gate.StatusForwarded, gate.StatusAlreadyUpstream:
			if res.Status == gate.StatusAlreadyUpstream {
				fmt.Fprintf(w, "portitor: %s already on upstream (out-of-order forward)\n", res.Ref)
			} else {
				fmt.Fprintf(w, "portitor: forwarded %s -> upstream\n", res.Ref)
			}
			auditEvent(w, audit.Event{Kind: "forward", Refs: []string{res.Ref}, Verdict: "allow", Reason: string(res.Status)})
			n, url, err := autoOpenPR(repoDir(), def, res.Ref, gh)
			ev := audit.Event{Kind: "auto-pr", Refs: []string{res.Ref}, PR: n}
			if err != nil {
				fmt.Fprintf(w, "portitor: PR for %s: %v\n", res.Ref, err)
				ev.Verdict = "error"
				ev.Reason = err.Error()
			} else {
				if n > 0 {
					fmt.Fprintf(w, "portitor: PR #%d %s\n", n, url)
				}
				ev.Verdict = "allow"
			}
			auditEvent(w, ev)
		case gate.StatusFailed:
			fmt.Fprintf(w, "portitor: forward %s -> upstream FAILED: %v (recover with: portitor reconcile --repo <name>)\n", res.Ref, res.Err)
			auditEvent(w, audit.Event{Kind: "forward", Refs: []string{res.Ref}, Verdict: "error", Reason: res.Err.Error()})
			rc = 1
		case gate.StatusSkippedNoUpstream:
			fmt.Fprintf(w, "portitor: %s accepted, not forwarded (no upstream remote %q in this repo)\n", res.Ref, upstreamRemote(s))
			auditEvent(w, audit.Event{Kind: "forward", Refs: []string{res.Ref}, Verdict: "skip", Reason: string(res.Status)})
		default: // skipped-default / skipped-non-branch / skipped-deletion
			fmt.Fprintf(w, "portitor: %s not forwarded (%s)\n", res.Ref, res.Status)
			auditEvent(w, audit.Event{Kind: "forward", Refs: []string{res.Ref}, Verdict: "skip", Reason: string(res.Status)})
		}
	}
	return rc
}

// reconcileRun re-forwards a repo's accepted feature branches that never reached
// upstream (an upstream-forward failure cannot be re-triggered by a re-push,
// since pre-receive accepts an already-present tip with zero new commits). It
// is idempotent — a branch already upstream is a no-op — and re-attempts the
// auto-open PR for each reconciled branch.
func reconcileRun(repo string) int {
	if repo == "" {
		fmt.Fprintln(os.Stderr, "reconcile: --repo <name> required")
		return 2
	}
	s, err := config.Resolve(repo)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconcile: %v\n", err)
		return 1
	}
	bare := filepath.Join(config.ReposRoot(), repo+".git")
	def := s.DefaultBranch
	auditEvent := func(e audit.Event) {
		e.Repo = repo
		if aerr := audit.Append(s.AuditLog, e); aerr != nil {
			fmt.Fprintf(os.Stderr, "reconcile: audit: %v\n", aerr)
		}
	}
	results, err := gate.Reconcile(bare, gate.ForwardConfig{UpstreamRemote: s.UpstreamRemote, DefaultBranch: def})
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconcile: %v\n", err)
		return 1
	}
	gh := ghClientFor(bare, s)
	rc := 0
	for _, res := range results {
		switch res.Status {
		case gate.StatusForwarded:
			fmt.Printf("reconcile: forwarded %s -> upstream\n", res.Ref)
			auditEvent(audit.Event{Kind: "forward", Refs: []string{res.Ref}, Verdict: "allow", Reason: "reconcile"})
			n, url, err := autoOpenPR(bare, def, res.Ref, gh)
			ev := audit.Event{Kind: "auto-pr", Refs: []string{res.Ref}, PR: n}
			if err != nil {
				fmt.Fprintf(os.Stderr, "reconcile: PR for %s: %v\n", res.Ref, err)
				ev.Verdict, ev.Reason = "error", err.Error()
			} else {
				if n > 0 {
					fmt.Printf("reconcile: PR #%d %s\n", n, url)
				}
				ev.Verdict = "allow"
			}
			auditEvent(ev)
		case gate.StatusAlreadyUpstream:
			fmt.Printf("reconcile: %s already upstream\n", res.Ref)
			auditEvent(audit.Event{Kind: "forward", Refs: []string{res.Ref}, Verdict: "skip", Reason: "already-upstream"})
		case gate.StatusSkippedNoUpstream:
			fmt.Printf("reconcile: %s not forwarded (no upstream remote %q in this repo)\n", res.Ref, upstreamRemote(s))
			auditEvent(audit.Event{Kind: "forward", Refs: []string{res.Ref}, Verdict: "skip", Reason: string(res.Status)})
		case gate.StatusFailed:
			fmt.Fprintf(os.Stderr, "reconcile: %s FAILED: %v\n", res.Ref, res.Err)
			auditEvent(audit.Event{Kind: "forward", Refs: []string{res.Ref}, Verdict: "error", Reason: res.Err.Error()})
			rc = 1
		}
	}
	return rc
}

// autoOpenPR opens a PR for a forwarded feature ref (title from the tip commit,
// body from the branch's commit messages). Idempotent: if a PR already exists
// for the branch (e.g. a self-correction re-push), it returns that number.
func autoOpenPR(dir, def, ref string, gh action.GH) (int, string, error) {
	if gh.Repo == "" {
		return 0, "", errors.New("no upstream slug configured (upstream_slug)")
	}
	branch := strings.TrimPrefix(ref, "refs/heads/")
	if def == "" {
		d, err := defaultBranchName(dir)
		if err != nil {
			return 0, "", err
		}
		def = d
	}
	if n, err := gh.OpenPRNumber(branch); err != nil {
		return 0, "", err
	} else if n > 0 {
		return n, fmt.Sprintf("(existing PR #%d)", n), nil
	}
	title, err := git.Output(dir, "log", "-1", "--format=%s", branch)
	if err != nil {
		return 0, "", err
	}
	body, err := git.Output(dir, "log", "--reverse", "--format=%B", def+".."+branch)
	if err != nil {
		return 0, "", err
	}
	n, url, err := gh.OpenPR(branch, def, strings.TrimSpace(title), strings.TrimSpace(body))
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "already exists") {
		// Check-then-act race against live GitHub: another forward created the
		// PR between our query and the create. That is the idempotent-success
		// case, not an error — re-derive the number.
		if n2, err2 := gh.OpenPRNumber(branch); err2 == nil && n2 > 0 {
			return n2, fmt.Sprintf("(existing PR #%d)", n2), nil
		}
	}
	return n, url, err
}

// ---- pr action handler (role-validated) ----
// The action verbs are a closed mechanism set (action.Verbs); WHO may perform
// each is the per-repo config's action_roles map, default-deny. Every decision
// is appended to the audit trail.

// prOptions bundles the `pr` command's flags (beyond the action verb itself)
// — one struct instead of a growing positional-parameter list as the verb set
// grew reply/resolve's --thread/--inline/--gate-threads.
type prOptions struct {
	PR          int
	Event       string
	Repo        string
	Thread      string
	Inline      bool
	GateThreads bool
	Leave       bool
}

func prRun(fp string, args []string, o prOptions, in io.Reader, out, errw io.Writer) int {
	if len(args) < 1 {
		fmt.Fprintln(errw, "portitor pr: action required (fetch|comment|review|reply|resolve|describe|checks|rerun|logs|register|merge|close)")
		return 2
	}
	act := args[0]
	if !action.KnownVerb(act) {
		fmt.Fprintf(errw, "portitor pr: unknown action %q\n", act)
		return 2
	}
	repo, prNum, event := o.Repo, o.PR, o.Event
	if repo == "" {
		fmt.Fprintln(errw, "portitor pr: --repo <name> required")
		return 2
	}
	if prNum <= 0 {
		fmt.Fprintln(errw, "portitor pr: --pr <number> required")
		return 2
	}
	if o.Leave && act != "register" {
		fmt.Fprintln(errw, "portitor pr: --leave applies to register only")
		return 2
	}
	// Per-repo config: the role map + upstream slug come from THIS repo's config,
	// so one portitor mediates many repos. The role is re-derived from the signer
	// fingerprint against that repo's roles (a credential, not a passed-in label).
	s, err := config.Resolve(repo)
	if err != nil {
		fmt.Fprintf(errw, "portitor pr: %v\n", err)
		return 1
	}
	role := s.Roles[fp]

	auditDecision := func(verdict, reason string) {
		e := audit.Event{Kind: "action", Repo: repo, Fingerprint: fp, Role: role,
			Action: act, PR: prNum, Verdict: verdict, Reason: reason}
		if aerr := audit.Append(s.AuditLog, e); aerr != nil {
			fmt.Fprintf(errw, "portitor pr: audit: %v\n", aerr)
		}
	}
	deny := func(reason string) int {
		auditDecision("deny", reason)
		fmt.Fprintf(errw, "portitor pr: %s\n", reason)
		return 1
	}
	fail := func(err error) int {
		auditDecision("error", err.Error())
		fmt.Fprintf(errw, "portitor pr: %v\n", err)
		return 1
	}

	if role == "" {
		return deny(fmt.Sprintf("key has no role for repo %q", repo))
	}
	if !action.RoleCan(s.ActionRoles, role, act) {
		return deny(fmt.Sprintf("role %q may not %q (action_roles is default-deny)", role, act))
	}
	gh := ghClient(s)
	if gh.Repo == "" {
		return fail(fmt.Errorf("no upstream slug configured for repo %q", repo))
	}
	switch act {
	case "fetch":
		res, err := gh.Fetch(prNum)
		if err != nil {
			return fail(err)
		}
		fmt.Fprint(out, res)
	case "comment":
		if err := gh.Comment(prNum, readBody(in)); err != nil {
			return fail(err)
		}
	case "describe":
		if err := gh.Describe(prNum, readBody(in)); err != nil {
			return fail(err)
		}
	case "review":
		// Reject an unrecognized verdict before anything else in this case — no
		// GitHub post, no auto-resolve. A misspelled --event (e.g. "aprove")
		// must never silently fall through as if it were a no-op verdict.
		switch event {
		case "approve", "request-changes", "comment":
		default:
			return fail(fmt.Errorf("review: --event must be one of approve|request-changes|comment (got %q)", event))
		}
		// review is a transparent GitHub passthrough — the caller's real verdict
		// is submitted, no separation-of-duties check and no gate-owned record
		// (see spec/proposals/2026-08-05-transparent-approve.md). If GitHub
		// refuses the event (e.g. HTTP 422 on self-approval), gh.Review/
		// ReviewInline return the error verbatim and fail loudly here.
		if o.Inline {
			raw, rerr := io.ReadAll(in)
			if rerr != nil {
				return fail(fmt.Errorf("--inline: read stdin: %w", rerr))
			}
			var sub action.ReviewSubmission
			if jerr := json.Unmarshal(raw, &sub); jerr != nil {
				return fail(fmt.Errorf("--inline: stdin is not the {body,comments} JSON document: %w", jerr))
			}
			if _, rerr := gh.ReviewInline(prNum, event, sub.Body, sub.Comments); rerr != nil {
				return fail(rerr)
			}
		} else {
			if rerr := gh.Review(prNum, event, readBody(in)); rerr != nil {
				return fail(rerr)
			}
		}
		if event == "approve" {
			if rerr := resolveGateThreads(gh, prNum); rerr != nil {
				return fail(fmt.Errorf("auto-resolve: %w", rerr))
			}
		}
	case "reply":
		if o.Thread == "" {
			return fail(errors.New("reply: --thread <id> required"))
		}
		if err := gh.Reply(o.Thread, readBody(in)); err != nil {
			return fail(err)
		}
	case "resolve":
		switch {
		case o.Thread != "" && o.GateThreads:
			return fail(errors.New("resolve: --thread and --gate-threads are mutually exclusive"))
		case o.Thread != "":
			if err := gh.Resolve(o.Thread); err != nil {
				return fail(err)
			}
		case o.GateThreads:
			if err := resolveGateThreads(gh, prNum); err != nil {
				return fail(err)
			}
		default:
			return fail(errors.New("resolve: --thread <id> or --gate-threads required"))
		}
	case "checks":
		// One JSON response: per-check state + each owning run's run_attempt +
		// mergeStateStatus/headRefOid, so a stateless caller reads everything
		// from one call (see spec/proposals/2026-08-12-actions-proxy.md).
		res, err := gh.Checks(prNum, s.Checks)
		if err != nil {
			return fail(err)
		}
		fmt.Fprint(out, res)
	case "rerun":
		// The gate resolves the run(s) from the PR head — the caller names no
		// run id — and PlanRerun's refusals (stale head, attempt cap, all-
		// failed switch, nothing-to-re-run) are policy denials, audited with
		// their distinct reasons like every other deny.
		state, err := gh.FetchRunState(prNum)
		if err != nil {
			return fail(err)
		}
		targets, refusals := action.PlanRerun(state.HeadSHA, state.Runs, s.Checks)
		if len(refusals) > 0 {
			return deny(fmt.Sprintf("PR #%d rerun refused: %s", prNum, strings.Join(refusals, "; ")))
		}
		res, err := gh.ExecuteRerun(targets)
		if err != nil {
			return fail(err)
		}
		fmt.Fprint(out, res)
	case "logs":
		// Failed jobs only, each tailed gate-side to checks.log_tail_bytes —
		// the cap is enforced here, where the caller cannot override it.
		res, err := gh.FailedJobLogs(prNum, s.Checks.LogTailBytesOrDefault())
		if err != nil {
			return fail(err)
		}
		fmt.Fprint(out, res)
	case "register":
		if s.LandingQueue == nil {
			return fail(fmt.Errorf("register: repo %q has no landing_queue block", repo))
		}
		lease := s.LandingQueue.Lease()
		var now time.Time
		apply := func(q *queue.State) { now = time.Now(); q.Remove(prNum) }
		if !o.Leave {
			pst, err := gh.FetchPRState(prNum)
			if err != nil {
				return fail(err)
			}
			if pst.State != "OPEN" {
				return deny(fmt.Sprintf("PR #%d is %s; only an open PR can register", prNum, pst.State))
			}
			apply = func(q *queue.State) { now = time.Now(); q.Register(prNum, pst.HeadRefName, now) }
		}
		qs, err := updateLandingQueue(gh, bareDir(repo), lease, prNum, !o.Leave, apply)
		if err != nil {
			return fail(err)
		}
		b, err := json.Marshal(qs.StatusOf(prNum, now, lease))
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, string(b))
	case "merge":
		var landingUnmet string
		if s.LandingQueue != nil {
			lease := s.LandingQueue.Lease()
			var now time.Time
			qs, err := updateLandingQueue(gh, bareDir(repo), lease, prNum, true, func(*queue.State) { now = time.Now() })
			if err != nil {
				return fail(err)
			}
			qst := qs.StatusOf(prNum, now, lease)
			landingUnmet = action.UnmetLandingPrecondition(prNum, qst.Position, qst.Head)
		}
		st, err := mergeState(gh, prNum, s.RequiredChecks)
		if err != nil {
			return fail(err)
		}
		reviewInput := action.ReviewGateInput{Source: s.ReviewSource()}
		predicates, perr := runMergeChecks(s, repo, prNum, st.HeadSHA)
		if perr != nil {
			return fail(perr)
		}
		unmet, uerr := action.UnmetMergePreconditions(st, s.RequiredChecks, reviewInput, predicates)
		if uerr != nil {
			return fail(uerr)
		}
		if landingUnmet != "" {
			unmet = append(unmet, landingUnmet)
		}
		if len(unmet) > 0 {
			return deny(fmt.Sprintf("PR #%d does not meet the merge preconditions: %s", prNum, strings.Join(unmet, "; ")))
		}
		// The final gh merge is the atomic gate: --match-head-commit pins it to
		// st.HeadSHA, the exact head the preconditions above were just evaluated
		// against, so a state change (or a new commit) landing since the query
		// fails there (TOCTOU closed GitHub-side) rather than silently merging a
		// head the internal review verdict never covered.
		if err := gh.Merge(prNum, s.MergeMethod(), st.HeadSHA); err != nil {
			return fail(err)
		}
		if s.LandingQueue != nil {
			// The PR has landed; a failed removal heals on the next queue read,
			// which drops every PR GitHub reports merged.
			if _, err := queue.Update(bareDir(repo), func(q *queue.State) error { q.Remove(prNum); return nil }); err != nil {
				fmt.Fprintf(errw, "portitor pr: merged, but removing PR #%d from the landing queue failed: %v\n", prNum, err)
			}
		}
	case "close":
		if err := gh.ClosePR(prNum); err != nil {
			return fail(err)
		}
	default:
		// Unreachable for any verb in action.Verbs today (every one of them has
		// a case above) — this is a deliberate fail-loud backstop: a future
		// verb added to the closed set (and granted in some deployment's
		// action_roles) but never wired up here must error, not fall through
		// this switch as a silent no-op that still reports "allow" below.
		return fail(fmt.Errorf("unhandled action %q", act))
	}
	auditDecision("allow", "")
	return 0
}

// bareDir is the bare mirror of a registry repo, which holds its landing queue.
func bareDir(repo string) string { return filepath.Join(config.ReposRoot(), repo+".git") }

// updateLandingQueue re-derives the landing queue and applies fn. Before the
// lock, it reads GitHub only for the live entries ahead of pr — the only ones
// that decide pr's place — so a lapsed or unanswerable entry behind it never
// blocks the call; ahead is false for --leave, which reads none. Under the lock
// it drops the lapsed entries and the merged or closed ones it read.
func updateLandingQueue(gh action.GH, dir string, lease time.Duration, pr int, ahead bool, fn func(*queue.State)) (queue.State, error) {
	cur, err := queue.Read(dir)
	if err != nil {
		return queue.State{}, err
	}
	gone := map[int]bool{}
	for _, e := range cur.Live(time.Now(), lease) {
		if !ahead || e.PR == pr {
			break
		}
		st, err := gh.FetchPRState(e.PR)
		if err != nil {
			return queue.State{}, fmt.Errorf("landing queue: read PR #%d: %w", e.PR, err)
		}
		if st.State != "OPEN" {
			gone[e.PR] = true
		}
	}
	return queue.Update(dir, func(q *queue.State) error {
		q.Prune(time.Now(), lease, gone)
		fn(q)
		return nil
	})
}

// resolveGateThreads resolves every currently-unresolved review thread on pr
// that the gate's own account authored — used by `review --event approve`'s
// auto-resolve and `resolve --gate-threads`. With reviews_log retired, gate
// threads are identified by author (the gate's own authenticated GitHub
// login, from CurrentLogin), not from any stored record; human-authored
// threads are never touched here (see action.GateAuthoredThreads).
func resolveGateThreads(gh action.GH, pr int) error {
	login, err := gh.CurrentLogin()
	if err != nil {
		return err
	}
	threads, err := gh.FetchReviewThreads(pr)
	if err != nil {
		return err
	}
	for _, th := range action.GateAuthoredThreads(threads, login) {
		if th.IsResolved {
			continue
		}
		if err := gh.Resolve(th.ID); err != nil {
			return fmt.Errorf("resolve thread %s: %w", th.ID, err)
		}
	}
	return nil
}

// mergeState re-derives the PR's merge state, reading its head's checks only
// when required_checks needs them, so a config with none never depends on the
// CI read permissions at all.
func mergeState(gh action.GH, pr int, requiredChecks []string) (action.MergeState, error) {
	st, err := gh.FetchMergeState(pr)
	if err != nil || len(requiredChecks) == 0 {
		return st, err
	}
	st.Checks, err = gh.FetchHeadChecks(st.HeadSHA)
	return st, err
}

// runMergeChecks runs each configured merge_gate.checks command as a merge
// precondition, under check.RunPredicate's hermetic contract, in the repo's
// bare dir, with the PR number and head SHA appended as the final two argv
// elements.
func runMergeChecks(s config.Settings, repo string, pr int, headSHA string) ([]action.PredicateResult, error) {
	if s.MergeGate == nil || len(s.MergeGate.Checks) == 0 {
		return nil, nil
	}
	bare := filepath.Join(config.ReposRoot(), repo+".git")
	results := make([]action.PredicateResult, 0, len(s.MergeGate.Checks))
	for _, c := range s.MergeGate.Checks {
		res := action.PredicateResult{Name: c.Name}
		err := check.RunPredicate(c.Command, bare, strconv.Itoa(pr), headSHA)
		var ue *check.PredicateUnmetError
		switch {
		case err == nil:
			res.Met = true
		case errors.As(err, &ue):
			res.Met = false
		default:
			res.Err = err
		}
		results = append(results, res)
	}
	return results, nil
}

// readBody reads the action body (comment/review text) from r (stdin), so
// multi-line markdown survives transport intact (never squeezed through SSH
// command args).
func readBody(r io.Reader) string {
	b, _ := io.ReadAll(r)
	return strings.TrimRight(string(b), "\n")
}

// ---- shell: the SSH forced command ----

// shellCommand is the forced command on an agent's authorized_keys entry
// (`command="portitor shell <fingerprint>"`). It dispatches the SSH connection
// to either the git pack commands (which run the pre/post-receive gate) or the
// role-gated pr action API — and rejects everything else, so one key grants
// gated git + the narrow action API and nothing more.
func shellCommand(args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "portitor shell: fingerprint required")
		return 2
	}
	fp := args[0]
	orig := os.Getenv("SSH_ORIGINAL_COMMAND")
	kind, rest, err := classify(orig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "portitor: %v\n", err)
		return 1
	}
	switch kind {
	case "git":
		// rest = [git-receive-pack|git-upload-pack, <repo-path>]
		if !allowedRepoPath(rest[1]) {
			fmt.Fprintln(os.Stderr, "portitor: repository not allowed")
			return 1
		}
		// Only a fully provisioned repo is served: a repo left behind by a failed
		// provisioning has no gate hooks and would accept every push.
		if ok, reason, err := repoProvisioned(rest[1]); err != nil {
			fmt.Fprintf(os.Stderr, "portitor: %v\n", err)
			return 1
		} else if !ok {
			fmt.Fprintf(os.Stderr, "portitor: repository not provisioned (%s)\n", reason)
			return 1
		}
		if rest[0] == "git-upload-pack" {
			// Serving a clone/fetch: force-update the mirror's default branch
			// from upstream first (flock-serialized, bounded by
			// serve_refresh_timeout — see refreshDefaultBranch), so a served
			// clone reflects merges (which land on GitHub via `pr merge`, not on
			// the mirror). Fail loud — never serve a stale default branch.
			if err := refreshDefaultBranch(rest[1]); err != nil {
				fmt.Fprintf(os.Stderr, "portitor: refresh %s before serve: %v\n", rest[1], err)
				return 1
			}
		}
		cmd := exec.Command(rest[0], rest[1])
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		// The hooks inherit the caller's key fingerprint so the audit trail
		// can attribute the push to the connecting identity.
		cmd.Env = append(os.Environ(), "PORTITOR_FINGERPRINT="+fp)
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return ee.ExitCode()
			}
			fmt.Fprintf(os.Stderr, "portitor: %v\n", err)
			return 1
		}
		return 0
	case "pr":
		// Route through the same cobra `pr` command the CLI exposes, with the
		// connection fingerprint injected as the actor identity — the shell
		// dispatcher owns it here, not $PORTITOR_FINGERPRINT. rest = pr args
		// after "portitor pr"; prRun re-derives the role from the target repo's
		// config (per-repo role map).
		return execSub(newPrCmd(func() string { return fp }), rest)
	case "mcp":
		// Splice, not exec: the MCP mediation runs in the separately running
		// portitor-mcp process (its own user/container/credential set — it
		// parses attacker-influenced JSON and must never hold the GitHub
		// credential). This process only asserts the verified fingerprint and
		// copies bytes (see spec/mcp/arch_mcp.md).
		return spliceMCP(fp)
	default:
		fmt.Fprintln(os.Stderr, "portitor: command not allowed")
		return 1
	}
}

// classify decides what an SSH_ORIGINAL_COMMAND is allowed to be. Pure (no I/O)
// so the security-critical routing is unit-testable.
//   - git-receive-pack/upload-pack '<path>'  -> ("git", [cmd, path])
//   - portitor pr <action> ...               -> ("pr", [action, ...])
//   - portitor mcp (exactly two tokens)      -> ("mcp", nil)
//   - anything else                          -> ("reject", nil)
func classify(orig string) (string, []string, error) {
	if strings.TrimSpace(orig) == "" {
		return "reject", nil, errors.New("interactive shell not permitted")
	}
	toks, err := shellSplit(orig)
	if err != nil {
		return "reject", nil, err
	}
	if len(toks) == 0 {
		return "reject", nil, errors.New("empty command")
	}
	switch toks[0] {
	// A closed table: exactly the two pack commands. git-upload-archive is
	// deliberately absent — no supported flow needs archives.
	case "git-receive-pack", "git-upload-pack":
		if len(toks) != 2 {
			return "reject", nil, errors.New("malformed git command")
		}
		return "git", []string{toks[0], toks[1]}, nil
	case "portitor":
		if len(toks) >= 2 && toks[1] == "pr" {
			return "pr", toks[2:], nil
		}
		// `portitor mcp` takes no arguments — the MCP conversation runs over
		// stdio, so nothing an argument could carry is legitimate; trailing
		// tokens are rejected (the narrowest surface wins).
		if len(toks) == 2 && toks[1] == "mcp" {
			return "mcp", nil, nil
		}
		return "reject", nil, errors.New("only `portitor pr` or `portitor mcp` is allowed")
	}
	return "reject", nil, fmt.Errorf("command %q not allowed", toks[0])
}

// allowedRepoPath confines pack commands to the repo root (default /srv/git),
// requiring a *.git path with no traversal.
func allowedRepoPath(p string) bool {
	root := os.Getenv("PORTITOR_REPO_ROOT")
	if root == "" {
		root = "/srv/git"
	}
	clean := filepath.Clean(p)
	if strings.Contains(p, "..") || !strings.HasSuffix(clean, ".git") {
		return false
	}
	rel, err := filepath.Rel(root, clean)
	return err == nil && !strings.HasPrefix(rel, "..")
}

// shellSplit is a minimal POSIX-ish tokenizer (handles single/double quotes),
// enough for git's `git-receive-pack '<path>'` and our own pr args.
func shellSplit(s string) ([]string, error) {
	var toks []string
	var cur strings.Builder
	inTok := false
	var quote rune
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inTok = true
		case r == ' ' || r == '\t':
			if inTok {
				toks = append(toks, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteRune(r)
			inTok = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unterminated quote")
	}
	if inTok {
		toks = append(toks, cur.String())
	}
	return toks, nil
}

// ghClient builds the action client for the configured upstream slug, deriving
// it from the upstream remote URL if not set explicitly.
func ghClient(s config.Settings) action.GH {
	return ghClientFor(repoDir(), s)
}

// ghClientFor builds the action client for a specific repo dir, deriving the
// slug from the upstream remote URL when not set explicitly. A derived slug is
// validated (owner/name shape) — a malformed value must never reach `gh -R`.
func ghClientFor(dir string, s config.Settings) action.GH {
	slug := s.UpstreamSlug
	if slug == "" {
		remote := upstreamRemote(s)
		if git.ValidRemoteName(remote) {
			if url, err := git.Output(dir, "remote", "get-url", remote); err == nil {
				slug = deriveSlug(strings.TrimSpace(url))
			}
		}
	}
	if slug != "" && !validSlug(slug) {
		slug = "" // an unusable slug is no slug — callers already handle Repo=="".
	}
	return action.GH{Repo: slug}
}

// validSlug reports whether s is a well-formed owner/name GitHub slug: exactly
// two non-empty path segments of safe characters, no leading '-'.
func validSlug(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.HasPrefix(p, "-") {
			return false
		}
		for _, r := range p {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
				r == '_', r == '-', r == '.':
			default:
				return false
			}
		}
	}
	return true
}

func upstreamRemote(s config.Settings) string {
	if s.UpstreamRemote != "" {
		return s.UpstreamRemote
	}
	return "upstream"
}

// deriveSlug extracts owner/name from a github remote URL (ssh or https forms).
// It returns "" for anything that does not yield a well-formed owner/name slug,
// so a malformed remote URL can never reach `gh -R` as a bogus target.
func deriveSlug(url string) string {
	url = strings.TrimSuffix(url, ".git")
	if i := strings.Index(url, "://"); i >= 0 {
		url = url[i+3:] // drop scheme -> host/owner/name
	}
	// scp-like user@host:owner/name -> drop the "user@host:" prefix
	if i := strings.Index(url, ":"); i >= 0 && !strings.Contains(url[:i], "/") {
		url = url[i+1:]
	}
	parts := strings.Split(url, "/")
	if len(parts) < 2 {
		return ""
	}
	slug := parts[len(parts)-2] + "/" + parts[len(parts)-1]
	if !validSlug(slug) {
		return ""
	}
	return slug
}

// ---- init-repo ----

func initRepoRun(bare, def, upstream, configPath string) int {
	return provisionRepo(bare, def, upstream, configPath, false)
}

// provisionRepo is init-repo; with ensure, a target that is already
// provisioned is success, decided under the provisioning lock so a racing
// provisioning of the same repo cannot turn it into a failure.
func provisionRepo(bare, def, upstream, configPath string, ensure bool) int {
	if bare == "" {
		fmt.Fprintln(os.Stderr, "init-repo: --bare is required")
		return 2
	}
	cfg := configPath
	if cfg == "" {
		// The registry is the single canonical config identity: the same file
		// the gate hooks, add-role, and the pr API read. A divergent default
		// here is how role grants used to silently miss the gate.
		name := strings.TrimSuffix(filepath.Base(bare), ".git")
		if !config.ValidName(name) {
			fmt.Fprintf(os.Stderr, "init-repo: cannot derive a registry config name from bare path %q; pass --config explicitly\n", bare)
			return 2
		}
		cfg = filepath.Join(config.ReposDir(), name+".json")
	}

	// Never bake a KNOWN-BAD config silently: if the config is present, it must
	// load and validate (else the gate would reject every later push with no
	// cause surfaced here) — checked before anything touches the disk. An absent
	// config is a loud warning, not an error — a bootstrap may place it next —
	// but the gate will not work until it does.
	remote := "upstream"
	if _, err := os.Stat(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "init-repo: warning: config %s is not present yet — place it (add-role/add-repo) before pushing; the gate will reject until then\n", cfg)
	} else if s, err := config.LoadFile(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "init-repo: config %s: %v\n", cfg, err)
		return 1
	} else if problems := config.Validate(s); len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "init-repo: config %s is invalid:\n", cfg)
		for _, p := range problems {
			fmt.Fprintf(os.Stderr, "  - %s\n", p)
		}
		return 1
	} else {
		remote = upstreamRemote(s)
	}

	release, err := acquireProvisionLock(bare)
	if err != nil {
		fmt.Fprintf(os.Stderr, "init-repo: %v\n", err)
		return 1
	}
	defer release()

	// An existing target is never overwritten: a provisioned one needs no
	// init-repo (upgrade-repo re-bakes its shims), and an unprovisioned one may
	// still hold accepted, unforwarded branches.
	if _, err := os.Lstat(bare); err == nil {
		if ok, reason, err := repoProvisioned(bare); err != nil {
			fmt.Fprintf(os.Stderr, "init-repo: %s: %v\n", bare, err)
		} else if ok && ensure {
			fmt.Printf("portitor: %s is already provisioned\n", bare)
			return 0
		} else if ok {
			fmt.Fprintf(os.Stderr, "init-repo: %s is already provisioned (use upgrade-repo to re-bake its hooks)\n", bare)
		} else {
			fmt.Fprintf(os.Stderr, "init-repo: %s exists but is not provisioned (%s); refusing to overwrite it — inspect it, then move it aside\n", bare, reason)
		}
		return 1
	}

	// Provisioning is atomic: the repo is built at a path the gate never serves
	// and renamed into place only once it is complete, so a failure at any step
	// can never leave a hookless repo that accepts every push.
	tmp := provisioningPath(bare)
	if err := os.RemoveAll(tmp); err != nil {
		fmt.Fprintf(os.Stderr, "init-repo: remove leftover %s: %v\n", tmp, err)
		return 1
	}
	if code := buildRepo(tmp, def, upstream, remote, cfg); code != 0 {
		_ = os.RemoveAll(tmp)
		return code
	}
	if err := os.Rename(tmp, bare); err != nil {
		_ = os.RemoveAll(tmp)
		fmt.Fprintf(os.Stderr, "init-repo: move %s into place: %v\n", bare, err)
		return 1
	}

	fmt.Printf("portitor: initialized bare repo %s (default=%s, config=%s%s)\n",
		bare, def, cfg, upstreamNote(upstream))
	return 0
}

// buildRepo creates the complete gated repo at dir: bare repo, upstream remote
// fetched and default branch seeded (when upstream is set), hook shims baked.
func buildRepo(dir, def, upstream, remote, cfg string) int {
	if err := git.Run("", "init", "--bare", "--initial-branch="+def, dir); err != nil {
		fmt.Fprintf(os.Stderr, "init-repo: %v\n", err)
		return 1
	}
	if upstream != "" {
		// Provisioning must fail loudly, not bake an unverified repo: a
		// swallowed remote-add / seed error leaves a gate that cannot forward.
		if err := git.Run(dir, "remote", "add", remote, upstream); err != nil {
			fmt.Fprintf(os.Stderr, "init-repo: add %s remote: %v\n", remote, err)
			return 1
		}
		if err := git.OutputNetworkRun(dir, "fetch", remote); err != nil {
			fmt.Fprintf(os.Stderr, "init-repo: fetch %s: %v\n", remote, err)
			return 1
		}
		// Seed the default branch from upstream only if upstream has it (a fresh
		// empty upstream legitimately does not).
		hasDefault, err := refExists(dir, "refs/remotes/"+remote+"/"+def)
		if err != nil {
			fmt.Fprintf(os.Stderr, "init-repo: check upstream default branch: %v\n", err)
			return 1
		}
		if hasDefault {
			if err := git.Run(dir, "update-ref", "refs/heads/"+def, "refs/remotes/"+remote+"/"+def); err != nil {
				fmt.Fprintf(os.Stderr, "init-repo: seed default branch: %v\n", err)
				return 1
			}
		}
	}
	if err := bakeHooks(dir, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "init-repo: %v\n", err)
		return 1
	}
	return 0
}

// hookShimVersion stamps the baked hook shims. It is a frozen compatibility
// surface: bumped only when the shim contract (env vars, subcommand names) or
// the frozen subcommand names change, so upgrade-repo can detect a stale bake.
const hookShimVersion = 1

// hookMarker prefixes the version line every baked shim carries.
const hookMarker = "# portitor-hook-version: "

// bakeHooks writes the pre-receive/post-receive shims atomically (a partial
// write must never leave an executable stub that exits 0 and accepts every
// push). Each shim carries a version marker for upgrade-repo.
func bakeHooks(bare, cfg string) error {
	hooksDir := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return fmt.Errorf("hooks dir: %w", err)
	}
	for _, hook := range []string{"pre-receive", "post-receive"} {
		// PORTITOR_BIN lets the container image point the shim at an absolute
		// binary path; it is env-controlled but safe —
		// sshd does not forward client env by default (no AcceptEnv), so a
		// pushing agent cannot set it.
		shim := fmt.Sprintf("#!/bin/sh\n%s%d\nexport PORTITOR_CONFIG=%s\nexec \"${PORTITOR_BIN:-portitor}\" %s\n",
			hookMarker, hookShimVersion, shellQuote(cfg), hook)
		if err := atomicWrite(filepath.Join(hooksDir, hook), []byte(shim), 0o755); err != nil {
			return fmt.Errorf("write %s hook: %w", hook, err)
		}
	}
	return nil
}

// upgradeRepoRun re-bakes a provisioned repo's hook shims to the current version
// (idempotent), preserving the config path already baked in. It is the
// re-provisioning path when the CLI's shim contract evolves.
func upgradeRepoRun(repo, bareFlag string) int {
	bare := bareFlag
	if bare == "" {
		if !config.ValidName(repo) {
			fmt.Fprintln(os.Stderr, "upgrade-repo: --repo <name> or --bare <path> required")
			return 2
		}
		bare = filepath.Join(config.ReposRoot(), repo+".git")
	}
	cfg, ok := bakedHookConfig(bare)
	if !ok {
		fmt.Fprintf(os.Stderr, "upgrade-repo: %s has no baked pre-receive hook to read the config path from; re-run init-repo\n", bare)
		return 1
	}
	if err := bakeHooks(bare, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "upgrade-repo: %v\n", err)
		return 1
	}
	fmt.Printf("upgrade-repo: re-baked hooks for %s (version %d, config=%s)\n", bare, hookShimVersion, cfg)
	return 0
}

// addRepoRun provisions a managed repo using the registry conventions: bare at
// <repos-root>/<name>.git and per-repo config at <repos-dir>/<name>.json (placed
// there first). It is init-repo with the paths derived from the repo name.
func addRepoRun(name, def, upstream string, ensure bool) int {
	if name == "" {
		fmt.Fprintln(os.Stderr, "add-repo: --repo is required")
		return 2
	}
	cfg := filepath.Join(config.ReposDir(), name+".json")
	if _, err := os.Stat(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "add-repo: place the repo config at %s first\n", cfg)
		return 1
	}
	bare := filepath.Join(config.ReposRoot(), name+".git")
	if ensure {
		// The gate's boot provisions from the config alone: no flags to drift
		// from it, and a provisioned repo is left as it is.
		s, err := config.LoadFile(cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "add-repo: config %s: %v\n", cfg, err)
			return 1
		}
		def, upstream = s.DefaultBranch, ""
		if s.UpstreamSlug != "" {
			if !validSlug(s.UpstreamSlug) {
				fmt.Fprintf(os.Stderr, "add-repo: config %s: upstream_slug %q is not owner/name\n", cfg, s.UpstreamSlug)
				return 1
			}
			upstream = "https://github.com/" + s.UpstreamSlug + ".git"
		} else {
			fmt.Fprintf(os.Stderr, "add-repo: %s names no upstream_slug; %s has no upstream\n", cfg, bare)
		}
		if def == "" {
			fmt.Fprintf(os.Stderr, "add-repo: config %s has no default_branch\n", cfg)
			return 1
		}
	}
	return provisionRepo(bare, def, upstream, cfg, ensure)
}

func upstreamNote(u string) string {
	if u == "" {
		return ""
	}
	return ", upstream=" + u
}

// ---- git helpers ----

func defaultBranchName(dir string) (string, error) {
	out, err := git.Output(dir, "symbolic-ref", "--short", "HEAD")
	return strings.TrimSpace(out), err
}

// refExists reports whether ref resolves to a commit in the repo. Exit status 1
// means "absent"; any other failure (e.g. a timeout) is a real error — it must
// not silently read as "absent" and skip seeding.
func refExists(dir, ref string) (bool, error) {
	_, err := git.Output(dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func parseUpdates(r io.Reader) ([]gate.RefUpdate, error) {
	var us []gate.RefUpdate
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("malformed hook line: %q", line)
		}
		u := gate.RefUpdate{OldSHA: f[0], NewSHA: f[1], Ref: f[2]}
		// Fail-closed shape check before anything reaches git argv: SHAs must be
		// 40-hex-or-zero, the ref refs/-prefixed with no control bytes.
		if err := u.Validate(); err != nil {
			return nil, fmt.Errorf("malformed hook line %q: %w", line, err)
		}
		us = append(us, u)
	}
	return us, sc.Err()
}
