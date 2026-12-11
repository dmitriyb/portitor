// Package action mediates the GitHub actions portitor performs on the upstream
// with its own credential — PR open/comment/review/merge/close, read-side
// fetch, and the Actions proxy (checks/rerun/logs, see checks.go). It is NOT
// a passthrough: callers pass structured, validated requests
// (the gh arguments are constructed here, never forwarded from the agent), so
// the agent can never run arbitrary gh. Authority is decided by the caller
// (post-receive for auto-open; the role-checked `portitor pr` handler for the
// rest); this package just executes the narrow, allowed operation.
package action

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dmitriyb/portitor/internal/credential"
)

// ghTimeout bounds every gh subprocess (network calls to GitHub). A hung gh
// must never block a hook or an action indefinitely.
const ghTimeout = 2 * time.Minute

// Runner executes gh with the given args and returns stdout. Swapped in tests.
type Runner func(args ...string) (string, error)

// defaultRunner runs the real gh binary, handing it the gate's credential on
// the child's environment only (never a stored login), or leaving gh's ambient
// authentication alone where no credential file exists.
func defaultRunner(args ...string) (string, error) {
	env, err := ghEnv(os.Environ())
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), ghTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Env = env
	cmd.WaitDelay = 5 * time.Second
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return out.String(), fmt.Errorf("gh %s: timed out after %s", strings.Join(args, " "), ghTimeout)
		}
		return out.String(), fmt.Errorf("gh %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// ghEnv is base with GH_TOKEN set from the gate's credential file when that
// file exists; os/exec keeps the last value of a duplicated key, so it wins over
// any inherited GH_TOKEN.
func ghEnv(base []string) ([]string, error) {
	tok, present, err := credential.Read()
	if err != nil {
		return nil, err
	}
	if !present {
		return base, nil
	}
	return append(base, "GH_TOKEN="+tok), nil
}

// GH performs actions against a single repository (owner/name slug).
type GH struct {
	Repo string // owner/name
	Run  Runner // nil => the real gh binary
	// Poll is the interval between Actions-API polls (rerun's cancel-wait and
	// attempt-confirm loops, see checks.go). 0 => a 2s default; tests set a
	// tiny value so stubbed polls never sleep for real.
	Poll time.Duration
}

func (g GH) run(args ...string) (string, error) {
	r := g.Run
	if r == nil {
		r = defaultRunner
	}
	// -R <repo> pins every call to the managed repo (gh has no repo context in a
	// bare dir); appended at the end so it lands after the full subcommand.
	all := make([]string, 0, len(args)+2)
	all = append(all, args...)
	all = append(all, "-R", g.Repo)
	return r(all...)
}

// runAPI runs a `gh api ...` invocation directly, through the same swappable
// Runner but WITHOUT the trailing "-R <repo>" g.run appends: `gh api` has no
// -R/--repo flag (unlike the `pr`/`issue` subcommands) — the owner/repo goes
// into the REST path or the GraphQL variables instead (see ownerName).
func (g GH) runAPI(args ...string) (string, error) {
	r := g.Run
	if r == nil {
		r = defaultRunner
	}
	return r(args...)
}

// ownerName splits Repo ("owner/name") for REST paths and GraphQL variables.
func (g GH) ownerName() (owner, name string, err error) {
	parts := strings.SplitN(g.Repo, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("malformed repo slug %q (want owner/name)", g.Repo)
	}
	return parts[0], parts[1], nil
}

var prNumberRe = regexp.MustCompile(`/pull/(\d+)`)

// OpenPR creates a PR from head into base and returns its number + URL.
func (g GH) OpenPR(head, base, title, body string) (int, string, error) {
	out, err := g.run("pr", "create", "--head", head, "--base", base, "--title", title, "--body", body)
	if err != nil {
		return 0, "", err
	}
	url := strings.TrimSpace(out)
	m := prNumberRe.FindStringSubmatch(url)
	if m == nil {
		return 0, url, fmt.Errorf("could not parse PR number from %q", url)
	}
	n, _ := strconv.Atoi(m[1])
	return n, url, nil
}

// OpenPRNumber returns the number of an existing open PR for head, or 0 if none.
// Used to make auto-open idempotent across self-correction re-pushes.
func (g GH) OpenPRNumber(head string) (int, error) {
	out, err := g.run("pr", "list", "--head", head, "--state", "open", "--json", "number", "--jq", ".[0].number // empty")
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(out)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("parse pr number %q: %w", s, err)
	}
	return n, nil
}

