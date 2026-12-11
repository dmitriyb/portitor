package gate

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dmitriyb/portitor/internal/queue"
	"github.com/dmitriyb/portitor/internal/rules"
)

// The record file is JSON lines; the test-authored check command wraps the
// lines into the record envelope, so portitor itself parses no format.
const recordFile = "tracker/records.jsonl"

func jsonlCheck() rules.CheckDef {
	return rules.CheckDef{
		Command:     []string{"sh", "-c", `printf '{"records":['; paste -sd, records.jsonl; printf ']}'`},
		InputFile:   "records.jsonl",
		RecordsPath: "records",
	}
}

func closeReviewerOnly() *rules.ContentRules {
	return &rules.ContentRules{
		Version: 1,
		Semantic: &rules.SemanticRules{Files: []rules.SemanticFile{{
			Path:  recordFile,
			Check: jsonlCheck(),
			Rules: []rules.SemanticRule{{
				Name:   "close-reviewer-only",
				Match:  rules.Matcher{Type: "field", Field: "status", To: "closed", HasTo: true},
				Roles:  &rules.RolePredicate{NotIn: []string{"reviewer"}},
				Effect: "deny",
			}, {
				Name:   "remove-reviewer-only",
				Match:  rules.Matcher{Type: "record", Change: "removed"},
				Roles:  &rules.RolePredicate{NotIn: []string{"reviewer"}},
				Effect: "deny",
			}},
		}}},
	}
}

func rec(id, status, title string) string {
	return `{"id":"` + id + `","status":"` + status + `","title":"` + title + `"}`
}

