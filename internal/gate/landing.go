package gate

import (
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/dmitriyb/portitor/internal/check"
	"github.com/dmitriyb/portitor/internal/git"
	"github.com/dmitriyb/portitor/internal/queue"
	"github.com/dmitriyb/portitor/internal/rules"
)

// landingRule is the stable violation id of a landing identity's commit that is
// not the merge the gate reproduces.
const landingRule = "landing-merge-not-mechanical"

// landingMergeViolations decides a commit merge_signers verified: it must be the
// update's only commit, a two-parent merge of the current default onto the
// branch's old tip, on the queue head's branch, and reproduce the merge
// (spec/gate/arch_pre_receive.md, landing-merge-not-mechanical). One violation
// per failed condition.
func landingMergeViolations(repoDir string, u RefUpdate, commit string, nCommits int, defRef string, lq *queue.Config, comp *rules.Compiled, recCache map[string]map[string]rules.Record) ([]Violation, error) {
	var problems []string
	if nCommits != 1 {
		problems = append(problems, fmt.Sprintf("the update introduces %d commits; a landing merge must be the only one", nCommits))
	}
	parents, err := commitParents(repoDir, commit)
	if err != nil {
		return nil, err
	}
	if len(parents) != 2 {
		problems = append(problems, fmt.Sprintf("it has %d parent(s); a landing merge has exactly two", len(parents)))
	} else {
		if u.IsCreate() || parents[0] != u.OldSHA {
			problems = append(problems, fmt.Sprintf("its first parent %s is not the branch's old tip %s", shortSHA(parents[0]), shortSHA(u.OldSHA)))
		}
		exists, err := refExists(repoDir, defRef)
		if err != nil {
			return nil, err
		}
		if !exists {
			problems = append(problems, fmt.Sprintf("the default branch %s does not exist", defRef))
		} else {
			tip, err := git.OutputHermetic(repoDir, "rev-parse", defRef)
			if err != nil {
				return nil, err
			}
			if tip = strings.TrimSpace(tip); parents[1] != tip {
				problems = append(problems, fmt.Sprintf("its second parent %s is not the current default tip %s", shortSHA(parents[1]), shortSHA(tip)))
			}
		}
	}

	st, err := queue.Read(repoDir)
	if err != nil {
		return nil, err
	}
	live := st.Live(time.Now(), lq.Lease())
	switch {
	case len(live) == 0:
		problems = append(problems, "the landing queue has no head with a live lease")
	case u.Ref != "refs/heads/"+live[0].HeadRef:
		problems = append(problems, fmt.Sprintf("the ref is not the branch %q of the queue head, PR #%d", live[0].HeadRef, live[0].PR))
	}

	var vs []Violation
	if len(parents) == 2 {
		mp, mvs, err := mergeProblems(repoDir, u.Ref, commit, parents[0], parents[1], comp, recCache)
		if err != nil {
			return nil, err
		}
		problems = append(problems, mp...)
		vs = mvs
	}
	for _, p := range problems {
		vs = append(vs, Violation{Ref: u.Ref, Rule: landingRule, Detail: fmt.Sprintf("commit %s: %s", shortSHA(commit), p)})
	}
	return vs, nil
}

// stageEntry is one conflicted-file entry of merge-tree's output.
type stageEntry struct{ mode, oid string }

