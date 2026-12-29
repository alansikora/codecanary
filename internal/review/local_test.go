package review

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// localRepo builds a repo with main (a.txt, b.txt) and checks out "feature".
func localRepo(t *testing.T) gitRepo {
	t.Helper()
	isolateGit(t)
	r := gitRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	r.write("a.txt", "one\ntwo\nthree\n")
	r.write("b.txt", "bee\n")
	r.write(".gitignore", "*.log\n")
	r.commitAll("init")
	r.git("checkout", "-q", "-b", "feature")
	t.Chdir(r.dir)
	return r
}

func TestFetchLocalDiffDirtyOnlyBranchIsReviewed(t *testing.T) {
	r := localRepo(t)
	r.write("a.txt", "one\nTWO\nthree\n")

	pr, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatalf("FetchLocalDiff: %v", err)
	}
	if len(pr.Files) != 1 || pr.Files[0] != "a.txt" {
		t.Fatalf("Files = %v, want [a.txt]", pr.Files)
	}
	if !strings.Contains(pr.Diff, "+TWO") {
		t.Errorf("diff misses the uncommitted line:\n%s", pr.Diff)
	}
	if pr.MergeBaseSHA != r.git("rev-parse", "main") {
		t.Errorf("MergeBaseSHA = %q", pr.MergeBaseSHA)
	}
	if pr.TreeSHA == "" || pr.TreeSHA == r.git("rev-parse", "HEAD^{tree}") {
		t.Errorf("TreeSHA = %q, want the dirty snapshot", pr.TreeSHA)
	}
}

func TestFetchLocalDiffNothingChanged(t *testing.T) {
	localRepo(t)
	_, err := FetchLocalDiff("main")
	if err == nil || err.Error() != "no changes found between main and the working tree" {
		t.Fatalf("err = %v", err)
	}
}

func TestFetchLocalDiffCommittedAndUncommittedTogether(t *testing.T) {
	r := localRepo(t)
	r.write("b.txt", "bee\nbuzz\n")
	r.commitAll("unrelated commit")
	r.write("a.txt", "one\nTWO\nthree\n") // tracked, unstaged
	r.write("c.txt", "new\n")             // untracked
	r.write("noise.log", "ignored\n")     // ignored
	r.git("rm", "-q", "--cached", "-f", "b.txt")

	pr, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatal(err)
	}
	// b.txt was committed with a change, then removed from the index only:
	// `git add -A` records it as deleted from the tree... it still exists on
	// disk, so it is untracked again and present with its content.
	want := map[string]bool{"a.txt": true, "b.txt": true, "c.txt": true}
	for _, f := range pr.Files {
		if !want[f] {
			t.Errorf("unexpected file %s in %v", f, pr.Files)
		}
		delete(want, f)
	}
	if len(want) != 0 {
		t.Errorf("files missing from review: %v", want)
	}
	if strings.Contains(pr.Diff, "noise.log") {
		t.Error("ignored file is in the diff")
	}
	if !strings.Contains(pr.Diff, "+new") || !strings.Contains(pr.Diff, "+TWO") || !strings.Contains(pr.Diff, "+buzz") {
		t.Errorf("diff incomplete:\n%s", pr.Diff)
	}
}

func TestFetchLocalDiffDeletedFile(t *testing.T) {
	r := localRepo(t)
	if err := os.Remove(r.dir + "/b.txt"); err != nil {
		t.Fatal(err)
	}
	pr, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pr.Diff, "deleted file mode") || !strings.Contains(pr.Diff, "-bee") {
		t.Fatalf("diff=\n%s", pr.Diff)
	}
	// Deleted files are not in Files (FilesFromDiff lists post-image paths,
	// as for a PR), and reading one is skipped quietly.
	fc := FetchFileContents([]string{"b.txt"}, nil, 1<<20, 1<<20)
	if _, ok := fc.Contents["b.txt"]; ok {
		t.Error("deleted file has contents")
	}
}

func TestFetchLocalDiffUntrackedFileContents(t *testing.T) {
	r := localRepo(t)
	r.write("new.txt", "fresh\n")
	pr, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatal(err)
	}
	fc := FetchFileContents(pr.Files, nil, 1<<20, 1<<20)
	if fc.Contents["new.txt"] != "fresh\n" {
		t.Errorf("contents = %v", fc.Contents)
	}
	// A finding on the untracked file's line validates against the diff.
	got := validateFindings([]Finding{{ID: "x", File: "new.txt", Line: 1, Severity: "bug", Title: "t", Description: "d"}}, pr.Files, pr.ValidationDiff())
	if len(got) != 1 {
		t.Errorf("finding on an untracked line was dropped")
	}
}