// Comment posts a top-level comment on a PR.
func (g GH) Comment(pr int, body string) error {
	_, err := g.run("pr", "comment", strconv.Itoa(pr), "--body", body)
	return err
}

// Describe overwrites a PR's body/description. Modeled exactly on Comment —
// same shape, same stdin-sourced body — differing only in the gh call: `pr
// edit --body` replaces the description outright (there is no "append" for a
// PR body the way there is for comments), so a caller's summary becomes the
// PR's one clean description instead of living alongside the commit-derived
// auto-open default. An empty/whitespace-only body is refused before gh is
// ever shelled — unlike Comment (where an empty comment is merely pointless),
// an empty --body here would silently BLANK the PR's description, destroying
// whatever was there (the auto-open default or a prior describe); the guard
// lives in Describe itself so every caller is protected, not just prRun's
// stdin-reading path.
func (g GH) Describe(pr int, body string) error {
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("describe: refusing to overwrite the PR body with empty content")
	}
	_, err := g.run("pr", "edit", strconv.Itoa(pr), "--body", body)
	return err
}

// reviewFlag maps the caller's verdict to the gh CLI review flag. review is a
// transparent GitHub passthrough (see 2026-08-05-transparent-approve): the
// caller's real verdict is submitted, not a forced COMMENT.
func reviewFlag(verdict string) (string, error) {
	switch verdict {
	case "approve":
		return "--approve", nil
	case "request-changes":
		return "--request-changes", nil
	case "comment":
		return "--comment", nil
	default:
		return "", fmt.Errorf("review: unknown verdict %q (want approve|request-changes|comment)", verdict)
	}
}

// reviewEvent maps the caller's verdict to the REST/GraphQL "event" field
// name (APPROVE|REQUEST_CHANGES|COMMENT) — used by ReviewInline's create-
// review payload; the CLI-flag counterpart is reviewFlag, used by Review.
func reviewEvent(verdict string) (string, error) {
	switch verdict {
	case "approve":
		return "APPROVE", nil
	case "request-changes":
		return "REQUEST_CHANGES", nil
	case "comment":
		return "COMMENT", nil
	default:
		return "", fmt.Errorf("review: unknown verdict %q (want approve|request-changes|comment)", verdict)
	}
}

// Review submits the caller's real GitHub review event — approve, request-
// changes, or comment — via `gh pr review --<verdict>`, holding no gate state
// of its own: review is a transparent GitHub passthrough. If GitHub refuses
// the event (e.g. HTTP 422 when the PAT account approves its own PR), the
// error is returned verbatim — a single account approving its own PR is a
// topology/config problem, not one portitor papers over with invented state
// (see 2026-08-05-transparent-approve).
func (g GH) Review(pr int, verdict, body string) error {
	flag, err := reviewFlag(verdict)
	if err != nil {
		return err
	}
	_, err = g.run("pr", "review", strconv.Itoa(pr), flag, "--body", body)
	return err
}

// InlineComment is one comment of an --inline review submission: a path/line
// anchor plus body, raising a real review thread on GitHub.
type InlineComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Body string `json:"body"`
}

// ReviewSubmission is the --inline stdin document: {"body", "comments"}.
type ReviewSubmission struct {
	Body     string          `json:"body"`
	Comments []InlineComment `json:"comments"`
}

