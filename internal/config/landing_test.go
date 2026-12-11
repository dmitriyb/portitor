package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dmitriyb/portitor/internal/gate"
	"github.com/dmitriyb/portitor/internal/queue"
)

// landingKey generates a throwaway ed25519 key and returns its pub-file
// "<keytype> <keydata>" blob and the fingerprint as ssh-keygen reports it, so
// the production fingerprinting is checked against the tool, not against itself.
func landingKey(t *testing.T, dir, name string) (blob, fp string) {
	t.Helper()
	key := filepath.Join(dir, name)
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", name, "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(string(pub))
	out, err := exec.Command("ssh-keygen", "-l", "-f", key+".pub").Output()
	if err != nil {
		t.Fatalf("ssh-keygen -l: %v", err)
	}
	lf := strings.Fields(string(out))
	if len(lf) < 2 || !strings.HasPrefix(lf[1], "SHA256:") {
		t.Fatalf("unexpected ssh-keygen -l output %q", out)
	}
	return f[0] + " " + f[1], lf[1]
}

func TestParseLandingQueue(t *testing.T) {
	fp := "SHA256:" + strings.Repeat("A", 43)
	head := `{"format_version":1,"default_branch":"main","allowed_signers":"x","roles":{"` + fp + `":"reviewer"},`

	s, err := Parse([]byte(head + `"landing_queue":{"lease_seconds":45,"mechanical_merge":true,"merge_signers":"/m"}}`))
	if err != nil {
		t.Fatalf("landing_queue block refused: %v", err)
	}
	lq := s.LandingQueue
	if lq == nil || lq.LeaseSeconds == nil || *lq.LeaseSeconds != 45 || !lq.MechanicalMerge || lq.MergeSigners != "/m" {
		t.Fatalf("landing_queue decoded as %+v", lq)
	}

	s, err = Parse([]byte(head + `"landing_queue":{}}`))
	if err != nil || s.LandingQueue == nil {
		t.Fatalf("empty landing_queue block: lq=%+v err=%v", s.LandingQueue, err)
	}

	bad := map[string]string{
		"unknown key":       head + `"landing_queue":{"surprise":1}}`,
		"non-lowercase key": head + `"landing_queue":{"Lease_Seconds":45}}`,
		"duplicate key":     head + `"landing_queue":{"lease_seconds":1,"lease_seconds":2}}`,
	}
	for name, body := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(body)); err == nil {
				t.Fatalf("config should be refused: %s", body)
			}
		})
	}
}

func TestValidateLandingQueue(t *testing.T) {
	dir := t.TempDir()
	allowed := filepath.Join(dir, "allowed_signers")
	if err := os.WriteFile(allowed, []byte("principal ssh-ed25519 AAAA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mergerBlob, mergerFP := landingKey(t, dir, "merger")
	implBlob, implFP := landingKey(t, dir, "impl")

	writeSigners := func(t *testing.T, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "merge_signers")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mergerLine := "merger namespaces=\"git\" " + mergerBlob + "\n"

	base := func(lq *queue.Config) Settings {
		return Settings{FormatVersion: SupportedFormatVersion, IdentityOnlyRoles: []string{"merger"}, Config: gate.Config{
			DefaultBranch:  "main",
			AllowedSigners: allowed,
			Roles:          map[string]string{mergerFP: "merger", implFP: "implementer"},
			LandingQueue:   lq,
		}}
	}
	ival := func(n int) *int { return &n }

	if p := Validate(base(nil)); len(p) != 0 {
		t.Fatalf("absent landing_queue returned problems: %v", p)
	}

	tests := []struct {
		name string
		lq   func(t *testing.T) *queue.Config
		want string // substring of a problem; "" means no problem at all
	}{
		{"lease 0", func(*testing.T) *queue.Config { return &queue.Config{LeaseSeconds: ival(0)} }, "lease_seconds"},
		{"lease -1", func(*testing.T) *queue.Config { return &queue.Config{LeaseSeconds: ival(-1)} }, "lease_seconds"},
		{"lease positive", func(*testing.T) *queue.Config { return &queue.Config{LeaseSeconds: ival(30)} }, ""},
		{"empty block", func(*testing.T) *queue.Config { return &queue.Config{} }, ""},
		{"mechanical merge, empty merge_signers", func(*testing.T) *queue.Config {
			return &queue.Config{MechanicalMerge: true}
		}, "merge_signers"},
		{"mechanical merge, nonexistent path", func(*testing.T) *queue.Config {
			return &queue.Config{MechanicalMerge: true, MergeSigners: "/no/such/merge_signers"}
		}, "merge_signers"},
		{"key bound to a signing role", func(t *testing.T) *queue.Config {
			return &queue.Config{MechanicalMerge: true, MergeSigners: writeSigners(t, mergerLine+"implementer namespaces=\"git\" "+implBlob+"\n")}
		}, "not in identity_only_roles"},
		{"key bound to an identity-only role", func(t *testing.T) *queue.Config {
			return &queue.Config{MechanicalMerge: true, MergeSigners: writeSigners(t, mergerLine)}
		}, ""},
		{"key bound to no role", func(t *testing.T) *queue.Config {
			otherBlob, _ := landingKey(t, t.TempDir(), "other")
			return &queue.Config{MechanicalMerge: true, MergeSigners: writeSigners(t, "merger namespaces=\"git\" "+otherBlob+"\n")}
		}, "bound to no role"},
		{"cert-authority line", func(t *testing.T) *queue.Config {
			return &queue.Config{MechanicalMerge: true, MergeSigners: writeSigners(t, "ca cert-authority namespaces=\"git\" "+mergerBlob+"\n")}
		}, "cert-authority"},
		{"mechanical merge off, nonexistent path", func(*testing.T) *queue.Config {
			return &queue.Config{MechanicalMerge: false, MergeSigners: "/no/such/merge_signers"}
		}, ""},
		{"mechanical merge off, signing key in file", func(t *testing.T) *queue.Config {
			return &queue.Config{MergeSigners: writeSigners(t, "implementer namespaces=\"git\" "+implBlob+"\n")}
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			problems := Validate(base(tt.lq(t)))
			if tt.want == "" {
				if len(problems) != 0 {
					t.Fatalf("want no problems, got %v", problems)
				}
				return
			}
			for _, p := range problems {
				if strings.Contains(p, tt.want) {
					return
				}
			}
			t.Fatalf("no problem mentioning %q in %v", tt.want, problems)
		})
	}
}