func TestWorkingTreeSnapshotLeavesUserStateAlone(t *testing.T) {
	r := localRepo(t)
	r.write("a.txt", "one\nTWO\nthree\n")
	r.write("c.txt", "new\n")
	r.git("add", "a.txt")

	indexPath := r.git("rev-parse", "--git-path", "index")
	if !strings.HasPrefix(indexPath, "/") {
		indexPath = r.dir + "/" + indexPath
	}
	statusBefore := r.git("status", "--porcelain") // refreshes the index; do it first
	before, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	statBefore, _ := os.Stat(indexPath)

	if _, err := WorkingTreeSnapshot(); err != nil {
		t.Fatal(err)
	}

	after, _ := os.ReadFile(indexPath)
	statAfter, _ := os.Stat(indexPath)
	if string(before) != string(after) || !statBefore.ModTime().Equal(statAfter.ModTime()) {
		t.Error("the user's index changed")
	}
	if got := r.git("status", "--porcelain"); got != statusBefore {
		t.Errorf("status changed:\n%s\nvs\n%s", statusBefore, got)
	}
}

func TestWorkingTreeSnapshotCleanEqualsHeadTree(t *testing.T) {
	r := localRepo(t)
	r.write("x.txt", "x\n")
	r.commitAll("more")
	got, err := WorkingTreeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if want := r.git("rev-parse", "HEAD^{tree}"); got != want {
		t.Errorf("snapshot %s != HEAD^{tree} %s", got, want)
	}
}

func TestPRDataHasNoTreeInPRMode(t *testing.T) {
	if pr := (&PRData{}); pr.TreeSHA != "" || pr.MergeBaseSHA != "" {
		t.Fatal("zero PRData must have empty local fields")
	}
}

func TestRequireCleanWorkingTree(t *testing.T) {
	r := localRepo(t)
	if err := RequireCleanWorkingTree(); err != nil {
		t.Fatalf("clean tree refused: %v", err)
	}
	r.write("a.txt", "changed\n")
	r.write("u.txt", "u\n")
	err := RequireCleanWorkingTree()
	want := "--require-clean: the working tree has uncommitted or untracked changes (commit, stash or remove them):\n M a.txt\n?? u.txt"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %q, want %q", err, want)
	}
}

func TestLocalIncrementalDiffByTrees(t *testing.T) {
	r := localRepo(t)
	t.Setenv("HOME", t.TempDir())
	r.write("a.txt", "one\nTWO\nthree\n")
	first, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatal(err)
	}
	head := r.git("rev-parse", "HEAD")
	w := &LocalPlatform{Branch: "feature"}
	if err := w.SaveState(&ReviewResult{SHA: head, Tree: first.TreeSHA, MergeBase: first.MergeBaseSHA}, nil, false); err != nil {
		t.Fatal(err)
	}

	// HEAD did not move; the working tree did.
	r.write("c.txt", "added later\n")
	second, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatal(err)
	}
	p := &LocalPlatform{Branch: "feature"}
	_, prevSHA, _ := p.LoadPreviousFindings()
	if prevSHA != head {
		t.Fatalf("prevSHA = %s", prevSHA)
	}
	inc, err := p.GetIncrementalDiff(prevSHA, second)
	if err != nil {
		t.Fatal(err)
	}
	if files := FilesFromDiff(inc); len(files) != 1 || files[0] != "c.txt" {
		t.Errorf("incremental files = %v\n%s", files, inc)
	}

	// Nothing changed since the last round.
	same, _ := FetchLocalDiff("main")
	p2 := &LocalPlatform{Branch: "feature"}
	p2.LoadPreviousFindings()
	if inc, err := p2.GetIncrementalDiff(head, &PRData{TreeSHA: first.TreeSHA, MergeBaseSHA: first.MergeBaseSHA, Files: same.Files}); err != nil || inc != "" {
		t.Errorf("unchanged tree: diff %q err %v", inc, err)
	}
}