// ReviewInline submits the caller's real GitHub review event carrying inline
// comments — each comments[] entry raises a real review thread — via one
// REST call (POST .../pulls/:pr/reviews with comments[]), then returns the
// ids of the review threads it created (via a GraphQL reviewThreads query
// filtered to the comments this review just posted). Same passthrough
// contract as Review: a forge refusal is returned verbatim.
func (g GH) ReviewInline(pr int, verdict, body string, comments []InlineComment) ([]string, error) {
	event, err := reviewEvent(verdict)
	if err != nil {
		return nil, err
	}
	owner, name, err := g.ownerName()
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(struct {
		Body     string          `json:"body"`
		Event    string          `json:"event"`
		Comments []InlineComment `json:"comments"`
	}{Body: body, Event: event, Comments: comments})
	if err != nil {
		return nil, fmt.Errorf("review --inline: marshal payload: %w", err)
	}
	f, err := os.CreateTemp("", "portitor-review-*.json")
	if err != nil {
		return nil, fmt.Errorf("review --inline: temp payload file: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(payload); err != nil {
		f.Close()
		return nil, fmt.Errorf("review --inline: write payload: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("review --inline: close payload: %w", err)
	}

	endpoint := fmt.Sprintf("repos/%s/%s/pulls/%d/reviews", owner, name, pr)
	out, err := g.runAPI("api", endpoint, "--input", f.Name())
	if err != nil {
		return nil, err
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		return nil, fmt.Errorf("review --inline: parse response: %w", err)
	}
	if len(comments) == 0 {
		return nil, nil // no inline comments => no threads raised
	}
	commentIDs, err := g.reviewCommentNodeIDs(pr, created.ID)
	if err != nil {
		return nil, fmt.Errorf("review --inline: created comments: %w", err)
	}
	threads, err := g.FetchReviewThreads(pr)
	if err != nil {
		return nil, fmt.Errorf("review --inline: review threads: %w", err)
	}
	return threadsContaining(threads, commentIDs), nil
}

// reviewCommentNodeIDs lists the GraphQL node ids of the review comments a
// just-created review posted (REST create-review does not echo them back).
func (g GH) reviewCommentNodeIDs(pr int, reviewID int64) ([]string, error) {
	owner, name, err := g.ownerName()
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("repos/%s/%s/pulls/%d/reviews/%d/comments", owner, name, pr, reviewID)
	out, err := g.runAPI("api", endpoint)
	if err != nil {
		return nil, err
	}
	var comments []struct {
		NodeID string `json:"node_id"`
	}
	if err := json.Unmarshal([]byte(out), &comments); err != nil {
		return nil, fmt.Errorf("parse review comments: %w", err)
	}
	ids := make([]string, 0, len(comments))
	for _, c := range comments {
		ids = append(ids, c.NodeID)
	}
	return ids, nil
}

// threadsContaining returns the ids of threads whose comment chain includes
// any of wantCommentIDs.
func threadsContaining(threads []ReviewThread, wantCommentIDs []string) []string {
	want := make(map[string]bool, len(wantCommentIDs))
	for _, id := range wantCommentIDs {
		want[id] = true
	}
	var out []string
	for _, th := range threads {
		for _, c := range th.Comments {
			if want[c.ID] {
				out = append(out, th.ID)
				break
			}
		}
	}
	return out
}

// replyMutation answers into an existing review thread.
const replyMutation = `mutation($threadId: ID!, $body: String!) {
  addPullRequestReviewThreadReply(input: {pullRequestReviewThreadId: $threadId, body: $body}) {
    comment { id }
  }
}`

// Reply answers into an existing review thread (GraphQL
// addPullRequestReviewThreadReply) — the thread id is a global GraphQL node
// id, so no PR number is needed.
func (g GH) Reply(threadID, body string) error {
	if threadID == "" {
		return fmt.Errorf("reply: empty thread id")
	}
	_, err := g.runAPI("api", "graphql", "-f", "query="+replyMutation,
		"-F", "threadId="+threadID, "-f", "body="+body)
	return err
}

// resolveMutation resolves an existing review thread.
const resolveMutation = `mutation($threadId: ID!) {
  resolveReviewThread(input: {threadId: $threadId}) {
    thread { id isResolved }
  }
}`

// Resolve resolves one review thread (GraphQL resolveReviewThread).
func (g GH) Resolve(threadID string) error {
	if threadID == "" {
		return fmt.Errorf("resolve: empty thread id")
	}
	_, err := g.runAPI("api", "graphql", "-f", "query="+resolveMutation, "-F", "threadId="+threadID)
	return err
}

// mergeMethodFlag maps merge_gate.merge_method to the gh CLI merge-strategy
// flag. An unexpected value errors rather than silently defaulting:
// config.Validate should have already caught it, but Merge fails closed too.
func mergeMethodFlag(method string) (string, error) {
	switch method {
	case "squash":
		return "--squash", nil
	case "merge":
		return "--merge", nil
	case "rebase":
		return "--rebase", nil
	default:
		return "", fmt.Errorf("merge: unknown method %q (want squash|merge|rebase)", method)
	}
}

// Merge lands a PR (the landing action; the caller has already enforced the
// config's action policy and the merge preconditions) using the configured
// method — squash, merge, or rebase (merge_gate.merge_method, see
// mergeMethodFlag) — pinned to headSHA via --match-head-commit for every
// method. GitHub's own atomic re-check at merge time covers only GitHub-
// enforced rules (branch protection, required checks); the git-content
// merge_gate.checks predicates were evaluated against a specific head, so the
// merge must land exactly the head the preconditions were evaluated against —
// an unpinned merge would be a TOCTOU: a new commit landing on the branch
// between the precondition evaluation and this call would ride in on
// preconditions that never covered it.
func (g GH) Merge(pr int, method, headSHA string) error {
	flag, err := mergeMethodFlag(method)
	if err != nil {
		return err
	}
	_, err = g.run("pr", "merge", strconv.Itoa(pr), flag, "--match-head-commit", headSHA)
	return err
}

// ClosePR closes a PR without merging.
func (g GH) ClosePR(pr int) error {
	_, err := g.run("pr", "close", strconv.Itoa(pr))
	return err
}

// Fetch returns a PR's review state as JSON (branch refs + reviews/comments/
// commits + reviewThreads) — the read-side that feeds the review/fix bundle
// in place of direct gh access. headRefName lets the prelude check out the PR
// branch. reviewThreads (id, isResolved, path, line, comment chain) is merged
// in from one additional GraphQL query, so a fix step sees inline feedback
// deterministically — addressed-state is data, not inference.
func (g GH) Fetch(pr int) (string, error) {
	out, err := g.run("pr", "view", strconv.Itoa(pr), "--json",
		"number,title,body,state,headRefName,baseRefName,reviews,comments,commits")
	if err != nil {
		return "", err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &root); err != nil {
		return "", fmt.Errorf("fetch: parse pr view: %w", err)
	}
	threads, err := g.FetchReviewThreads(pr)
	if err != nil {
		return "", fmt.Errorf("fetch: review threads: %w", err)
	}
	tb, err := json.Marshal(threads)
	if err != nil {
		return "", fmt.Errorf("fetch: marshal review threads: %w", err)
	}
	root["reviewThreads"] = tb
	merged, err := json.Marshal(root)
	if err != nil {
		return "", fmt.Errorf("fetch: marshal merged result: %w", err)
	}
	return string(merged), nil
}

// ReviewThread is one PR review thread: id, resolved-state, the path/line it
// anchors to, and its comment chain.
type ReviewThread struct {
	ID         string          `json:"id"`
	IsResolved bool            `json:"isResolved"`
	Path       string          `json:"path"`
	Line       int             `json:"line"`
	Comments   []ThreadComment `json:"comments"`
}

// ThreadComment is one comment in a review thread's chain.
type ThreadComment struct {
	ID     string `json:"id"`
	Author string `json:"author"`
	Body   string `json:"body"`
}

// reviewThreadsQuery fetches a PR's review threads: id, resolved-state,
// path/line, and the comment chain (author, body). first: 100 covers any
// realistic PR; pagination is out of scope (portitor targets small,
// single-account repos, not high-thread-count monorepo PRs).
const reviewThreadsQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100) {
        nodes {
          id
          isResolved
          path
          line
          comments(first: 100) {
            nodes { id body author { login } }
          }
        }
      }
    }
  }
}`

// CurrentLogin returns the authenticated account's GitHub login (the PAT's
// own account) — used to identify the gate's own review threads by author,
// now that there is no reviews_log to consult (see
// 2026-08-05-transparent-approve).
func (g GH) CurrentLogin() (string, error) {
	out, err := g.runAPI("api", "user", "--jq", ".login")
	if err != nil {
		return "", fmt.Errorf("gh api user: %w", err)
	}
	login := strings.TrimSpace(out)
	if login == "" {
		return "", fmt.Errorf("gh api user: empty login")
	}
	return login, nil
}

// GateAuthoredThreads filters threads to those the gate's own account
// (login) authored — identified by the author of the thread's first (thread-
// opening) comment — so a human-authored thread is never included. Pure and
// testable: the caller (resolveGateThreads) already has both threads and
// login in hand from I/O it performed itself.
func GateAuthoredThreads(threads []ReviewThread, login string) []ReviewThread {
	var out []ReviewThread
	for _, th := range threads {
		if len(th.Comments) == 0 {
			continue
		}
		if th.Comments[0].Author == login {
			out = append(out, th)
		}
	}
	return out
}

// FetchReviewThreads runs the reviewThreads GraphQL query for pr.
func (g GH) FetchReviewThreads(pr int) ([]ReviewThread, error) {
	owner, name, err := g.ownerName()
	if err != nil {
		return nil, err
	}
	// owner/name go through -f (raw string): gh's -F type-coerces
	// true|false|null|123-looking values, which would corrupt a legitimate
	// repo/owner name against the String! variables here. -F is reserved for
	// number, the one genuinely integer variable (Int!).
	out, err := g.runAPI("api", "graphql", "-f", "query="+reviewThreadsQuery,
		"-f", "owner="+owner, "-f", "name="+name, "-F", "number="+strconv.Itoa(pr))
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						Nodes []struct {
							ID         string `json:"id"`
							IsResolved bool   `json:"isResolved"`
							Path       string `json:"path"`
							Line       int    `json:"line"`
							Comments   struct {
								Nodes []struct {
									ID     string `json:"id"`
									Body   string `json:"body"`
									Author struct {
										Login string `json:"login"`
									} `json:"author"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, fmt.Errorf("parse reviewThreads: %w", err)
	}
	nodes := resp.Data.Repository.PullRequest.ReviewThreads.Nodes
	threads := make([]ReviewThread, 0, len(nodes))
	for _, n := range nodes {
		th := ReviewThread{ID: n.ID, IsResolved: n.IsResolved, Path: n.Path, Line: n.Line}
		for _, c := range n.Comments.Nodes {
			th.Comments = append(th.Comments, ThreadComment{ID: c.ID, Author: c.Author.Login, Body: c.Body})
		}
		threads = append(threads, th)
	}
	return threads, nil
}

