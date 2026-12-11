// Package config loads, resolves, and validates portitor's per-repo configuration
// (the gate settings + forwarding fields). Centralizing it gives one coherent error
// model and one place for the registry-path conventions and repo-name validation.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/dmitriyb/portitor/internal/action"
	"github.com/dmitriyb/portitor/internal/gate"
	"github.com/dmitriyb/portitor/internal/queue"
	"github.com/dmitriyb/portitor/internal/rules"
	"github.com/dmitriyb/portitor/internal/signers"
)

// ServeRefreshTimeoutDefault is the serve_refresh_timeout bound applied when
// a repo's config omits the field — long enough for a small repo's fetch,
// far short of git.NetworkTimeout's 5m so a blip on this path cannot hang a
// clone for minutes (see ServeRefreshTimeoutOrDefault).
const ServeRefreshTimeoutDefault = 30 * time.Second

// SupportedFormatVersion is the only config format_version this binary
// operates with. Missing, lower, or higher refuses at load — never operate
// with a partially understood config (see spec/gate/arch_config.md).
const SupportedFormatVersion = 1

// Settings is portitor's per-repo configuration: gate checks + forwarding + the
// upstream slug the action API targets + the action policy and audit trail.
type Settings struct {
	// FormatVersion is the on-disk format stamp — independent of the
	// application version, bumped only on a real incompatible format change.
	FormatVersion int `json:"format_version"`
	gate.Config
	UpstreamRemote string `json:"upstream_remote"`
	UpstreamSlug   string `json:"upstream_slug"` // owner/name for gh; else derived from the upstream remote URL
	// ActionRoles maps each action verb (the closed set fetch|comment|review|
	// merge|close) to the roles allowed to invoke it. Default-deny: an action
	// not listed — or a nil map — is refused for everyone.
	ActionRoles map[string][]string `json:"action_roles"`
	// RequiredChecks lists check names that must be successful before a merge.
	// Empty = advisory (deliberate: repos without CI yet).
	RequiredChecks []string `json:"required_checks"`
	// AuditLog, when set, receives one JSON line per gate/action decision.
	// Empty disables the trail. Write failures never change a verdict.
	AuditLog string `json:"audit_log"`
	// MergeGate configures the merge review-precondition source and command
	// predicates (spec/proposals/2026-08-05-transparent-approve.md). Absent
	// block or absent review field both default to "none" review source, no
	// command predicates. The retired "internal" source and its reviews_log
	// key are gone: strict decode rejects a config still carrying either.
	MergeGate *action.MergeGateConfig `json:"merge_gate"`
	// Checks configures the Actions-proxy verbs (checks/rerun/logs): per-
	// check-name stuck budgets, the gate-enforced re-run attempt cap and
	// all-failed switch, and the gate-side log tail cap (spec/proposals/
	// 2026-08-12-actions-proxy.md). Absent block = the documented defaults
	// (action.ChecksConfig's nil-safe accessors).
	Checks *action.ChecksConfig `json:"checks"`
	// IdentityOnlyRoles lists the roles whose keys must never gain
	// commit-signing trust (landing-only identities). Classification is
	// config, not code — portitor ships no role names. Absent = every role
	// is a signing role.
	IdentityOnlyRoles []string `json:"identity_only_roles"`
	// ServeRefreshTimeout bounds gate/mirror-refresh-on-serve's per-repo flock
	// acquire + fetch before serving a git-upload-pack clone/fetch (a Go
	// duration string, e.g. "30s", "2m"; see ServeRefreshTimeoutOrDefault for
	// the empty/absent/malformed default and spec/gate/arch_config.md). A
	// mechanism knob (bounds a network wait), not gate policy — it does not
	// belong in policy.json.
	ServeRefreshTimeout string `json:"serve_refresh_timeout"`
}

