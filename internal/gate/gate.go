// Package gate implements portitor's push verification: the checks a git
// pre-receive runs against an incoming push, inspecting the *result* (the
// objects/refs being landed) rather than any command. It is the hard gate —
// every path to "landing" goes through it.
//
// The crypto is delegated to git itself (the %G? signature verdict against an
// allowed_signers file); this package orchestrates and decides.
package gate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/dmitriyb/portitor/internal/git"
	"github.com/dmitriyb/portitor/internal/queue"
	"github.com/dmitriyb/portitor/internal/rules"
)

// zeroSHA is git's all-zero object id, used for branch create (old) and delete (new).
const zeroSHA = "0000000000000000000000000000000000000000"

// RefUpdate is one line of pre-receive stdin: "<old-sha> <new-sha> <ref>".
type RefUpdate struct {
	OldSHA string
	NewSHA string
	Ref    string
}

// IsCreate reports whether the update creates a new ref (old is all-zero).
func (u RefUpdate) IsCreate() bool { return isZero(u.OldSHA) }

// IsDelete reports whether the update deletes a ref (new is all-zero).
func (u RefUpdate) IsDelete() bool { return isZero(u.NewSHA) }

func isZero(s string) bool { return s == "" || strings.Trim(s, "0") == "" }

// Validate checks the update's wire shape as pre-receive delivers it: each SHA
// exactly 40 hex chars (the all-zero id included), the ref "refs/"-prefixed with
// no control bytes. Fail-closed: the caller rejects the push on any error —
// input the gate cannot fully understand is never partially enforced.
func (u RefUpdate) Validate() error {
	if !ValidSHA(u.OldSHA) {
		return fmt.Errorf("malformed old object id %q", u.OldSHA)
	}
	if !ValidSHA(u.NewSHA) {
		return fmt.Errorf("malformed new object id %q", u.NewSHA)
	}
	if !ValidRef(u.Ref) {
		return fmt.Errorf("malformed ref name %q", u.Ref)
	}
	return nil
}

// ValidSHA reports whether s is a well-formed object id as hook stdin delivers
// them: exactly 40 lowercase hex chars (the all-zero id included).
func ValidSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// maxRefLen bounds a ref name from hook stdin; git imposes no hard limit, but
// anything near this is not a ref a supported flow produces.
const maxRefLen = 4096

// ValidRef reports whether s is a plausible ref name for hook input:
// "refs/"-prefixed, bounded, and free of space/control bytes (which could
// otherwise smuggle structure into later argv or reports).
func ValidRef(s string) bool {
	if !strings.HasPrefix(s, "refs/") || len(s) <= len("refs/") || len(s) > maxRefLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] == 0x7f {
			return false
		}
	}
	return true
}

// Config controls the checks.
type Config struct {
	// DefaultBranch is the protected branch (e.g. "main"). If empty, it is derived
	// from the receiving repo's HEAD symref.
	DefaultBranch string `json:"default_branch"`
	// AllowedSigners is the path to an OpenSSH allowed_signers file listing the
	// commit signers portitor trusts. If empty, signatures cannot be trusted and
	// every commit is treated as untrusted.
	AllowedSigners string `json:"allowed_signers"`
	// Roles maps a signer key fingerprint (as git reports it via %GF, e.g.
	// "SHA256:...") to a role name. Unmapped signers have the empty role.
	Roles map[string]string `json:"roles"`
	// AllowedCommitterEmails, when non-empty, requires every introduced
	// commit's committer email (%ce) to be one of these values, compared
	// byte-exact. Empty disables the check. The signature check is key-based,
	// so without this a commit carrying a placeholder email signs fine and
	// lands, then surfaces as unverifiable on a forge that ties signature
	// verification to a registered account email.
	AllowedCommitterEmails []string `json:"allowed_committer_emails"`
	// Content configures the content-protection rule families (structural
	// file-operation rules + semantic record-transition rules). See
	// spec/gate/arch_content_rules.md.
	Content *rules.ContentRules `json:"content_rules"`
	// RetiredRoleRules is a sentinel for the retired role_rules key: a config
	// still carrying it refuses to gate with a migration message — the old
	// rules are never silently dropped. omitempty so a clean config (no
	// role_rules) round-trips through marshal→unmarshal without emitting a
	// spurious "role_rules": null that the decode would then flag as retired;
	// detection on decode is unaffected (a real role_rules value still lands
	// here and trips the check).
	RetiredRoleRules json.RawMessage `json:"role_rules,omitempty"`
	// RequireUpToDateWithDefault, when true, rejects a feature-branch update whose
	// tip does not contain the current default-branch tip (i.e. it is based on a
	// stale default). The deterministic start-task wrapper branches from the current
	// default, so this is a backstop. Off by default.
	RequireUpToDateWithDefault bool `json:"require_up_to_date_with_default"`
	// LandingQueue is the landing_queue block: nil means no queue and no
	// mechanical-merge rule (spec/gate/arch_pre_receive.md,
	// landing-merge-not-mechanical).
	LandingQueue *queue.Config `json:"landing_queue"`
}

