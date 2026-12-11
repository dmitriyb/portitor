package gate

import (
	"path/filepath"
	"testing"
)

// TestMergeOfDefaultIntoBranch: a commit already on the default branch landed
// through the merge gate (GitHub made it, with a key allowed_signers does not
// list), so a merge of the default into a feature branch introduces only the
// merge commit itself.
func TestMergeOfDefaultIntoBranch(t *testing.T) {
	requireBins(t, "git", "ssh-keygen")
	e := newTestEnv(t)

	base := e.commitFile("README.md", "base")
	e.push("main")

	e.checkout("-b", "feature")
	feat := e.commitFile("a.txt", "a")
	e.push("feature")

	forgeKey := filepath.Join(e.dir, "forge_ed25519")
	genKey(t, forgeKey, "forge@example.com")
	e.checkout("main")
	e.signWith(forgeKey)
	landed := e.commitFile("m.txt", "m")
	e.signWith(e.goodKey)
	e.push("main")

	e.checkout("feature")
	mustGit(t, e.work, "merge", "--no-ff", "-m", "merge main", "main")
	merge := e.head()
	e.push("feature")

	cfg := Config{AllowedSigners: e.allowedSigners, RequireUpToDateWithDefault: true}

	t.Run("merge of the default accepted", func(t *testing.T) {
		vs, err := Check(e.bare, []RefUpdate{{OldSHA: feat, NewSHA: merge, Ref: "refs/heads/feature"}}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		assertRules(t, vs, nil)
	})

	// The exclusion covers only what the default holds: with the default named
	// as a branch that does not hold it, the same commit is checked again.
	t.Run("untrusted commit off the default still refused", func(t *testing.T) {
		vs, err := Check(e.bare, []RefUpdate{{OldSHA: base, NewSHA: landed, Ref: "refs/heads/side"}}, Config{AllowedSigners: e.allowedSigners, DefaultBranch: "trunk"})
		if err != nil {
			t.Fatal(err)
		}
		assertRules(t, vs, []string{"unsigned-or-untrusted-commit"})
	})
}