// ServeRefreshTimeoutOrDefault returns the effective serve_refresh_timeout
// duration: ServeRefreshTimeoutDefault when the field is absent, empty, or
// fails to parse as a positive Go duration. Validate flags a malformed value
// so a typo surfaces at validate-config/add-role time rather than silently
// falling back here at serve time.
func (s Settings) ServeRefreshTimeoutOrDefault() time.Duration {
	if s.ServeRefreshTimeout == "" {
		return ServeRefreshTimeoutDefault
	}
	d, err := time.ParseDuration(s.ServeRefreshTimeout)
	if err != nil || d <= 0 {
		return ServeRefreshTimeoutDefault
	}
	return d
}

// ReviewSource returns the effective merge_gate.review source (github|none),
// defaulting to "none" when merge_gate is absent or its review field is empty
// (action.MergeGateConfig.ReviewSource).
func (s Settings) ReviewSource() string {
	return s.MergeGate.ReviewSource()
}

// MergeMethod returns the effective merge_gate.merge_method (squash|merge|
// rebase), defaulting to "squash" when merge_gate is absent or its
// merge_method field is empty (action.MergeGateConfig.MergeMethodOrDefault).
func (s Settings) MergeMethod() string {
	return s.MergeGate.MergeMethodOrDefault()
}

// IdentityOnly reports whether role is one of the config's identity-only
// (landing-only) roles.
func (s Settings) IdentityOnly(role string) bool {
	for _, r := range s.IdentityOnlyRoles {
		if r == role {
			return true
		}
	}
	return false
}

// ReposDir is the registry holding one <repo>.json per managed repo. init-repo points
// each bare's hook config here too, so the gate and the action API read the same config.
func ReposDir() string {
	if d := os.Getenv("PORTITOR_REPOS_DIR"); d != "" {
		return d
	}
	return "/etc/portitor/repos.d"
}

// ReposRoot is where the bare repos live.
func ReposRoot() string {
	if d := os.Getenv("PORTITOR_REPO_ROOT"); d != "" {
		return d
	}
	return "/srv/git"
}

// ValidName guards a repo name used to build a config/repo path. Allowing only
// [A-Za-z0-9._-] (and rejecting "." / "..") keeps the name a single path component, so
// filepath.Join can never traverse out of ReposDir()/ReposRoot(). Used by both the git
// path (allowedRepoPath) and the pr/config path (Resolve).
func ValidName(repo string) bool {
	if repo == "" || repo == "." || repo == ".." {
		return false
	}
	for _, r := range repo {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '_', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

// Load reads the config named by PORTITOR_CONFIG, applying the operational env
// overrides. The gate-integrity fields (default_branch, allowed_signers,
// landing_queue.merge_signers) have NO env
// override — they come solely from the file so a stray env var can't weaken the gate.
//
// An unset PORTITOR_CONFIG is an error: the hook shims bake it at provisioning,
// so its absence means a broken or bypassed provisioning — and a gate running
// with a zero config would not be uniformly fail-closed (a deletion-only push,
// for example, introduces no commits to distrust). Refuse loudly instead.
func Load() (Settings, error) {
	var s Settings
	path := os.Getenv("PORTITOR_CONFIG")
	if path == "" {
		return s, fmt.Errorf("PORTITOR_CONFIG is not set (hook not provisioned by init-repo/add-repo?); refusing to operate without a config")
	}
	if err := readInto(path, &s); err != nil {
		return s, err
	}
	if v := os.Getenv("PORTITOR_UPSTREAM_REMOTE"); v != "" {
		s.UpstreamRemote = v
	}
	if v := os.Getenv("PORTITOR_UPSTREAM_SLUG"); v != "" {
		s.UpstreamSlug = v
	}
	return s, nil
}

// LoadFile reads + parses a specific config file (no env overrides) — for validation.
func LoadFile(path string) (Settings, error) {
	var s Settings
	err := readInto(path, &s)
	return s, err
}

// Resolve loads one repo's config from the registry by name (its roles + upstream slug
// + rules), so `portitor pr --repo X` acts on X with X's settings.
func Resolve(repo string) (Settings, error) {
	var s Settings
	if !ValidName(repo) {
		return s, fmt.Errorf("invalid repo name %q (allowed: letters, digits, '.', '_', '-')", repo)
	}
	err := readInto(filepath.Join(ReposDir(), repo+".json"), &s)
	return s, err
}

func readInto(path string, s *Settings) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config %s: %w", path, err)
	}
	parsed, err := Parse(b)
	if err != nil {
		return fmt.Errorf("config %s: %w", path, err)
	}
	*s = parsed
	return nil
}

