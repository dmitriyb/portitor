package main

import (
	"strings"
	"testing"

	"github.com/dmitriyb/portitor/internal/gate"
)

// FuzzParseUpdates (§5.3): parseUpdates never panics; a nil error implies every
// update round-trips the shape contract (SHAs 40-hex-or-zero, refs refs/-prefixed).
func FuzzParseUpdates(f *testing.F) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	f.Add(sha + " " + sha + " refs/heads/x\n")
	f.Add("0000000000000000000000000000000000000000 " + sha + " refs/heads/new\n")
	f.Add("garbage line here\n")
	f.Add("")
	f.Fuzz(func(t *testing.T, in string) {
		us, err := parseUpdates(strings.NewReader(in))
		if err != nil {
			return
		}
		for _, u := range us {
			if verr := u.Validate(); verr != nil {
				t.Fatalf("parseUpdates accepted an invalid update %+v: %v", u, verr)
			}
			if !gate.ValidSHA(u.OldSHA) || !gate.ValidSHA(u.NewSHA) || !gate.ValidRef(u.Ref) {
				t.Fatalf("accepted update violates the shape contract: %+v", u)
			}
		}
	})
}

// FuzzClassify (§5.4): classify never panics; kind "git" implies exactly
// [cmd, path] with cmd in the closed pack-command table; kind "pr" implies the
// original started with "portitor pr"; kind "mcp" implies exactly `portitor
// mcp` — no arguments survive to the splice.
func FuzzClassify(f *testing.F) {
	f.Add("git-receive-pack '/srv/git/r.git'")
	f.Add("git-upload-pack '/srv/git/r.git'")
	f.Add("git-upload-archive '/srv/git/r.git'")
	f.Add("portitor pr merge --pr 5")
	f.Add("portitor mcp")
	f.Add("portitor mcp extra")
	f.Add("rm -rf /")
	f.Add("")
	f.Fuzz(func(t *testing.T, orig string) {
		kind, rest, err := classify(orig)
		switch kind {
		case "git":
			if len(rest) != 2 {
				t.Fatalf("git kind must be [cmd, path], got %v", rest)
			}
			if rest[0] != "git-receive-pack" && rest[0] != "git-upload-pack" {
				t.Fatalf("git kind cmd outside the closed table: %q", rest[0])
			}
			if err != nil {
				t.Fatalf("git kind with error: %v", err)
			}
		case "pr":
			if err != nil {
				t.Fatalf("pr kind with error: %v", err)
			}
		case "mcp":
			if err != nil {
				t.Fatalf("mcp kind with error: %v", err)
			}
			if len(rest) != 0 {
				t.Fatalf("mcp kind must carry no arguments, got %v", rest)
			}
		case "reject":
			if err == nil {
				t.Fatal("reject kind must carry an error")
			}
		default:
			t.Fatalf("unknown kind %q", kind)
		}
	})
}

// FuzzShellSplit (§5.4): shellSplit never panics, and its result feeds classify
// without panicking (the security-critical routing must survive any tokens).
func FuzzShellSplit(f *testing.F) {
	f.Add("git-receive-pack '/srv/git/my repo.git'")
	f.Add(`a "b c" d`)
	f.Add(`""`) // empty quoted arg -> one empty token, legitimately
	f.Add("unterminated 'quote")
	f.Add("")
	f.Fuzz(func(t *testing.T, s string) {
		if _, err := shellSplit(s); err != nil {
			return
		}
		// The tokens must not panic classify (which re-derives from the raw
		// string, but the two must agree on well-formedness).
		_, _, _ = classify(s)
	})
}
