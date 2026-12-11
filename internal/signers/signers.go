// Package signers parses OpenSSH allowed-signers lines per the consumer's
// grammar (principal first, then options, then the keytype+keydata pair) and
// fingerprints their keys the way git reports %GF. Shared by add-role (which
// writes allowed_signers and merge_signers) and config validation (which
// checks that merge_signers holds landing keys only).
package signers

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
)

// Entry is one parsed allowed-signers line.
type Entry struct {
	KeyType, KeyData string
	CertAuthority    bool
	GitNamespace     bool // namespaces option absent, or listing "git"
	TimeBoxed        bool // valid-after / valid-before present
}

// Live reports whether the entry would actually verify a git signature today,
// durably: git-namespace-valid and not time-boxed. Dedup counts ONLY live
// entries — a key blob appearing in a comment, a non-git-namespace line, or a
// time-boxed entry must not suppress appending the durable line the consumer
// needs.
func (e Entry) Live() bool { return e.GitNamespace && !e.TimeBoxed && !e.CertAuthority }

// ParseLine parses one line. ok is false for blank lines, comments, and lines
// with no positional key blob (they cannot be keys the consumer trusts).
func ParseLine(line string) (Entry, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return Entry{}, false
	}
	f := strings.Fields(trimmed)
	// The keytype search starts past the principal: a keytype-shaped principal
	// (a role named "sk-agent") must never be read as the keytype.
	kt, kd, idx, ok := keyBlobAt(f, 1)
	if !ok {
		return Entry{}, false
	}
	e := Entry{KeyType: kt, KeyData: kd, GitNamespace: true}
	// The options region (fields between the principal and the keytype) is
	// itself a single comma-separated list per the allowed_signers grammar
	// (e.g. `cert-authority,namespaces="git"`), and option values may be quoted
	// and contain commas. Split each field on commas OUTSIDE quotes so a
	// compound option token cannot hide cert-authority from the guard.
	for _, field := range f[1:idx] {
		for _, opt := range splitOptions(field) {
			lower := strings.ToLower(opt)
			switch {
			case lower == "cert-authority":
				e.CertAuthority = true
			case strings.HasPrefix(lower, "namespaces="):
				val := strings.Trim(opt[len("namespaces="):], `"`)
				e.GitNamespace = false
				for _, ns := range strings.Split(val, ",") {
					if strings.EqualFold(strings.TrimSpace(ns), "git") {
						e.GitNamespace = true
						break
					}
				}
			case strings.HasPrefix(lower, "valid-after="), strings.HasPrefix(lower, "valid-before="):
				e.TimeBoxed = true
			}
		}
	}
	return e, true
}

// KeyBlob finds the "<keytype> <keydata>" pair in a public-key line's tokens
// (which may carry a trailing comment); a pub file has no leading principal.
func KeyBlob(f []string) (keyType, keyData string, ok bool) {
	kt, kd, _, ok := keyBlobAt(f, 0)
	return kt, kd, ok
}

func keyBlobAt(f []string, start int) (keyType, keyData string, idx int, ok bool) {
	for i := start; i < len(f); i++ {
		if isKeyType(f[i]) && i+1 < len(f) {
			return f[i], f[i+1], i, true
		}
	}
	return "", "", 0, false
}

func isKeyType(tok string) bool {
	return strings.HasPrefix(tok, "ssh-") ||
		strings.HasPrefix(tok, "ecdsa-") ||
		strings.HasPrefix(tok, "sk-")
}

// splitOptions splits an options field on commas that are not inside a
// double-quoted value (a quoted namespaces list like "git,file" stays one).
func splitOptions(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
			cur.WriteRune(r)
		case r == ',' && !inQuote:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	out = append(out, cur.String())
	return out
}

// Fingerprint is the key's fingerprint as git reports it via %GF: "SHA256:"
// and the unpadded base64 of the SHA-256 of the decoded key blob.
func Fingerprint(keyData string) (string, error) {
	blob, err := base64.StdEncoding.DecodeString(keyData)
	if err != nil {
		return "", fmt.Errorf("key blob is not base64: %w", err)
	}
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), nil
}

// FileFingerprints returns the fingerprint of every key line in the file at
// path, in order. A cert-authority line is an error: the keys it certifies
// cannot be enumerated.
func FileFingerprints(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fps []string
	for i, line := range strings.Split(string(b), "\n") {
		e, ok := ParseLine(line)
		if !ok {
			continue
		}
		if e.CertAuthority {
			return nil, fmt.Errorf("line %d is a cert-authority entry; certified keys cannot be enumerated", i+1)
		}
		fp, err := Fingerprint(e.KeyData)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		fps = append(fps, fp)
	}
	return fps, nil
}
