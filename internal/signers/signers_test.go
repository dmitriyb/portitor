package signers

import (
	"crypto/sha256"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSignerLineGrammar pins parseSignerLine against the consumer's grammar.
func TestSignerLineGrammar(t *testing.T) {
	if _, ok := ParseLine(""); ok {
		t.Error("blank line is not an entry")
	}
	if _, ok := ParseLine("# comment ssh-ed25519 AAAA"); ok {
		t.Error("comment is not an entry")
	}
	if _, ok := ParseLine("principal-only"); ok {
		t.Error("line with no key blob is not an entry")
	}
	e, ok := ParseLine(`role namespaces="git" ssh-ed25519 KEYDATA`)
	if !ok || !e.Live() || e.KeyData != "KEYDATA" {
		t.Fatalf("plain git entry should be live: %+v ok=%v", e, ok)
	}
	e, _ = ParseLine(`role namespaces="file,ssh" ssh-ed25519 KEYDATA`)
	if e.GitNamespace || e.Live() {
		t.Fatalf("non-git namespaces must not be live: %+v", e)
	}
	e, _ = ParseLine(`role namespaces="file,GIT" ssh-ed25519 KEYDATA`)
	if !e.GitNamespace {
		t.Fatalf("namespace matching is case-insensitive: %+v", e)
	}
	e, _ = ParseLine(`role valid-before="20301231" ssh-ed25519 KEYDATA`)
	if !e.TimeBoxed || e.Live() {
		t.Fatalf("time-boxed entry must not count as live: %+v", e)
	}
	e, _ = ParseLine(`role cert-authority ssh-ed25519 KEYDATA`)
	if !e.CertAuthority || e.Live() {
		t.Fatalf("cert-authority must be flagged: %+v", e)
	}
	// cert-authority in the standard comma-joined options form must still flag.
	e, _ = ParseLine(`ca cert-authority,namespaces="git" ssh-ed25519 KEYDATA`)
	if !e.CertAuthority {
		t.Fatalf("comma-joined cert-authority must be flagged: %+v", e)
	}
	// A quoted namespaces value containing a comma stays one option.
	e, _ = ParseLine(`role namespaces="git,file" ssh-ed25519 KEYDATA`)
	if !e.GitNamespace {
		t.Fatalf("quoted multi-namespace should include git: %+v", e)
	}
	e, _ = ParseLine(`role namespaces="file,other" ssh-ed25519 KEYDATA`)
	if e.GitNamespace {
		t.Fatalf("non-git quoted namespaces must not be git: %+v", e)
	}
	// A keytype-shaped principal must not shift the positional parse.
	e, _ = ParseLine(`sk-agent namespaces="git" ssh-ed25519 REALKEY`)
	if e.KeyType != "ssh-ed25519" || e.KeyData != "REALKEY" {
		t.Fatalf("keytype-shaped principal mis-parsed: %+v", e)
	}
}

// FuzzSignerLineKeyBlob (§5.6): a keytype-shaped principal or comment never
// shifts the extracted key blob; parseSignerLine never panics and, when it
// reports an entry, the keydata is a real field of the line.
func FuzzSignerLineKeyBlob(f *testing.F) {
	f.Add(`role namespaces="git" ssh-ed25519 KEYDATA`)
	f.Add(`sk-agent namespaces="git" ssh-ed25519 REALKEY comment`)
	f.Add(`ssh-bot cert-authority ecdsa-sha2-nistp256 BLOB`)
	f.Add("# comment ssh-ed25519 X")
	f.Add("")
	f.Fuzz(func(t *testing.T, line string) {
		e, ok := ParseLine(line)
		if !ok {
			return
		}
		fields := strings.Fields(line)
		// The extracted (keytype, keydata) must be an adjacent field pair at
		// index >= 1 (field[0] is the principal — a keytype-shaped principal
		// must never be read as the keytype). A byte-identical principal and
		// keytype is legitimate, so we search from index 1, not "first match".
		found := false
		for i := 1; i+1 < len(fields); i++ {
			if fields[i] == e.KeyType && fields[i+1] == e.KeyData {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("extracted pair (%q,%q) is not an adjacent field pair past the principal in %q", e.KeyType, e.KeyData, line)
		}
	})
}

// TestFingerprintMatchesSSHKeygen: the Go fingerprint equals the one
// ssh-keygen (and so git's %GF) reports for the same key.
func TestFingerprintMatchesSSHKeygen(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not available")
	}
	dir := t.TempDir()
	key := filepath.Join(dir, "k")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "t", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}
	out, err := exec.Command("ssh-keygen", "-l", "-f", key+".pub").Output()
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Fields(string(out))[1]
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	_, kd, ok := KeyBlob(strings.Fields(string(pub)))
	if !ok {
		t.Fatalf("no key blob in %q", pub)
	}
	got, err := Fingerprint(kd)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("Fingerprint = %s, ssh-keygen = %s", got, want)
	}

	signers := filepath.Join(dir, "signers")
	body := "# a comment\nmerger namespaces=\"git\" " + strings.Join(strings.Fields(string(pub))[:2], " ") + "\n"
	if err := os.WriteFile(signers, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	fps, err := FileFingerprints(signers)
	if err != nil || len(fps) != 1 || fps[0] != want {
		t.Fatalf("FileFingerprints = %v, %v; want [%s]", fps, err, want)
	}
	if err := os.WriteFile(signers, []byte("ca cert-authority "+strings.Join(strings.Fields(string(pub))[:2], " ")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := FileFingerprints(signers); err == nil {
		t.Fatal("a cert-authority line must be refused")
	}
}

func TestFingerprintRejectsNonBase64(t *testing.T) {
	if _, err := Fingerprint("not base64!"); err == nil {
		t.Fatal("want an error")
	}
	sum := sha256.Sum256([]byte("x"))
	got, err := Fingerprint(base64.StdEncoding.EncodeToString([]byte("x")))
	if err != nil || got != "SHA256:"+base64.RawStdEncoding.EncodeToString(sum[:]) {
		t.Fatalf("got %s, %v", got, err)
	}
}