// mergeProblems compares the commit's tree with the merge of first and second
// as git merge-tree computes it. A conflicted path is accepted only for a
// declared semantic file whose records equal the record-wise merge of its
// stages; every other path must be merge-tree's.
func mergeProblems(repoDir, ref, commit, first, second string, comp *rules.Compiled, recCache map[string]map[string]rules.Record) ([]string, []Violation, error) {
	out, err := git.OutputHermetic(repoDir, "merge-tree", "--write-tree", "-z", "--no-messages", first, second)
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 1 {
			return nil, nil, fmt.Errorf("merge-tree for %s: %w", shortSHA(commit), err)
		}
	}
	tree, conflicts, err := parseMergeTree(out)
	if err != nil {
		return nil, nil, fmt.Errorf("merge-tree for %s: %w", shortSHA(commit), err)
	}
	diff, err := treeDiff(repoDir, tree, commit+"^{tree}")
	if err != nil {
		return nil, nil, err
	}

	declared := map[string]*rules.CompiledFile{}
	if comp != nil {
		for _, f := range comp.Files {
			declared[f.Path] = f
		}
	}
	var problems []string
	var vs []Violation
	paths := make([]string, 0, len(conflicts))
	for p := range conflicts {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, path := range paths {
		stages := conflicts[path]
		f := declared[path]
		if f == nil {
			problems = append(problems, fmt.Sprintf("the merge conflicts in %q, which is not a declared semantic file", path))
			continue
		}
		base, b1 := stages[1]
		ours, b2 := stages[2]
		theirs, b3 := stages[3]
		if !b1 || !b2 || !b3 || base.mode != ours.mode || ours.mode != theirs.mode {
			problems = append(problems, fmt.Sprintf("the merge conflict in %q is not a content conflict of one file under one mode", path))
			continue
		}
		pushed, ok := diff[path]
		if !ok || pushed.mode != ours.mode {
			problems = append(problems, fmt.Sprintf("the commit does not carry %q as a file of mode %s", path, ours.mode))
			continue
		}
		p, pvs, err := recordMergeProblems(repoDir, ref, commit, f, base.oid, ours.oid, theirs.oid, pushed.oid, recCache)
		if err != nil {
			return nil, nil, err
		}
		problems = append(problems, p...)
		vs = append(vs, pvs...)
	}
	diffPaths := make([]string, 0, len(diff))
	for p := range diff {
		diffPaths = append(diffPaths, p)
	}
	sort.Strings(diffPaths)
	for _, p := range diffPaths {
		if _, resolved := conflicts[p]; !resolved {
			problems = append(problems, fmt.Sprintf("its tree differs from the recomputed merge at %q", p))
		}
	}
	return problems, vs, nil
}

// parseMergeTree reads `merge-tree --write-tree -z --no-messages` output: the
// tree id, then "<mode> <oid> <stage>\t<path>" per conflicted-file entry.
func parseMergeTree(out string) (string, map[string]map[int]stageEntry, error) {
	toks := strings.Split(out, "\x00")
	tree := strings.TrimSpace(toks[0])
	if !ValidSHA(tree) {
		return "", nil, fmt.Errorf("unexpected tree id %q", tree)
	}
	conflicts := map[string]map[int]stageEntry{}
	for _, t := range toks[1:] {
		if t == "" {
			continue
		}
		meta, path, ok := strings.Cut(t, "\t")
		f := strings.Fields(meta)
		if !ok || path == "" || len(f) != 3 || len(f[2]) != 1 || f[2][0] < '1' || f[2][0] > '3' {
			return "", nil, fmt.Errorf("unexpected conflict entry %q", t)
		}
		if conflicts[path] == nil {
			conflicts[path] = map[int]stageEntry{}
		}
		conflicts[path][int(f[2][0]-'0')] = stageEntry{mode: f[0], oid: f[1]}
	}
	return tree, conflicts, nil
}

// treeDiff lists every path whose entry differs between two trees, with its
// mode and blob on the second side (mode 000000 when the second side lacks it).
func treeDiff(repoDir, from, to string) (map[string]stageEntry, error) {
	out, err := git.OutputHermetic(repoDir, "diff-tree", "-r", "-z", "--no-renames", from, to, "--")
	if err != nil {
		return nil, err
	}
	toks := strings.Split(out, "\x00")
	diff := map[string]stageEntry{}
	for i := 0; i < len(toks); i++ {
		if toks[i] == "" {
			continue
		}
		f := strings.Fields(strings.TrimPrefix(toks[i], ":"))
		if len(f) != 5 || i+1 >= len(toks) || toks[i+1] == "" {
			return nil, fmt.Errorf("diff-tree: unexpected entry %q", toks[i])
		}
		diff[toks[i+1]] = stageEntry{mode: f[1], oid: f[3]}
		i++
	}
	return diff, nil
}