func records(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

// landingEnv adds a landing key, listed only in merge_signers, to contentEnv.
type landingEnv struct {
	*contentEnv
	mergerKey string
}

func newLandingEnv(t *testing.T) *landingEnv {
	requireBins(t, "git", "ssh-keygen", "sh", "paste")
	e := &landingEnv{contentEnv: newContentEnv(t, closeReviewerOnly())}
	e.mergerKey = filepath.Join(e.dir, "merger")
	genKey(t, e.mergerKey, "merger@example.com")
	signers := filepath.Join(e.dir, "merge_signers")
	writeSigners(t, signers, map[string]string{"merger": e.mergerKey + ".pub"})
	e.cfg.Roles[fingerprint(t, e.mergerKey+".pub")] = "merger"
	e.cfg.LandingQueue = &queue.Config{MechanicalMerge: true, MergeSigners: signers}
	return e
}

func (e *landingEnv) git(args ...string) string {
	e.t.Helper()
	return strings.TrimSpace(mustGitOut(e.t, e.work, args...))
}

// setHead writes the queue file with one entry for branch, refreshed at t.
func (e *landingEnv) setHead(branch string, refreshed time.Time) {
	e.t.Helper()
	st := queue.State{Entries: []queue.Entry{{PR: 5, HeadRef: branch, Registered: refreshed, Refreshed: refreshed}}}
	b, err := json.Marshal(st)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(queue.Path(e.bare), b, 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// mergeMain merges main into the checked-out branch as the merger, resolving
// the record file with content when the merge conflicts there, and returns the
// merge commit. The branch is restored to before so each case starts fresh.
func (e *landingEnv) mergeMain(branch, mainRev, resolved string) string {
	e.t.Helper()
	e.git("checkout", "-q", branch)
	before := e.head()
	e.identity("merger@example.com", e.mergerKey)
	if out, err := gitTry(e.work, "merge", "--no-ff", "--no-commit", mainRev); err != nil && resolved == "" {
		e.t.Fatalf("merge %s into %s: %v\n%s", mainRev, branch, err, out)
	}
	if resolved != "" {
		e.write(recordFile, resolved)
	}
	m := e.commitAll("merge main")
	e.pushCandidate(m)
	e.git("reset", "-q", "--hard", before)
	return m
}

// pushCandidate makes a commit's objects present in the bare under a scratch
// ref, as a received push would.
func (e *landingEnv) pushCandidate(sha string) {
	e.t.Helper()
	mustGit(e.t, e.work, "push", "-q", "origin", sha+":refs/heads/cand-"+sha[:12])
}

func gitTry(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	return string(out), err
}

// assertLanding requires exactly the given rules, and each want substring in
// some landing violation's detail.
func assertLanding(t *testing.T, vs []Violation, wantRules []string, wantDetail ...string) {
	t.Helper()
	assertRules(t, vs, wantRules)
	for _, w := range wantDetail {
		found := false
		for _, v := range vs {
			if v.Rule == landingRule && strings.Contains(v.Detail, w) {
				found = true
			}
		}
		if !found {
			t.Fatalf("no %s violation mentions %q: %+v", landingRule, w, vs)
		}
	}
}

func TestLandingMerge(t *testing.T) {
	e := newLandingEnv(t)
	check := func(old, new, ref string) []Violation {
		t.Helper()
		vs, err := Check(e.bare, []RefUpdate{{OldSHA: old, NewSHA: new, Ref: ref}}, e.cfg)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		return vs
	}
	L := landingRule

	e.identity("impl@example.com", e.implKey)
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "open", "c"), rec("r4", "open", "d")))
	e.write("README.md", "one\ntwo\nthree\n")
	e.commitAll("base")
	e.git("push", "-q", "origin", "main")

	// feature: two implementer commits, the second changing r2.
	e.git("checkout", "-q", "-b", "feature")
	e.write("a.txt", "a\n")
	f1 := e.commitAll("f1")
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "B"), rec("r3", "open", "c"), rec("r4", "open", "d")))
	f2 := e.commitAll("f2")
	e.git("push", "-q", "origin", "feature")

	// side: changes r3 differently from what main will do, and README's line two.
	e.git("checkout", "-q", "main")
	e.git("checkout", "-q", "-b", "side")
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "open", "C"), rec("r4", "open", "d")))
	e.write("README.md", "one\nTWO-side\nthree\n")
	side := e.commitAll("side")
	e.git("push", "-q", "origin", "side")

	// Phase 1: main moves twice, by files feature does not touch.
	e.git("checkout", "-q", "main")
	e.write("m.txt", "m\n")
	e.commitAll("main1")
	e.write("n.txt", "n\n")
	e.commitAll("main2")
	e.git("push", "-q", "origin", "main")
	e.setHead("feature", time.Now())

	clean := e.mergeMain("feature", "main", "")
	t.Run("clean merge of the default accepted", func(t *testing.T) {
		assertRules(t, check(f2, clean, "refs/heads/feature"), nil)
	})
	t.Run("tree differs from the recomputed merge by one line", func(t *testing.T) {
		e.git("checkout", "-q", "feature")
		e.identity("merger@example.com", e.mergerKey)
		e.git("merge", "--no-ff", "--no-commit", "main")
		e.write("a.txt", "a\nextra\n")
		m := e.commitAll("merge main")
		e.pushCandidate(m)
		e.git("reset", "-q", "--hard", f2)
		assertLanding(t, check(f2, m, "refs/heads/feature"), []string{L}, `recomputed merge at "a.txt"`)
	})
	t.Run("first parent is not the old tip", func(t *testing.T) {
		e.git("checkout", "-q", "-b", "at-f1", f1)
		m := e.mergeMain("at-f1", "main", "")
		e.git("checkout", "-q", "feature")
		assertLanding(t, check(f2, m, "refs/heads/feature"), []string{L}, "first parent")
	})
	t.Run("second parent is not the current default tip", func(t *testing.T) {
		m := e.mergeMain("feature", "main^", "")
		assertLanding(t, check(f2, m, "refs/heads/feature"), []string{L}, "second parent")
	})
	t.Run("ref is not the head's", func(t *testing.T) {
		assertLanding(t, check(f2, clean, "refs/heads/other"), []string{L}, "queue head")
	})
	t.Run("head's lease lapsed", func(t *testing.T) {
		e.setHead("feature", time.Now().Add(-time.Hour))
		defer e.setHead("feature", time.Now())
		assertLanding(t, check(f2, clean, "refs/heads/feature"), []string{L}, "no head with a live lease")
	})
	t.Run("merger-signed non-merge commit", func(t *testing.T) {
		e.git("checkout", "-q", "feature")
		e.identity("merger@example.com", e.mergerKey)
		e.write("b.txt", "b\n")
		c := e.commitAll("merger authors a line")
		e.pushCandidate(c)
		e.git("reset", "-q", "--hard", f2)
		assertLanding(t, check(f2, c, "refs/heads/feature"), []string{L}, "1 parent(s)")
	})
	t.Run("two merger-signed commits in one push", func(t *testing.T) {
		e.git("checkout", "-q", "feature")
		e.identity("merger@example.com", e.mergerKey)
		e.write("b.txt", "b\n")
		e.commitAll("merger authors a line")
		e.git("merge", "--no-ff", "-q", "-m", "merge main", "main")
		m := e.head()
		e.pushCandidate(m)
		e.git("reset", "-q", "--hard", f2)
		vs := check(f2, m, "refs/heads/feature")
		for _, v := range vs {
			if v.Rule != L {
				t.Fatalf("unexpected rule %s: %+v", v.Rule, vs)
			}
		}
		assertLanding(t, vs, rulesOf(vs), "introduces 2 commits")
	})
	t.Run("block absent: a merger-signed merge is untrusted", func(t *testing.T) {
		off := e.cfg
		off.LandingQueue = nil
		vs, err := Check(e.bare, []RefUpdate{{OldSHA: f2, NewSHA: clean, Ref: "refs/heads/feature"}}, off)
		if err != nil {
			t.Fatal(err)
		}
		assertRules(t, vs, []string{"unsigned-or-untrusted-commit"})
	})
	t.Run("mechanical_merge off: a merger-signed merge is untrusted", func(t *testing.T) {
		off := e.cfg
		off.LandingQueue = &queue.Config{MergeSigners: e.cfg.LandingQueue.MergeSigners}
		vs, err := Check(e.bare, []RefUpdate{{OldSHA: f2, NewSHA: clean, Ref: "refs/heads/feature"}}, off)
		if err != nil {
			t.Fatal(err)
		}
		assertRules(t, vs, []string{"unsigned-or-untrusted-commit"})
	})

	// Phase 2: a reviewer closes r3 on main (adjacent to feature's r2) and
	// changes README's line two.
	e.git("checkout", "-q", "main")
	e.identity("reviewer@example.com", e.revKey)
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "closed", "c"), rec("r4", "open", "d")))
	e.write("README.md", "one\nTWO-main\nthree\n")
	e.commitAll("close r3")
	e.git("push", "-q", "origin", "main")

	merged := records(rec("r1", "open", "a"), rec("r2", "open", "B"), rec("r3", "closed", "c"), rec("r4", "open", "d"))
	t.Run("adjacent records merged record-wise, a reviewer's close among them", func(t *testing.T) {
		if _, err := gitTry(e.work, "merge-tree", "--write-tree", "feature", "main"); err == nil {
			t.Fatal("fixture: the record file must conflict textually")
		}
		m := e.mergeMain("feature", "main", merged)
		assertRules(t, check(f2, m, "refs/heads/feature"), nil)
	})
	t.Run("the record file's mode flipped", func(t *testing.T) {
		e.git("checkout", "-q", "feature")
		e.identity("merger@example.com", e.mergerKey)
		_, _ = gitTry(e.work, "merge", "--no-ff", "--no-commit", "main")
		e.write(recordFile, merged)
		if err := os.Chmod(filepath.Join(e.work, recordFile), 0o755); err != nil {
			t.Fatal(err)
		}
		m := e.commitAll("merge main")
		e.pushCandidate(m)
		e.git("reset", "-q", "--hard", f2)
		assertLanding(t, check(f2, m, "refs/heads/feature"), []string{L}, "as a file of mode 100644")
	})
	t.Run("records are not the record-wise merge", func(t *testing.T) {
		wrong := records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "closed", "c"), rec("r4", "open", "d"))
		m := e.mergeMain("feature", "main", wrong)
		assertLanding(t, check(f2, m, "refs/heads/feature"), []string{L}, "not the record-wise merge")
	})
	t.Run("a merger merge that also closes the head's own record", func(t *testing.T) {
		closesOwn := records(rec("r1", "open", "a"), rec("r2", "closed", "B"), rec("r3", "closed", "c"), rec("r4", "open", "d"))
		m := e.mergeMain("feature", "main", closesOwn)
		assertLanding(t, check(f2, m, "refs/heads/feature"), []string{L, "close-reviewer-only"}, "not the record-wise merge")
	})

	// side changed r3 and README differently from main: both conflict.
	t.Run("one record changed differently on both sides, and an undeclared conflict", func(t *testing.T) {
		e.setHead("side", time.Now())
		defer e.setHead("feature", time.Now())
		e.git("checkout", "-q", "side")
		e.identity("merger@example.com", e.mergerKey)
		_, _ = gitTry(e.work, "merge", "--no-ff", "--no-commit", "main")
		e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "closed", "C"), rec("r4", "open", "d")))
		e.write("README.md", "one\nTWO-main\nthree\n")
		m := e.commitAll("merge main")
		e.pushCandidate(m)
		e.git("reset", "-q", "--hard", side)
		// The resolved r3 matches no parent, so the close rule decides it too.
		assertLanding(t, check(side, m, "refs/heads/side"), []string{L, L, "close-reviewer-only"}, `record "r3"`, `conflicts in "README.md"`)
	})
}