// Violation is a single rejected condition. Rule is a stable identifier; Detail
// is the human-facing reason surfaced to the agent over the push's stderr.
type Violation struct {
	Ref    string
	Rule   string
	Detail string
}

// Check evaluates every ref update against the policy and returns all violations
// (an empty slice means accept). repoDir is the receiving (bare) repository.
//
// It is atomic by contract: the caller rejects the whole push if any violation is
// returned. All violations are collected so the agent can fix everything in one pass.
func Check(repoDir string, updates []RefUpdate, cfg Config) ([]Violation, error) {
	def := cfg.DefaultBranch
	if def == "" {
		d, err := defaultBranch(repoDir)
		if err != nil {
			return nil, fmt.Errorf("determine default branch: %w", err)
		}
		def = d
	}
	defRef := "refs/heads/" + def

	if len(cfg.RetiredRoleRules) > 0 {
		return nil, fmt.Errorf("config carries the retired role_rules key; migrate to content_rules (see spec/gate/arch_content_rules.md)")
	}
	comp, problems := rules.Compile(cfg.Content)
	if len(problems) > 0 {
		return nil, fmt.Errorf("invalid content_rules: %s", strings.Join(problems, "; "))
	}
	// Extracted record sets, shared across commits within this push (a blob
	// unchanged between a commit and its child parses once).
	recCache := map[string]map[string]rules.Record{}

	var vs []Violation
	for _, u := range updates {
		// Rule: only branch refs are accepted. Any other namespace — tags, notes,
		// and especially refs/replace/* (whose objects would substitute for others
		// in later git reads) — is refused outright, creates/updates/deletions
		// alike. A refused ref gets no further evaluation.
		if branch, ok := strings.CutPrefix(u.Ref, "refs/heads/"); !ok || branch == "" {
			vs = append(vs, Violation{
				Ref:    u.Ref,
				Rule:   "ref-namespace",
				Detail: "only branch refs (refs/heads/<name>) may be pushed",
			})
			continue
		}

		// Rule: never push to (or delete) the default branch.
		if u.Ref == defRef {
			verb := "push to"
			if u.IsDelete() {
				verb = "deletion of"
			}
			vs = append(vs, Violation{
				Ref:    u.Ref,
				Rule:   "no-push-to-default",
				Detail: fmt.Sprintf("%s the default branch %q is not allowed — use a feature branch and open a PR", verb, def),
			})
		}

		if u.IsDelete() {
			continue // nothing to sign-, ancestry-, or role-check on a deletion
		}

		// Rule: a feature branch must be based on the current default (not stale).
		if cfg.RequireUpToDateWithDefault && u.Ref != defRef {
			stale, err := staleBase(repoDir, defRef, u.NewSHA)
			if err != nil {
				return nil, fmt.Errorf("ancestry check for %s: %w", u.Ref, err)
			}
			if stale {
				vs = append(vs, Violation{
					Ref:    u.Ref,
					Rule:   "stale-base",
					Detail: fmt.Sprintf("branch is not based on the current %q — rebase onto it (git fetch && git rebase origin/%s)", def, def),
				})
			}
		}

		commits, err := newCommits(repoDir, u, defRef)
		if err != nil {
			return nil, fmt.Errorf("list commits for %s: %w", u.Ref, err)
		}
		for _, c := range commits {
			// Rule: every introduced commit must be signed by an allowed signer.
			// A failure of the verification subprocess itself is an operational
			// error (push rejected), distinct from a signature verdict.
			status, fp, _, email, err := commitSig(repoDir, c, cfg.AllowedSigners)
			if err != nil {
				return nil, err
			}
			// Rule: the committer email must be on the allowlist (when one is
			// configured). Independent of the signature verdict — an unsigned
			// commit with a bad email yields both violations, so the agent
			// fixes everything in one correction pass.
			if len(cfg.AllowedCommitterEmails) > 0 && !slices.Contains(cfg.AllowedCommitterEmails, email) {
				vs = append(vs, Violation{
					Ref:    u.Ref,
					Rule:   "committer-email-not-allowed",
					Detail: fmt.Sprintf("commit %s has committer email %q, not in allowed_committer_emails", shortSHA(c), email),
				})
			}
			if status != "G" && cfg.LandingQueue != nil && cfg.LandingQueue.MechanicalMerge {
				// A landing key is trusted for one commit only: the merge the gate
				// reproduces. It is never in allowed_signers, so it reaches here.
				mstatus, mfp, _, _, err := commitSig(repoDir, c, cfg.LandingQueue.MergeSigners)
				if err != nil {
					return nil, err
				}
				if mstatus == "G" {
					lvs, err := landingMergeViolations(repoDir, u, c, len(commits), defRef, cfg.LandingQueue, comp, recCache)
					if err != nil {
						return nil, err
					}
					vs = append(vs, lvs...)
					cvs, err := contentViolations(repoDir, u.Ref, c, cfg.Roles[mfp], comp, recCache)
					if err != nil {
						return nil, err
					}
					vs = append(vs, cvs...)
					continue
				}
			}
			if status != "G" {
				// Surface the offending key's fingerprint when git reported one
				// (a "U" verdict — good signature, signer not in allowed_signers):
				// it is exactly what the operator adds to allowed_signers or the
				// roles map to fix the rejection.
				detail := fmt.Sprintf("commit %s is not signed by an allowed signer (%s)", shortSHA(c), sigReason(status))
				if fp != "" {
					detail += fmt.Sprintf("; signer fingerprint %s", fp)
				}
				vs = append(vs, Violation{
					Ref:    u.Ref,
					Rule:   "unsigned-or-untrusted-commit",
					Detail: detail,
				})
				continue // an untrusted signer's role can't be trusted; skip role rules
			}

			// Rule(s): role-gated content. The signer's role comes from its key
			// fingerprint (a credential, not a forgeable label); the structural +
			// semantic rule families evaluate this commit's changes against it.
			role := cfg.Roles[fp]
			cvs, err := contentViolations(repoDir, u.Ref, c, role, comp, recCache)
			if err != nil {
				return nil, err
			}
			vs = append(vs, cvs...)
		}
	}
	return vs, nil
}