// MergeState is the authoritative GitHub-side state a merge decision re-derives
// from — never trusted from the request. Checks is filled separately
// (FetchHeadChecks), and only when something needs it.
type MergeState struct {
	ReviewDecision   string     `json:"reviewDecision"`
	MergeStateStatus string     `json:"mergeStateStatus"`
	HeadRefName      string     `json:"headRefName"`
	HeadSHA          string     `json:"headRefOid"` // the PR's current head commit — pins the merge (see GH.Merge)
	Checks           []CheckRun `json:"-"`
}

// CheckRun is one check on a head commit, from one of the two sources a
// fine-grained PAT can read (the Checks API is closed to it): an Actions job
// (Name, Status, Conclusion, timing, its workflow, run and job ids and the
// run's attempt) or a commit status (Context and State). Status, Conclusion and
// State are upper-cased, so callers see one vocabulary for both.
type CheckRun struct {
	Name         string
	Context      string
	Conclusion   string
	State        string
	Status       string
	StartedAt    string
	CompletedAt  string
	WorkflowName string
	RunID        int64
	JobID        int64
	RunAttempt   int
}

// checkName returns the entry's identifying name across both shapes.
func (c CheckRun) checkName() string {
	if c.Name != "" {
		return c.Name
	}
	return c.Context
}