// Parse decodes one config buffer through the full discipline — token-level
// key check (exact top-level keys, duplicates, lowercase schema keys), strict
// decode, trailing-content rejection, and the format-version guard — all
// fail-closed before any consumer sees the config. Exposed so a caller that
// must hold one buffer (add-role's typed + preserved-raw views) parses the
// same bytes it preserves.
func Parse(b []byte) (Settings, error) {
	var s Settings
	if err := checkRawKeys(b); err != nil {
		return s, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("parse: %w", err)
	}
	if dec.More() {
		// Trailing content (a concatenated or merge-damaged file) would be
		// silently dropped by a single Decode — the mis-keyed-file class this
		// discipline exists to refuse.
		return s, fmt.Errorf("trailing content after the config object")
	}
	if s.FormatVersion != SupportedFormatVersion {
		return s, fmt.Errorf("format_version %d is not supported by this binary (want %d); refusing to operate with a partially understood config",
			s.FormatVersion, SupportedFormatVersion)
	}
	return s, nil
}

// topLevelKeys is the exact (byte-exact, case-sensitive) allowed key set of the
// config's top-level object. The retired role_rules stays listed so its
// dedicated migration message fires instead of a generic unknown-key error.
var topLevelKeys = map[string]bool{
	"format_version":                  true,
	"default_branch":                  true,
	"allowed_signers":                 true,
	"allowed_committer_emails":        true,
	"roles":                           true,
	"content_rules":                   true,
	"role_rules":                      true,
	"require_up_to_date_with_default": true,
	"upstream_remote":                 true,
	"upstream_slug":                   true,
	"action_roles":                    true,
	"required_checks":                 true,
	"audit_log":                       true,
	"identity_only_roles":             true,
	"merge_gate":                      true,
	"checks":                          true,
	"serve_refresh_timeout":           true,
	"landing_queue":                   true,
}

// dataMapKeys names the top-level keys whose object values are DATA maps
// (fingerprints, verb names) rather than schema objects: they keep the
// duplicate-key check but are exempt from the lowercase-key rule.
var dataMapKeys = map[string]bool{"roles": true, "action_roles": true}

// checkRawKeys walks the raw JSON tokens and rejects, fail-closed: a non-object
// top level, unknown or non-byte-exact top-level keys, duplicate keys in any
// object (JSON's silent last-wins is how a stale binding shadows a live one),
// and non-lowercase keys in schema objects (Go's case-insensitive field
// matching must never let a stale "Roles" resurrect a revoked binding).
func checkRawKeys(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	t, err := dec.Token()
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("top level must be a JSON object")
	}
	return walkObject(dec, true, false)
}

func walkObject(dec *json.Decoder, top, dataMap bool) error {
	seen := map[string]bool{}
	for {
		t, err := dec.Token()
		if err != nil {
			return fmt.Errorf("parse: %w", err)
		}
		if d, ok := t.(json.Delim); ok && d == '}' {
			return nil
		}
		key, ok := t.(string)
		if !ok {
			return fmt.Errorf("parse: unexpected token %v", t)
		}
		if seen[key] {
			return fmt.Errorf("duplicate key %q (silent last-wins could shadow a live value)", key)
		}
		seen[key] = true
		switch {
		case top && !topLevelKeys[key]:
			return fmt.Errorf("unknown top-level key %q (keys are byte-exact; known: lowercase snake_case)", key)
		case !top && !dataMap && key != strings.ToLower(key):
			return fmt.Errorf("key %q must be lowercase (a differently-cased key can shadow the real field)", key)
		}
		if err := walkValue(dec, dataMapKeys[key] && top); err != nil {
			return err
		}
	}
}

