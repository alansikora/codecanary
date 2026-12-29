package review

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// reviewWorkspace is a throwaway clone of the tree under review, for a
// reviewer that runs commands: they run there, never in the user's checkout.
// Everything lives under Dir, which Remove deletes.
type reviewWorkspace struct {
	Dir   string // scratch root (symlinks resolved)
	Clone string // the clone's work tree, checked out at the reviewed tree
	Tmp   string // a scratch TMPDIR for the commands
}

// newReviewWorkspace clones the repository at repoRoot into a new scratch
// directory and checks out tree there: the exact tree under review, which
// for a local review holds uncommitted and untracked files too.
//
// A tree is not a commit, and a clone copies objects, not a working tree, so
// the tree is wrapped in a commit (git commit-tree) in the source repository
// first. That writes one unreferenced commit object there, next to the tree
// and blob objects the working-tree snapshot already wrote, and no ref: git
// gc collects it like any other unreachable object. A local clone copies the
// object directory, so the commit normally arrives with it; when it does not
// (an alternates setup, say), it is fetched by id.
//
// The clone gets its own .git directory (--no-hardlinks: no object file is
// shared with the source), loses its origin remote, and runs no hook. Every
// git command runs without the caller's GIT_* variables, which could point
// it at another repository or index.
func newReviewWorkspace(repoRoot, tree string) (ws *reviewWorkspace, err error) {
	if repoRoot == "" {
		return nil, errors.New("not inside a git repository")
	}
	if !validSHA.MatchString(tree) {
		return nil, fmt.Errorf("the tree under review is unknown (%q)", tree)
	}
	dir, err := os.MkdirTemp("", "codecanary-exec-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = removeAllForce(dir)
		}
	}()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	ws = &reviewWorkspace{Dir: real, Clone: filepath.Join(real, "tree"), Tmp: filepath.Join(real, "tmp")}
	if err := os.Mkdir(ws.Tmp, 0o700); err != nil {
		return nil, err
	}

	commitArgs := []string{"commit-tree", tree, "-m", "codecanary: the tree under review"}
	if _, err := workspaceGit(repoRoot, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		commitArgs = append(commitArgs, "-p", "HEAD")
	}
	commit, err := workspaceGit(repoRoot, commitArgs...)
	if err != nil {
		return nil, err
	}
	if _, err := workspaceGit("", "clone", "--quiet", "--no-hardlinks", "--no-checkout", "--", repoRoot, ws.Clone); err != nil {
		return nil, err
	}
	if _, err := workspaceGit(ws.Clone, "cat-file", "-e", commit+"^{commit}"); err != nil {
		// Not copied with the objects: ask the source for it by id. Its
		// upload-pack must be told to serve an object no ref points to.
		if _, err := workspaceGit(ws.Clone, "fetch", "--quiet", "--no-tags",
			"--upload-pack=git -c uploadpack.allowAnySHA1InWant=true upload-pack", repoRoot, commit); err != nil {
			return nil, err
		}
	}
	if _, err := workspaceGit(ws.Clone, "checkout", "--quiet", "--detach", commit); err != nil {
		return nil, err
	}
	if _, err := workspaceGit(ws.Clone, "remote", "remove", "origin"); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(filepath.Join(ws.Clone, ".git")); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("the clone's .git is not a directory of its own")
	}
	return ws, nil
}

// Remove deletes the workspace, clone and scratch TMPDIR included.
func (ws *reviewWorkspace) Remove() error {
	return removeAllForce(ws.Dir)
}

// removeAllForce is os.RemoveAll that first makes every directory under dir
// writable: tools such as the Go module cache leave read-only directories,
// which RemoveAll can't empty.
func removeAllForce(dir string) error {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// workspaceGit runs git in dir ("" for the current directory) for
// newReviewWorkspace and returns its trimmed output. Hooks are off, and so
// are the caller's GIT_* variables; the commit-tree identity is fixed.
func workspaceGit(dir string, args ...string) (string, error) {
	full := append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "advice.detachedHead=false"}, args...)
	if dir != "" {
		full = append([]string{"-C", dir}, full...)
	}
	cmd := exec.Command("git", full...)
	env := make([]string, 0, len(os.Environ())+5)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=codecanary", "GIT_AUTHOR_EMAIL=codecanary@localhost",
		"GIT_COMMITTER_NAME=codecanary", "GIT_COMMITTER_EMAIL=codecanary@localhost",
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("preparing the throwaway clone: git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