// TestMergeRecordFromParentNotEvaluated: in a merge by a signing role, a record
// equal to its value in the second parent is not evaluated; one matching no
// parent is.
func TestMergeRecordFromParentNotEvaluated(t *testing.T) {
	e := newLandingEnv(t)
	e.identity("impl@example.com", e.implKey)
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "open", "c")))
	e.commitAll("base")
	e.git("push", "-q", "origin", "main")
	e.git("checkout", "-q", "-b", "feature")
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "B"), rec("r3", "open", "c")))
	tip := e.commitAll("edit r2")
	e.git("push", "-q", "origin", "feature")
	e.git("checkout", "-q", "main")
	e.identity("reviewer@example.com", e.revKey)
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "closed", "c")))
	e.commitAll("close r3")
	e.git("push", "-q", "origin", "main")

	merge := func(resolved string) string {
		e.git("checkout", "-q", "feature")
		e.identity("impl@example.com", e.implKey)
		_, _ = gitTry(e.work, "merge", "--no-ff", "--no-commit", "main")
		e.write(recordFile, resolved)
		m := e.commitAll("merge main")
		e.pushCandidate(m)
		e.git("reset", "-q", "--hard", tip)
		return m
	}
	t.Run("close from the second parent not evaluated", func(t *testing.T) {
		m := merge(records(rec("r1", "open", "a"), rec("r2", "open", "B"), rec("r3", "closed", "c")))
		vs, err := Check(e.bare, []RefUpdate{{OldSHA: tip, NewSHA: m, Ref: "refs/heads/feature"}}, e.cfg)
		if err != nil {
			t.Fatal(err)
		}
		assertRules(t, vs, nil)
	})
	t.Run("close matching no parent evaluated", func(t *testing.T) {
		m := merge(records(rec("r1", "closed", "a"), rec("r2", "open", "B"), rec("r3", "closed", "c")))
		vs, err := Check(e.bare, []RefUpdate{{OldSHA: tip, NewSHA: m, Ref: "refs/heads/feature"}}, e.cfg)
		if err != nil {
			t.Fatal(err)
		}
		assertRules(t, vs, []string{"close-reviewer-only"})
	})
}