// succeeded reports a green conclusion across both shapes.
func (c CheckRun) succeeded() bool {
	v := c.Conclusion
	if v == "" {
		v = c.State
	}
	return strings.EqualFold(v, "SUCCESS")
}

// FetchMergeState re-derives the PR's merge-relevant state in one query. It
// never asks for statusCheckRollup: that field reads check runs through the
// Checks API, which GitHub refuses to fine-grained PATs.
func (g GH) FetchMergeState(pr int) (MergeState, error) {
	out, err := g.run("pr", "view", strconv.Itoa(pr), "--json",
		"reviewDecision,mergeStateStatus,headRefName,headRefOid")
	if err != nil {
		return MergeState{}, err
	}
	var st MergeState
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return MergeState{}, fmt.Errorf("parse merge state: %w", err)
	}
	return st, nil
}

// PRState is a PR's lifecycle state and head, as the landing queue reads it.
type PRState struct {
	State       string `json:"state"` // OPEN | CLOSED | MERGED
	HeadRefName string `json:"headRefName"`
	HeadSHA     string `json:"headRefOid"`
}

// FetchPRState reads a PR's state and head in one query.
func (g GH) FetchPRState(pr int) (PRState, error) {
	out, err := g.run("pr", "view", strconv.Itoa(pr), "--json", "state,headRefName,headRefOid")
	if err != nil {
		return PRState{}, err
	}
	var st PRState
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return PRState{}, fmt.Errorf("parse pr state: %w", err)
	}
	if st.State == "" {
		return PRState{}, fmt.Errorf("pr state: empty state in %q", strings.TrimSpace(out))
	}
	return st, nil
}