func walkValue(dec *json.Decoder, dataMap bool) error {
	t, err := dec.Token()
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	if d, ok := t.(json.Delim); ok {
		switch d {
		case '{':
			return walkObject(dec, false, dataMap)
		case '[':
			for dec.More() {
				if err := walkValue(dec, false); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil { // consume ']'
				return fmt.Errorf("parse: %w", err)
			}
		}
	}
	return nil
}

// fingerprintRe matches a signer-key fingerprint as git reports it via %GF:
// "SHA256:" followed by 43 chars of unpadded base64 (a SHA-256 digest).
var fingerprintRe = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

// ValidFingerprint reports whether fp has the shape git reports via %GF. A
// roles key with any other shape can never match a real signer — dead weight
// that hides a typo'd grant or revocation.
func ValidFingerprint(fp string) bool { return fingerprintRe.MatchString(fp) }

// Validate returns the problems with a config (empty slice = valid): the format
// version must be the supported one, the gate-integrity fields must be present,
// allowed_signers must be readable, roles must be non-empty with
// fingerprint-shaped keys and non-empty values, the retired role_rules key must
// be absent, action_roles verbs must be known, and content_rules must compile.
func Validate(s Settings) []string {
	var problems []string
	if s.FormatVersion != SupportedFormatVersion {
		problems = append(problems, fmt.Sprintf("format_version %d is not supported by this binary (want %d)", s.FormatVersion, SupportedFormatVersion))
	}
	if s.DefaultBranch == "" {
		problems = append(problems, "default_branch is empty")
	}
	if s.AllowedSigners == "" {
		problems = append(problems, "allowed_signers is empty")
	} else if _, err := os.Stat(s.AllowedSigners); err != nil {
		problems = append(problems, fmt.Sprintf("allowed_signers not readable (%s): %v", s.AllowedSigners, err))
	}
	if len(s.Roles) == 0 {
		problems = append(problems, "roles map is empty (no signer could ever be authorized)")
	}
	for fp, role := range s.Roles {
		if !ValidFingerprint(fp) {
			problems = append(problems, fmt.Sprintf("roles key %q is not a fingerprint (want SHA256: + 43 base64 chars); it can never match a real signer", fp))
		}
		if role == "" {
			problems = append(problems, fmt.Sprintf("roles[%q] has an empty role name", fp))
		}
	}
	for i, e := range s.AllowedCommitterEmails {
		if e == "" {
			problems = append(problems, fmt.Sprintf("allowed_committer_emails[%d] is empty (an empty entry can never match a committer email)", i))
		}
	}
	if len(s.RetiredRoleRules) > 0 {
		problems = append(problems, "role_rules is retired; migrate to content_rules (see spec/gate/arch_content_rules.md)")
	}
	for verb := range s.ActionRoles {
		if !action.KnownVerb(verb) {
			problems = append(problems, fmt.Sprintf("action_roles: unknown action %q (known: %v)", verb, action.Verbs))
		}
	}
	if s.MergeGate != nil {
		switch s.MergeGate.Review {
		case "", "github", "none":
		default:
			problems = append(problems, fmt.Sprintf("merge_gate.review must be github or none, got %q (the retired \"internal\" source is no longer valid)", s.MergeGate.Review))
		}
		switch s.MergeGate.MergeMethod {
		case "", "squash", "merge", "rebase":
		default:
			problems = append(problems, fmt.Sprintf("merge_gate.merge_method must be squash, merge, or rebase, got %q", s.MergeGate.MergeMethod))
		}
		for i, c := range s.MergeGate.Checks {
			if c.Name == "" {
				problems = append(problems, fmt.Sprintf("merge_gate.checks[%d]: name is empty", i))
			}
			if len(c.Command) == 0 {
				problems = append(problems, fmt.Sprintf("merge_gate.checks[%d] (%q): command is empty", i, c.Name))
			}
			for j, a := range c.Command {
				if a == "" {
					problems = append(problems, fmt.Sprintf("merge_gate.checks[%d] (%q): command[%d] is empty", i, c.Name, j))
				}
			}
		}
	}
	if s.Checks != nil {
		seenBudget := map[string]bool{}
		for i, b := range s.Checks.Budgets {
			if b.Name == "" {
				problems = append(problems, fmt.Sprintf("checks.budgets[%d]: name is empty", i))
			} else if seenBudget[b.Name] {
				// A duplicate name would be silently shadowed by first-match-wins
				// resolution (action.ChecksConfig.BudgetFor) — the same silent-
				// shadow class the raw-key discipline refuses elsewhere.
				problems = append(problems, fmt.Sprintf("checks.budgets[%d]: duplicate name %q (first match wins; the later entry is dead)", i, b.Name))
			}
			seenBudget[b.Name] = true
			if d, err := time.ParseDuration(b.Budget); err != nil {
				problems = append(problems, fmt.Sprintf("checks.budgets[%d] (%q): budget %q is not a valid Go duration: %v", i, b.Name, b.Budget, err))
			} else if d <= 0 {
				problems = append(problems, fmt.Sprintf("checks.budgets[%d] (%q): budget %q must be positive", i, b.Name, b.Budget))
			}
		}
		if s.Checks.DefaultBudget != "" {
			if d, err := time.ParseDuration(s.Checks.DefaultBudget); err != nil {
				problems = append(problems, fmt.Sprintf("checks.default_budget %q is not a valid Go duration: %v", s.Checks.DefaultBudget, err))
			} else if d <= 0 {
				problems = append(problems, fmt.Sprintf("checks.default_budget %q must be positive", s.Checks.DefaultBudget))
			}
		}
		if s.Checks.MaxAttempts < 0 {
			problems = append(problems, fmt.Sprintf("checks.max_attempts must not be negative, got %d", s.Checks.MaxAttempts))
		}
		if s.Checks.LogTailBytes < 0 {
			problems = append(problems, fmt.Sprintf("checks.log_tail_bytes must not be negative, got %d", s.Checks.LogTailBytes))
		}
	}
	if s.ServeRefreshTimeout != "" {
		if d, err := time.ParseDuration(s.ServeRefreshTimeout); err != nil {
			problems = append(problems, fmt.Sprintf("serve_refresh_timeout %q is not a valid Go duration: %v", s.ServeRefreshTimeout, err))
		} else if d <= 0 {
			problems = append(problems, fmt.Sprintf("serve_refresh_timeout %q must be positive", s.ServeRefreshTimeout))
		}
	}
	problems = append(problems, landingQueueProblems(s)...)
	_, ruleProblems := rules.Compile(s.Content)
	problems = append(problems, ruleProblems...)
	return problems
}

// landingQueueProblems validates the landing_queue block: a present lease is
// positive, and with mechanical_merge every merge_signers key belongs to an
// identity-only role, so the two signer files never overlap.
func landingQueueProblems(s Settings) []string {
	lq := s.LandingQueue
	if lq == nil {
		return nil
	}
	var problems []string
	if lq.LeaseSeconds != nil && (*lq.LeaseSeconds <= 0 || int64(*lq.LeaseSeconds) > queue.MaxLeaseSeconds) {
		problems = append(problems, fmt.Sprintf("landing_queue.lease_seconds must be positive and at most %d, got %d", queue.MaxLeaseSeconds, *lq.LeaseSeconds))
	}
	if !lq.MechanicalMerge {
		return problems
	}
	if lq.MergeSigners == "" {
		return append(problems, "landing_queue.merge_signers is empty (required when mechanical_merge is true)")
	}
	fps, err := signers.FileFingerprints(lq.MergeSigners)
	if err != nil {
		return append(problems, fmt.Sprintf("landing_queue.merge_signers not readable (%s): %v", lq.MergeSigners, err))
	}
	for _, fp := range fps {
		role, ok := s.Roles[fp]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("landing_queue.merge_signers key %s is bound to no role in roles", fp))
		case !s.IdentityOnly(role):
			problems = append(problems, fmt.Sprintf("landing_queue.merge_signers key %s belongs to role %q, which is not in identity_only_roles (a signing role's key must never be a landing key)", fp, role))
		}
	}
	return problems
}