func TestMergeRecords(t *testing.T) {
	r := func(v string) rules.Record { return rules.Record{"id": "x", "v": v} }
	set := func(kv ...any) map[string]rules.Record {
		m := map[string]rules.Record{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1].(rules.Record)
		}
		return m
	}
	base := set("a", r("0"), "b", r("0"), "c", r("0"), "d", r("0"), "e", r("0"))
	ours := set("a", r("1"), "b", r("0"), "c", r("2"), "d", r("3"), "n", r("o"))   // e removed
	theirs := set("a", r("0"), "b", r("1"), "c", r("2"), "d", r("4"), "e", r("0")) // d differs
	merged, conflicted := mergeRecords(base, ours, theirs)
	if strings.Join(conflicted, ",") != "d" {
		t.Fatalf("conflicted = %v, want [d]", conflicted)
	}
	want := set("a", r("1"), "b", r("1"), "c", r("2"), "n", r("o"))
	if id, differs := firstRecordDifference(merged, want); differs {
		t.Fatalf("merged differs at %q: %v", id, merged)
	}
}

func rulesOf(vs []Violation) []string {
	var out []string
	for _, v := range vs {
		out = append(out, v.Rule)
	}
	return out
}

// TestLandingMergeOddConflicts: a conflict in a declared file that is not a
// content conflict under one mode refuses, however the file is resolved.
func TestLandingMergeOddConflicts(t *testing.T) {
	e := newLandingEnv(t)
	e.identity("impl@example.com", e.implKey)
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "open", "c")))
	e.commitAll("base")
	e.git("push", "-q", "origin", "main")
	e.git("checkout", "-q", "-b", "feature")
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "B"), rec("r3", "open", "c")))
	tip := e.commitAll("edit r2")
	e.git("push", "-q", "origin", "feature")
	e.setHead("feature", time.Now())
	resolved := records(rec("r1", "open", "a"), rec("r2", "open", "B"), rec("r3", "open", "C"))

	landing := func(t *testing.T) []Violation {
		t.Helper()
		e.git("checkout", "-q", "feature")
		e.identity("merger@example.com", e.mergerKey)
		_, _ = gitTry(e.work, "merge", "--no-ff", "--no-commit", "main")
		e.write(recordFile, resolved)
		if err := os.Chmod(filepath.Join(e.work, recordFile), 0o644); err != nil {
			t.Fatal(err)
		}
		m := e.commitAll("merge main")
		e.pushCandidate(m)
		e.git("reset", "-q", "--hard", tip)
		vs, err := Check(e.bare, []RefUpdate{{OldSHA: tip, NewSHA: m, Ref: "refs/heads/feature"}}, e.cfg)
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}

	t.Run("modes differ across the stages", func(t *testing.T) {
		e.git("checkout", "-q", "main")
		e.identity("impl@example.com", e.implKey)
		e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "open", "C")))
		if err := os.Chmod(filepath.Join(e.work, recordFile), 0o755); err != nil {
			t.Fatal(err)
		}
		e.commitAll("edit r3, mode +x")
		e.git("push", "-q", "origin", "main")
		assertLanding(t, landing(t), []string{landingRule}, "not a content conflict")
	})
	t.Run("a stage is missing (modify/delete)", func(t *testing.T) {
		e.git("checkout", "-q", "main")
		e.identity("reviewer@example.com", e.revKey)
		e.git("rm", "-q", recordFile)
		e.commitAll("delete the record file")
		e.git("push", "-q", "origin", "main")
		vs := landing(t)
		for _, v := range vs {
			if v.Rule != landingRule {
				t.Fatalf("unexpected rule %s: %+v", v.Rule, vs)
			}
		}
		assertLanding(t, vs, rulesOf(vs), "not a content conflict")
	})
}