// defaultBranch reads the repo's HEAD symref (e.g. "main").
func defaultBranch(repoDir string) (string, error) {
	out, err := git.OutputHermetic(repoDir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// newCommits lists the commits an update introduces that aren't already present.
// An update excludes what the default already holds: those commits landed through
// the merge gate, signed by the forge rather than an allowed signer.
func newCommits(repoDir string, u RefUpdate, defRef string) ([]string, error) {
	var args []string
	if u.IsCreate() {
		args = []string{"rev-list", u.NewSHA, "--not", "--all", "--"}
	} else {
		args = []string{"rev-list", u.OldSHA + ".." + u.NewSHA}
		exists, err := refExists(repoDir, defRef)
		if err != nil {
			return nil, err
		}
		if exists {
			args = append(args, "--not", defRef)
		}
		args = append(args, "--")
	}
	out, err := git.OutputHermetic(repoDir, args...)
	if err != nil {
		return nil, err
	}
	// Split over the fully captured output — deliberately not a Scanner: a
	// scanner error here would silently truncate the commit list, and the
	// "every introduced commit is checked" invariant fails toward acceptance.
	var commits []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			commits = append(commits, line)
		}
	}
	return commits, nil
}

// commitSig returns git's signature verdict for a commit: status is the %G? code
// ("G" good+trusted, "U" good+untrusted, "B" bad, "N" none, "E" error), fingerprint
// is %GF (e.g. "SHA256:..."), signer is %GS (the matched principal), and email is
// %ce (the committer email, consumed by the email-allowlist rule).
//
// The email is returned RAW — no trimming. The allowlist comparison is
// byte-exact by spec: a crafted ident like "n < a@b >" yields %ce = " a@b ",
// and normalizing it would accept a commit whose on-the-wire ident is not the
// listed address (the forge sees the raw ident, so the commit would land yet
// still be unverifiable — exactly the gap the rule closes). %ce is a single
// line by construction, so the 4-line frame cannot be shifted.
//
// The verification runs hermetically with the allowed-signers trust root pinned
// unconditionally: an empty allowedSigners path makes git report every signature
// as untrusted (%G? == U), so a missing trust root fails closed — it never falls
// back to an ambient allowedSignersFile from machine config. A failure of the
// subprocess itself is returned as err, distinct from a signature verdict.
func commitSig(repoDir, sha, allowedSigners string) (status, fingerprint, signer, email string, err error) {
	out, err := git.OutputHermetic(repoDir,
		"-c", "gpg.ssh.allowedSignersFile="+allowedSigners,
		"show", "-s", "--format=%G?%n%GF%n%GS%n%ce", sha)
	if err != nil {
		return "", "", "", "", fmt.Errorf("signature check for %s: %w", shortSHA(sha), err)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for len(lines) < 4 {
		lines = append(lines, "")
	}
	return strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1]), strings.TrimSpace(lines[2]), lines[3], nil
}

