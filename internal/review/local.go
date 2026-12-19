package review

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// FetchLocalDiff computes a diff of the current branch against the given base
// branch and returns a PRData suitable for review without a GitHub PR. If
// baseBranch is empty, it auto-detects main or master.
func FetchLocalDiff(baseBranch string) (*PRData, error) {
	base := baseBranch
	if base == "" {
		base = detectDefaultBranch()
		if base == "" {
			return nil, fmt.Errorf("could not detect default branch (tried main, master); use --base to specify one")
		}
	}

	head, err := CurrentBranch()
	if err != nil {
		return nil, fmt.Errorf("detecting current branch: %w", err)
	}
	if head == base {
		return nil, fmt.Errorf("current branch is %s — nothing to review (check out a feature branch)", base)
	}

	// Find the merge-base to get only branch-specific changes.
	mergeBaseOut, err := exec.Command("git", "merge-base", "HEAD", base).Output()
	if err != nil {
		return nil, fmt.Errorf("computing merge-base against %s: %w", base, err)
	}
	mergeBase := strings.TrimSpace(string(mergeBaseOut))

	// Snapshot the working tree (committed + staged + unstaged + untracked,
	// minus ignored) and diff the merge-base against it, so the first review
	// covers everything `git add -A && git commit` would record.
	tree, err := WorkingTreeSnapshot()
	if err != nil {
		return nil, err
	}
	diff, err := gitOutput("diff", mergeBase, tree)
	if err != nil {
		return nil, fmt.Errorf("computing diff against %s: %w", base, err)
	}
	if diff == "" {
		return nil, fmt.Errorf("no changes found between %s and the working tree", base)
	}

	files := FilesFromDiff(diff)

	// Get git user for author context.
	authorOut, _ := exec.Command("git", "config", "user.name").Output()
	author := strings.TrimSpace(string(authorOut))
	if author == "" {
		author = "local"
	}

	return &PRData{
		Number:     0,
		Title:      fmt.Sprintf("Changes on %s", head),
		Author:     author,
		BaseBranch: base,
		HeadBranch: head,
		Diff:       diff,
		Files:      files,

		TreeSHA:      tree,
		MergeBaseSHA: mergeBase,
	}, nil
}

// WorkingTreeSnapshot returns the id of a git tree object holding the working
// tree as `git add -A && git commit` would record it: tracked changes, staged
// changes, deletions and untracked files that are not ignored. It builds the
// tree in a temporary index file, so the user's index and working tree are
// never touched. A clean working tree yields HEAD^{tree}.
func WorkingTreeSnapshot() (string, error) {
	dir, err := os.MkdirTemp("", "codecanary-index-")
	if err != nil {
		return "", fmt.Errorf("snapshotting working tree: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	env := append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
	run := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Env = env
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("snapshotting working tree: git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return strings.TrimSpace(string(out)), nil
	}
	// Start from a copy of the user's index when there is one: it carries
	// the stat cache, so `git add -A` re-hashes only what changed instead of
	// every file. The resulting tree is the same either way, since `add -A`
	// makes the temporary index match the working tree. If that fails for
	// any reason, build the index from HEAD.
	seeded := copyUserIndex(filepath.Join(dir, "index"))
	if seeded {
		if _, err := run("add", "-A"); err != nil {
			seeded = false
		}
	}
	if !seeded {
		if _, err := run("read-tree", "HEAD"); err != nil {
			return "", err
		}
		if _, err := run("add", "-A"); err != nil {
			return "", err
		}
	}
	return run("write-tree")
}

// copyUserIndex copies the repository's index file to dst and reports
// whether it did. The user's index is only read.
func copyUserIndex(dst string) bool {
	path, err := gitOutput("rev-parse", "--git-path", "index")
	if err != nil {
		return false
	}
	src := strings.TrimSpace(path)
	info, err := os.Stat(src)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return false
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return false
	}
	// Keep the index's own timestamp. Git trusts a cached stat entry only
	// when the file is older than the index; a copy stamped "now" would make
	// it trust entries written in the same second as the last index update,
	// and miss a same-size edit made in that second.
	return os.Chtimes(dst, info.ModTime(), info.ModTime()) == nil
}

// treeExists reports whether sha names a tree object in the local object store.
func treeExists(sha string) bool {
	return validSHA.MatchString(sha) && exec.Command("git", "cat-file", "-e", sha+"^{tree}").Run() == nil
}

// RequireCleanWorkingTree returns an error listing every uncommitted or
// untracked (non-ignored) path, in `git status --porcelain` form, when the
// working tree is not clean.
func RequireCleanWorkingTree() error {
	out, err := exec.Command("git", "status", "--porcelain").Output()
	if err != nil {
		return fmt.Errorf("git status failed: %w", err)
	}
	status := strings.TrimRight(string(out), "\n")
	if status == "" {
		return nil
	}
	return fmt.Errorf("--require-clean: the working tree has uncommitted or untracked changes (commit, stash or remove them):\n%s", status)
}

// workingTreeDiff returns uncommitted changes (staged + unstaged) for the
// given set of files. Returns empty string if there are no dirty changes.
func workingTreeDiff(files []string) (string, error) {
	if len(files) == 0 {
		return "", nil
	}
	args := append([]string{"diff", "HEAD", "--"}, files...)
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return "", fmt.Errorf("git diff HEAD: %w", err)
	}
	return string(out), nil
}

// appendWorkingTreeDiff appends uncommitted changes (scoped to prFiles) to
// diff, returning the combined result. Used by both platform implementations.
func appendWorkingTreeDiff(diff string, prFiles []string) (string, error) {
	wtDiff, err := workingTreeDiff(prFiles)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not compute working-tree diff: %v\n", err)
		return diff, nil
	}
	if wtDiff == "" {
		return diff, nil
	}
	if diff == "" {
		return wtDiff, nil
	}
	return diff + "\n" + wtDiff, nil
}

// detectDefaultBranch returns "main" or "master" based on what exists locally.
// Returns empty string if neither exists.
func detectDefaultBranch() string {
	if err := exec.Command("git", "rev-parse", "--verify", "main").Run(); err == nil {
		return "main"
	}
	if err := exec.Command("git", "rev-parse", "--verify", "master").Run(); err == nil {
		return "master"
	}
	return ""
}

// CurrentBranch returns the name of the current git branch.
func CurrentBranch() (string, error) {
	out, err := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return "", err
	}
	branch := strings.TrimSpace(string(out))
	if branch == "HEAD" {
		return "", fmt.Errorf("detached HEAD state — check out a branch to review")
	}
	return branch, nil
}

// HeadSHA returns the full 40-character SHA of the current HEAD commit.
func HeadSHA() (string, error) {
	out, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD failed: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// WorkingTreeDirty reports whether the working tree has uncommitted
// changes (staged, unstaged, or untracked).
func WorkingTreeDirty() (bool, error) {
	out, err := exec.Command("git", "status", "--porcelain").Output()
	if err != nil {
		return false, fmt.Errorf("git status failed: %w", err)
	}
	return len(strings.TrimSpace(string(out))) > 0, nil
}