// TestMergeRemovalFromParentNotEvaluated: a record a merge drops because the
// second parent dropped it is not evaluated; one present in every parent is.
func TestMergeRemovalFromParentNotEvaluated(t *testing.T) {
	e := newLandingEnv(t)
	e.identity("impl@example.com", e.implKey)
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b"), rec("r3", "open", "c")))
	e.commitAll("base")
	e.git("push", "-q", "origin", "main")
	e.git("checkout", "-q", "-b", "feature")
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "B"), rec("r3", "open", "c")))
	tip := e.commitAll("edit r2")
	e.git("push", "-q", "origin", "feature")
	e.git("checkout", "-q", "main")
	e.identity("reviewer@example.com", e.revKey)
	e.write(recordFile, records(rec("r1", "open", "a"), rec("r2", "open", "b")))
	e.commitAll("remove r3")
	e.git("push", "-q", "origin", "main")

	merge := func(t *testing.T, resolved string) []Violation {
		t.Helper()
		e.git("checkout", "-q", "feature")
		e.identity("impl@example.com", e.implKey)
		_, _ = gitTry(e.work, "merge", "--no-ff", "--no-commit", "main")
		e.write(recordFile, resolved)
		m := e.commitAll("merge main")
		e.pushCandidate(m)
		e.git("reset", "-q", "--hard", tip)
		vs, err := Check(e.bare, []RefUpdate{{OldSHA: tip, NewSHA: m, Ref: "refs/heads/feature"}}, e.cfg)
		if err != nil {
			t.Fatal(err)
		}
		return vs
	}
	t.Run("removal from the second parent not evaluated", func(t *testing.T) {
		assertRules(t, merge(t, records(rec("r1", "open", "a"), rec("r2", "open", "B"))), nil)
	})
	t.Run("removal of a record every parent holds evaluated", func(t *testing.T) {
		assertRules(t, merge(t, records(rec("r2", "open", "B"))), []string{"remove-reviewer-only"})
	})
}