func TestLocalIncrementalDiffLegacyStateWithoutTree(t *testing.T) {
	r := localRepo(t)
	t.Setenv("HOME", t.TempDir())
	r.write("a.txt", "one\nTWO\nthree\n")
	reviewed := r.commitAll("first")
	if err := (StateStore{}).Save("feature", &LocalState{SHA: reviewed, Branch: "feature"}); err != nil {
		t.Fatal(err)
	}
	r.write("b.txt", "bee\nlegacy\n")
	r.commitAll("second")

	pr, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatal(err)
	}
	p := &LocalPlatform{Branch: "feature"}
	_, prevSHA, _ := p.LoadPreviousFindings()
	if p.previousTree != "" {
		t.Fatal("legacy state must have no tree")
	}
	inc, err := p.GetIncrementalDiff(prevSHA, pr)
	if err != nil {
		t.Fatal(err)
	}
	if files := FilesFromDiff(inc); len(files) != 1 || files[0] != "b.txt" {
		t.Errorf("legacy incremental files = %v", files)
	}
}

func TestLocalIncrementalMissingTreeFallsBack(t *testing.T) {
	r := localRepo(t)
	t.Setenv("HOME", t.TempDir())
	r.write("a.txt", "one\nTWO\nthree\n")
	reviewed := r.commitAll("first")
	missing := strings.Repeat("a", 40)
	if err := (StateStore{}).Save("feature", &LocalState{SHA: reviewed, Tree: missing, Branch: "feature"}); err != nil {
		t.Fatal(err)
	}
	r.write("b.txt", "bee\nmore\n")
	pr, _ := FetchLocalDiff("main")
	p := &LocalPlatform{Branch: "feature"}
	_, prevSHA, _ := p.LoadPreviousFindings()
	inc, err := p.GetIncrementalDiff(prevSHA, pr)
	if err != nil || !strings.Contains(inc, "+more") {
		t.Errorf("fallback diff = %q err %v", inc, err)
	}
}

// After a rebase the two snapshots also differ by the base's own changes, so
// the tree-to-tree diff is not used: the commit-based path filters them out.
func TestLocalIncrementalDiffAfterRebaseIgnoresBaseChanges(t *testing.T) {
	r := localRepo(t)
	t.Setenv("HOME", t.TempDir())
	r.write("a.txt", "one\nTWO\nthree\n")
	reviewed := r.commitAll("first")
	first, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatal(err)
	}
	w := &LocalPlatform{Branch: "feature"}
	if err := w.SaveState(&ReviewResult{SHA: reviewed, Tree: first.TreeSHA, MergeBase: first.MergeBaseSHA}, nil, false); err != nil {
		t.Fatal(err)
	}

	// The base moves, and the branch is rebased onto it without other changes.
	r.git("checkout", "-q", "main")
	r.write("base-only.txt", "from the base\n")
	r.commitAll("base moves")
	r.git("checkout", "-q", "feature")
	r.git("rebase", "-q", "main")

	second, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatal(err)
	}
	p := &LocalPlatform{Branch: "feature"}
	_, prevSHA, _ := p.LoadPreviousFindings()
	inc, err := p.GetIncrementalDiff(prevSHA, second)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(inc, "base-only.txt") {
		t.Errorf("incremental diff carries the base's own change:\n%s", inc)
	}
}

// A same-size edit made in the same second as the last index write must be
// in the snapshot, even when the snapshot is taken a second later. Git
// compares timestamps by the second and re-checks by content only the entries
// that are as new as the index file, so the copied index keeps the original's
// timestamp: stamped "now", it would make git trust the stale entry.
func TestWorkingTreeSnapshotSeesSameSecondSameSizeEdit(t *testing.T) {
	r := localRepo(t)
	// The racy state needs three timestamps in one second: the entry git
	// records for a.txt (the first write), the index file, and the edit.
	stat := func(parts ...string) int64 {
		info, err := os.Stat(filepath.Join(append([]string{r.dir}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime().Unix()
	}
	for attempt := 0; ; attempt++ {
		r.write("a.txt", "one\nold\nthree\n")
		recorded := stat("a.txt")
		r.git("add", "a.txt")
		r.write("a.txt", "one\nnew\nthree\n")
		if recorded == stat(".git", "index") && recorded == stat("a.txt") {
			break
		}
		if attempt == 5 {
			t.Skip("could not write the file, the index and the edit in the same second")
		}
	}
	time.Sleep(1100 * time.Millisecond)

	tree, err := WorkingTreeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(r.git("show", tree+":a.txt")); got != "one\nnew\nthree" {
		t.Fatalf("snapshot holds %q, want the edited file", got)
	}
}