// recordMergeProblems requires the pushed blob's records to equal the
// record-wise merge of the base, ours and theirs blobs, each read through the
// file's check command.
func recordMergeProblems(repoDir, ref, commit string, f *rules.CompiledFile, base, ours, theirs, pushed string, recCache map[string]map[string]rules.Record) ([]string, []Violation, error) {
	sides := []struct{ name, oid string }{{"base", base}, {"ours", ours}, {"theirs", theirs}, {"pushed", pushed}}
	recs := make([]map[string]rules.Record, len(sides))
	for i, side := range sides {
		r, err := fileRecords(repoDir, f, side.oid, recCache)
		if err != nil {
			var rej *check.ContentRejectedError
			if errors.As(err, &rej) {
				return nil, []Violation{{Ref: ref, Rule: "semantic-check-failed",
					Detail: fmt.Sprintf("commit %s: %s (%s side of the merge): %v", shortSHA(commit), f.Path, side.name, rej)}}, nil
			}
			return nil, nil, fmt.Errorf("%s (%s side of the merge %s): %w", f.Path, side.name, shortSHA(commit), err)
		}
		recs[i] = r
	}
	merged, conflicted := mergeRecords(recs[0], recs[1], recs[2])
	var problems []string
	for _, id := range conflicted {
		problems = append(problems, fmt.Sprintf("record %q of %s changed differently on both sides", id, f.Path))
	}
	if len(conflicted) > 0 {
		return problems, nil, nil
	}
	if id, differs := firstRecordDifference(merged, recs[3]); differs {
		problems = append(problems, fmt.Sprintf("the records of %s are not the record-wise merge of its base, ours and theirs (first difference at id %q)", f.Path, id))
	}
	return problems, nil, nil
}

// mergeRecords merges three record sets per id: a record changed on one side
// only takes that side (adding or removing it included); changed on both sides
// to the same value takes that value; changed on both differently is a
// conflict, returned in id order.
func mergeRecords(base, ours, theirs map[string]rules.Record) (map[string]rules.Record, []string) {
	ids := map[string]bool{}
	for _, m := range []map[string]rules.Record{base, ours, theirs} {
		for id := range m {
			ids[id] = true
		}
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	slices.Sort(sorted)

	merged := map[string]rules.Record{}
	var conflicted []string
	for _, id := range sorted {
		b, bok := base[id]
		o, ook := ours[id]
		t, tok := theirs[id]
		var take rules.Record
		var present bool
		switch {
		case sameRecord(o, ook, b, bok):
			take, present = t, tok
		case sameRecord(t, tok, b, bok), sameRecord(o, ook, t, tok):
			take, present = o, ook
		default:
			conflicted = append(conflicted, id)
			continue
		}
		if present {
			merged[id] = take
		}
	}
	return merged, conflicted
}

func sameRecord(x rules.Record, xok bool, y rules.Record, yok bool) bool {
	return xok == yok && (!xok || reflect.DeepEqual(x, y))
}

// firstRecordDifference reports the first id, in order, at which two record
// sets differ.
func firstRecordDifference(a, b map[string]rules.Record) (string, bool) {
	ids := map[string]bool{}
	for id := range a {
		ids[id] = true
	}
	for id := range b {
		ids[id] = true
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	slices.Sort(sorted)
	for _, id := range sorted {
		x, xok := a[id]
		y, yok := b[id]
		if !sameRecord(x, xok, y, yok) {
			return id, true
		}
	}
	return "", false
}
