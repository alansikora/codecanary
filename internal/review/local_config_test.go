package review

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// localRepo makes a git repo with the given origin URL (none when empty),
// moves the test into it, and gives it a temporary home.
func configRepo(t *testing.T, origin string) (dir, home string) {
	t.Helper()
	t.Setenv("GITHUB_ACTIONS", "")
	dir = t.TempDir()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	runGit(t, dir, "init", "-q", "-b", "main")
	if origin != "" {
		runGit(t, dir, "remote", "add", "origin", origin)
	}
	t.Chdir(dir)
	return dir, home
}

func writeFileAt(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("version: 1\nprovider: claude\nreview_model: sonnet\ntriage_model: haiku\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sameFile(t *testing.T, got, want string) {
	t.Helper()
	g, err1 := filepath.EvalSymlinks(got)
	w, err2 := filepath.EvalSymlinks(want)
	if err1 != nil || err2 != nil || g != w {
		t.Errorf("FindConfig() = %q, want %q", got, want)
	}
}

func TestFindConfig_PersonalPerRepoWins(t *testing.T) {
	dir, home := configRepo(t, "git@github.com:acme/widgets.git")
	personal := filepath.Join(home, ".codecanary", "repos", "acme", "widgets", "config.yml")
	writeFileAt(t, personal)
	writeFileAt(t, filepath.Join(dir, ".codecanary", "config.yml"))
	writeFileAt(t, filepath.Join(home, ".codecanary", "config.yml"))

	got, err := FindConfig()
	if err != nil {
		t.Fatal(err)
	}
	sameFile(t, got, personal)
}

func TestFindConfig_RepoConfigBeforeLegacyGlobal(t *testing.T) {
	dir, home := configRepo(t, "git@github.com:acme/widgets.git")
	repoCfg := filepath.Join(dir, ".codecanary", "config.yml")
	writeFileAt(t, repoCfg)
	writeFileAt(t, filepath.Join(home, ".codecanary", "config.yml"))

	got, err := FindConfig()
	if err != nil {
		t.Fatal(err)
	}
	sameFile(t, got, repoCfg)
}

func TestFindConfig_RepoConfigWithoutGitHubOrigin(t *testing.T) {
	for _, origin := range []string{"", "/srv/git/local.git"} {
		dir, _ := configRepo(t, origin)
		repoCfg := filepath.Join(dir, ".codecanary", "config.yml")
		writeFileAt(t, repoCfg)

		got, err := FindConfig()
		if err != nil {
			t.Fatalf("origin %q: %v", origin, err)
		}
		sameFile(t, got, repoCfg)
	}
}

func TestFindConfig_LegacyGlobalWhenNothingElse(t *testing.T) {
	_, home := configRepo(t, "git@github.com:acme/widgets.git")
	legacy := filepath.Join(home, ".codecanary", "config.yml")
	writeFileAt(t, legacy)

	got, err := FindConfig()
	if err != nil {
		t.Fatal(err)
	}
	sameFile(t, got, legacy)
}

func TestFindConfig_NoneFound(t *testing.T) {
	_, home := configRepo(t, "git@github.com:acme/widgets.git")
	_, err := FindConfig()
	want := "no local config found at " + filepath.Join(home, ".codecanary", "repos", "acme", "widgets", "config.yml") +
		" and no .codecanary/config.yml in the repository — run `codecanary setup local`"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestFindConfig_NoneFoundWithoutSlug(t *testing.T) {
	configRepo(t, "/srv/git/local.git")
	_, err := FindConfig()
	want := "no config found: add .codecanary/config.yml to the repository, or run `codecanary setup local` in a clone with a GitHub origin remote"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestFindConfig_GitHubActionsUnchanged(t *testing.T) {
	dir, home := configRepo(t, "git@github.com:acme/widgets.git")
	repoCfg := filepath.Join(dir, ".codecanary", "config.yml")
	writeFileAt(t, repoCfg)
	writeFileAt(t, filepath.Join(home, ".codecanary", "repos", "acme", "widgets", "config.yml"))
	t.Setenv("GITHUB_ACTIONS", "true")

	got, err := FindConfig()
	if err != nil {
		t.Fatal(err)
	}
	sameFile(t, got, repoCfg)
}

// A local review never executes gh: a fake gh on PATH records any call.
func TestLocalReviewNeverRunsGh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake gh is a shell script")
	}
	dir, _ := configRepo(t, "/srv/git/local.git")
	t.Setenv("CODECANARY_NO_TELEMETRY", "1")

	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "gh-calls")
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	writeFileAt(t, filepath.Join(dir, ".codecanary", "config.yml"))
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-q", "-m", "base")
	runGit(t, dir, "checkout", "-q", "-b", "feature")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "commit", "-q", "-am", "change")

	pr, err := FetchLocalDiff("")
	if err != nil {
		t.Fatal(err)
	}
	slug, _ := RepoSlug()
	err = Run(RunOptions{
		PR:       pr,
		Repo:     slug,
		DryRun:   true,
		Output:   "json",
		Platform: &LocalPlatform{Branch: pr.HeadBranch, OutputFormat: "json"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if b, err := os.ReadFile(calls); err == nil {
		t.Fatalf("gh was executed:\n%s", strings.TrimSpace(string(b)))
	}
}