// UnmetLandingPrecondition returns the landing-queue merge precondition's
// refusal, or "" when the PR is the head with a live lease. position is the
// PR's place among the live entries (-1 when absent), head the head's PR (0
// for an empty queue).
func UnmetLandingPrecondition(pr, position, head int) string {
	switch {
	case position == 0:
		return ""
	case head == 0:
		return fmt.Sprintf("PR #%d is not registered in the landing queue, which is empty (register it first)", pr)
	case position < 0:
		return fmt.Sprintf("PR #%d is not registered in the landing queue (or its lease lapsed); the head is PR #%d", pr, head)
	default:
		return fmt.Sprintf("PR #%d is at position %d of the landing queue; the head is PR #%d", pr, position, head)
	}
}

// ReviewGateInput bundles the merge_gate.review precondition's already-
// resolved evidence: the effective source (see MergeGateConfig.ReviewSource).
// "github" is checked against the re-derived MergeState.ReviewDecision;
// "none" carries no review precondition here — the review gate, if any, is
// expressed as a merge_gate.checks git-content predicate instead (see
// 2026-08-05-transparent-approve).
type ReviewGateInput struct {
	Source string // "github" | "none"
}

// PredicateResult is one merge_gate.checks entry's already-run outcome (see
// check.RunPredicate). Running the command is I/O — UnmetMergePreconditions
// stays pure over the result.
type PredicateResult struct {
	Name string
	Met  bool  // the command exited 0
	Err  error // non-nil: the command could not be run at all (operational)
}

// UnmetMergePreconditions evaluates the re-derived state plus the review-gate
// and command-predicate evidence the caller already resolved (pure,
// testable) and returns every unmet precondition — empty means the merge may
// proceed to the atomic gh gate. requiredChecks is the config's list; empty =
// advisory. A non-nil error means a predicate could not be run at all — an
// operational failure distinct from an unmet (but runnable) precondition;
// fail-closed, the caller must refuse the merge either way.
func UnmetMergePreconditions(st MergeState, requiredChecks []string, review ReviewGateInput, predicates []PredicateResult) ([]string, error) {
	var unmet []string
	switch review.Source {
	case "", "none":
		// No review precondition configured.
	case "github":
		if st.ReviewDecision != "APPROVED" {
			unmet = append(unmet, fmt.Sprintf("review decision is %q, want APPROVED", st.ReviewDecision))
		}
	default:
		unmet = append(unmet, fmt.Sprintf("merge_gate.review has an unknown source %q (want github|none)", review.Source))
	}
	if st.MergeStateStatus != "CLEAN" {
		unmet = append(unmet, fmt.Sprintf("merge state is %q, want CLEAN (covers behind-base, conflicts, blocked)", st.MergeStateStatus))
	}
	for _, want := range requiredChecks {
		// Deny-wins across duplicates: if several checks share the required
		// name (a job in two workflows, a job and a status context), every one
		// of them must be green.
		found, failed := false, false
		for _, c := range st.Checks {
			if c.checkName() == want {
				found = true
				if !c.succeeded() {
					failed = true
				}
			}
		}
		switch {
		case !found:
			unmet = append(unmet, fmt.Sprintf("required check %q is missing from the head's Actions jobs and commit statuses (check runs of other GitHub Apps are not visible to a fine-grained PAT)", want))
		case failed:
			unmet = append(unmet, fmt.Sprintf("required check %q is not successful", want))
		}
	}
	for _, p := range predicates {
		if p.Err != nil {
			// Operational failure: fail-closed immediately rather than folding it
			// into the unmet list — it is not "this precondition failed to hold",
			// it is "the gate could not evaluate the precondition at all".
			return unmet, fmt.Errorf("merge_gate check %q: %w", p.Name, p.Err)
		}
		if !p.Met {
			unmet = append(unmet, fmt.Sprintf("merge_gate check %q did not pass", p.Name))
		}
	}
	return unmet, nil
}