// staleBase reports whether newSHA fails to contain the current default-branch tip
// (i.e. the branch is based on a stale default). If the default branch doesn't yet
// exist in the repo, nothing is stale.
func staleBase(repoDir, defRef, newSHA string) (bool, error) {
	exists, err := refExists(repoDir, defRef)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	tip, err := git.OutputHermetic(repoDir, "rev-parse", defRef)
	if err != nil {
		return false, err
	}
	anc, err := isAncestor(repoDir, strings.TrimSpace(tip), newSHA)
	if err != nil {
		return false, err
	}
	return !anc, nil
}

// refExists reports whether ref resolves to a commit. Exit status 1 means "does
// not exist"; any other failure (e.g. a timeout) is a real error — it must not
// silently read as "absent" and skip a check.
func refExists(repoDir, ref string) (bool, error) {
	_, err := git.OutputHermetic(repoDir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// isAncestor reports whether ancestor is an ancestor of descendant.
func isAncestor(repoDir, ancestor, descendant string) (bool, error) {
	_, err := git.OutputHermetic(repoDir, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("merge-base --is-ancestor: %w", err)
}

func sigReason(status string) string {
	switch status {
	case "N":
		return "no signature"
	case "B":
		return "bad signature"
	case "U":
		return "signer not in allowed_signers"
	case "E":
		return "signature could not be checked"
	default:
		return "no valid signature"
	}
}

func roleLabel(role string) string {
	if role == "" {
		return "unknown (signer not mapped to a role)"
	}
	return fmt.Sprintf("%q", role)
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
