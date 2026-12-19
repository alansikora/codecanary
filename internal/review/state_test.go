package review

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLocalPlatformIncrementalHandoff locks in the two-run parity contract:
// a LocalPlatform.SaveState followed by a fresh LocalPlatform.LoadPreviousFindings
// on the same branch must return a non-empty previousSHA.
//
// This is the exact gate runner.go uses to decide isIncremental (see
// runner.go:372 — `isIncremental := previousSHA != ""`). If this breaks,
// two consecutive local `codecanary review` runs stop surfacing
// "Re-evaluating N unresolved thread(s)..." and "N finding(s) resolved by
// code changes" — the regression from #166/earlier that prompted this test.
//
// The GithubPlatform-with-Post=false hybrid used to fail this invariant by
// writing local state it never read back. Keep this test even if the
// adapter layout changes.
func TestLocalPlatformIncrementalHandoff(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	branch := "test-incremental-handoff"

	writer := &LocalPlatform{Branch: branch}
	result := &ReviewResult{SHA: "deadbeef", Findings: []Finding{
		{ID: "x", File: "a.go", Line: 1, Severity: "warning", Title: "t", Description: "d"},
	}}
	if err := writer.SaveState(result, nil, false); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	reader := &LocalPlatform{Branch: branch}
	threads, previousSHA, startIndex := reader.LoadPreviousFindings()

	if previousSHA == "" {
		t.Fatal("previousSHA is empty — second run would not enter the incremental path")
	}
	if previousSHA != "deadbeef" {
		t.Errorf("previousSHA = %q, want %q", previousSHA, "deadbeef")
	}
	if len(threads) != 1 {
		t.Errorf("len(threads) = %d, want 1", len(threads))
	}
	if startIndex != 1 {
		t.Errorf("startIndex = %d, want 1", startIndex)
	}
}

func TestFindingFromThreadLosesLocalStateFields(t *testing.T) {
	// This test documents the known limitation: FindingFromThread cannot
	// reconstruct findings from the plain-text body that findingsToKnownIssues
	// produces. This is why LocalPlatform.SavedFinding exists — it
	// bypasses FindingFromThread entirely for local mode.
	//
	// In GitHub mode, FindingFromThread works correctly because PR comments
	// contain embedded JSON markers (<!-- codecanary:finding {...} -->).

	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	branch := "test-branch-lossy"
	original := []Finding{
		{
			ID:          "missing-validation",
			File:        "api/handler.go",
			Line:        42,
			Severity:    "warning",
			Title:       "Missing input validation",
			Description: "The handler does not validate the request body before processing.",
			Suggestion:  "Add validation before the DB call.",
			FixRef:      "local-1",
		},
	}

	err := (StateStore{}).Save(branch, &LocalState{
		SHA:      "abc123",
		Branch:   branch,
		Findings: original,
	})
	if err != nil {
		t.Fatalf("SaveLocalState: %v", err)
	}

	lp := &LocalPlatform{Branch: branch}
	threads, _, _ := lp.LoadPreviousFindings()

	// FindingFromThread is lossy for local state bodies — fields are empty.
	reconstructed := FindingFromThread(threads[0])
	if reconstructed.ID != "" {
		t.Errorf("expected empty ID from lossy reconstruction, got %q", reconstructed.ID)
	}
	if reconstructed.Title == original[0].Title {
		t.Error("expected lossy reconstruction to NOT preserve title")
	}
}

func TestLocalStillOpenFindingsPreserved(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	branch := "test-stillopen"
	original := []Finding{
		{
			ID:          "missing-check",
			File:        "handler.go",
			Line:        25,
			Severity:    "warning",
			Title:       "Missing nil check",
			Description: "The pointer is dereferenced without a nil check.",
			Suggestion:  "Add a nil guard before the dereference.",
			FixRef:      "local-1",
		},
		{
			ID:          "error-ignored",
			File:        "db.go",
			Line:        50,
			Severity:    "bug",
			Title:       "Error return ignored",
			Description: "The error from Close() is silently discarded.",
			FixRef:      "local-2",
		},
	}

	err := (StateStore{}).Save(branch, &LocalState{
		SHA:      "aaa111",
		Branch:   branch,
		Findings: original,
	})
	if err != nil {
		t.Fatalf("SaveLocalState: %v", err)
	}

	// Load findings through the platform.
	lp := &LocalPlatform{Branch: branch}
	threads, _, _ := lp.LoadPreviousFindings()

	// Simulate runTriage's stillOpenFindings loop with the fix:
	// use SavedFinding for LocalPlatform, fall back to FindingFromThread.
	var stillOpen []Finding
	fixedSet := map[int]bool{} // nothing fixed
	for i, th := range threads {
		if fixedSet[i] {
			continue
		}
		if f, ok := lp.SavedFinding(i); ok {
			f.Status = "still open"
			stillOpen = append(stillOpen, f)
		} else {
			stillOpen = append(stillOpen, FindingFromThread(th))
		}
	}

	if len(stillOpen) != 2 {
		t.Fatalf("expected 2 still-open findings, got %d", len(stillOpen))
	}

	for i, f := range stillOpen {
		orig := original[i]
		if f.ID != orig.ID {
			t.Errorf("finding %d: ID = %q, want %q", i, f.ID, orig.ID)
		}
		if f.Title != orig.Title {
			t.Errorf("finding %d: Title = %q, want %q", i, f.Title, orig.Title)
		}
		if f.Description != orig.Description {
			t.Errorf("finding %d: Description = %q, want %q", i, f.Description, orig.Description)
		}
		if f.Suggestion != orig.Suggestion {
			t.Errorf("finding %d: Suggestion = %q, want %q", i, f.Suggestion, orig.Suggestion)
		}
		if f.Status != "still open" {
			t.Errorf("finding %d: Status = %q, want %q", i, f.Status, "still open")
		}
	}

	// Verify that saving these back preserves all fields.
	err = (StateStore{}).Save(branch, &LocalState{
		SHA:      "bbb222",
		Branch:   branch,
		Findings: combineFindings(stillOpen, nil),
	})
	if err != nil {
		t.Fatalf("SaveLocalState (round 2): %v", err)
	}

	reloaded, err := (StateStore{}).Load(branch)
	if err != nil {
		t.Fatalf("LoadLocalState: %v", err)
	}
	if len(reloaded.Findings) != 2 {
		t.Fatalf("expected 2 reloaded findings, got %d", len(reloaded.Findings))
	}
	for i, f := range reloaded.Findings {
		orig := original[i]
		if f.ID != orig.ID {
			t.Errorf("reloaded %d: ID = %q, want %q", i, f.ID, orig.ID)
		}
		if f.Title != orig.Title {
			t.Errorf("reloaded %d: Title = %q, want %q", i, f.Title, orig.Title)
		}
		if f.Description != orig.Description {
			t.Errorf("reloaded %d: Description = %q, want %q", i, f.Description, orig.Description)
		}
	}

	// SavedFinding bounds checks.
	if _, ok := lp.SavedFinding(-1); ok {
		t.Error("SavedFinding(-1) should return false")
	}
	if _, ok := lp.SavedFinding(999); ok {
		t.Error("SavedFinding(999) should return false")
	}
}

// TestStateFileRepoScoped verifies that state files land under
// ~/.codecanary/repos/<owner>/<repo>/state/ when a git remote is
// available — the fix for branch-name collisions across repos.
func TestStateFileRepoScoped(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// Tests run inside the codecanary repo so RepoSlug() resolves; skip
	// gracefully on CI runners that check out without a configured
	// origin remote (shallow clones, detached HEAD) instead of failing.
	slug, err := RepoSlug()
	if err != nil {
		t.Skipf("RepoSlug() unavailable (%v); skipping repo-scoped state test", err)
	}

	branch := "test-repo-scoped"
	if err := (StateStore{}).Save(branch, &LocalState{SHA: "abc", Branch: branch}); err != nil {
		t.Fatalf("SaveLocalState: %v", err)
	}

	want := filepath.Join(tmpHome, ".codecanary", "repos", slug, "state", branch+".json")
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("expected state file at %s: %v", want, err)
	}

	legacy := filepath.Join(tmpHome, ".codecanary", "state", branch+".json")
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("legacy path %s should not exist on a fresh save (err=%v)", legacy, err)
	}

	got, err := (StateStore{}).Load(branch)
	if err != nil || got == nil || got.SHA != "abc" {
		t.Fatalf("LoadLocalState roundtrip failed: got=%+v err=%v", got, err)
	}
}

// TestStateFileFallback verifies that state falls back to the legacy
// ~/.codecanary/state/ path when RepoSlug() fails (e.g., no git remote).
func TestStateFileFallback(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// Chdir into a non-git directory so RepoSlug() errors out.
	nonGit := t.TempDir()
	t.Chdir(nonGit)

	branch := "test-fallback"
	if err := (StateStore{}).Save(branch, &LocalState{SHA: "xyz", Branch: branch}); err != nil {
		t.Fatalf("SaveLocalState: %v", err)
	}

	want := filepath.Join(tmpHome, ".codecanary", "state", branch+".json")
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("expected fallback state file at %s: %v", want, err)
	}

	got, err := (StateStore{}).Load(branch)
	if err != nil || got == nil || got.SHA != "xyz" {
		t.Fatalf("LoadLocalState roundtrip failed: got=%+v err=%v", got, err)
	}
}

// TestStateFileMigration verifies that a legacy state file is read on
// load and removed after the next save writes to the repo-scoped path.
func TestStateFileMigration(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	slug, err := RepoSlug()
	if err != nil {
		t.Skipf("RepoSlug() unavailable (%v); skipping migration test", err)
	}

	branch := "test-migration"
	legacy := filepath.Join(tmpHome, ".codecanary", "state", branch+".json")
	preferred := filepath.Join(tmpHome, ".codecanary", "repos", slug, "state", branch+".json")

	// Pre-populate the legacy path directly.
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatalf("mkdir legacy: %v", err)
	}
	if err := os.WriteFile(legacy, []byte(`{"sha":"legacy-sha","branch":"test-migration","findings":[],"reviewed_at":"2026-01-01T00:00:00Z"}`), 0o644); err != nil {
		t.Fatalf("write legacy: %v", err)
	}

	// Load should find the legacy file since the preferred path doesn't exist yet.
	got, err := (StateStore{}).Load(branch)
	if err != nil || got == nil || got.SHA != "legacy-sha" {
		t.Fatalf("LoadLocalState did not read legacy: got=%+v err=%v", got, err)
	}

	// Save migrates: preferred gets written, legacy gets removed.
	if err := (StateStore{}).Save(branch, &LocalState{SHA: "new-sha", Branch: branch}); err != nil {
		t.Fatalf("SaveLocalState: %v", err)
	}
	if _, err := os.Stat(preferred); err != nil {
		t.Fatalf("preferred path not written: %v", err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("legacy path should be removed after migration (err=%v)", err)
	}

	// Next load picks up the new file.
	got, err = (StateStore{}).Load(branch)
	if err != nil || got == nil || got.SHA != "new-sha" {
		t.Fatalf("LoadLocalState after migration: got=%+v err=%v", got, err)
	}
}

func TestNewStateStorePrecedence(t *testing.T) {
	envDir := t.TempDir()
	flagDir := t.TempDir()

	t.Setenv(StateDirEnvVar, "")
	s, err := NewStateStore("")
	if err != nil || s.overridden() {
		t.Fatalf("no flag, no env: overridden=%v err=%v, want default layout", s.overridden(), err)
	}

	t.Setenv(StateDirEnvVar, envDir)
	s, _ = NewStateStore("")
	if got, _ := s.filePaths("b"); got != filepath.Join(envDir, "b.json") {
		t.Errorf("env only: state file = %q, want it under %q", got, envDir)
	}
	s, _ = NewStateStore(flagDir)
	if got, _ := s.filePaths("b"); got != filepath.Join(flagDir, "b.json") {
		t.Errorf("flag and env: state file = %q, want it under the flag %q", got, flagDir)
	}
}

func TestNewStateStoreRelativePathResolvedAtCreation(t *testing.T) {
	t.Setenv(StateDirEnvVar, "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	s, err := NewStateStore("st")
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(cwd)
	want := filepath.Join(resolved, "st")
	file, _ := s.filePaths("b")
	dir := filepath.Dir(file)
	got, _ := filepath.EvalSymlinks(filepath.Dir(dir))
	if filepath.Join(got, "st") != want || !filepath.IsAbs(dir) {
		t.Errorf("state dir = %q, want absolute path ending in %q", dir, want)
	}
	// A later chdir must not move the state.
	t.Chdir(t.TempDir())
	if err := s.Save("b", &LocalState{SHA: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cwd, "st", "b.json")); err != nil {
		t.Errorf("state not written under the original cwd: %v", err)
	}
}

func TestStateStoreOverrideLayout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(t.TempDir(), "nested", "st")
	s, err := NewStateStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// A legacy file for the same branch must be neither read nor deleted.
	branch := "feature/x"
	legacy := filepath.Join(home, ".codecanary", "state", "feature-x.json")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte(`{"sha":"legacy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Load(branch); err != nil || got != nil {
		t.Fatalf("Load with override read something: got=%+v err=%v", got, err)
	}

	if err := s.Save(branch, &LocalState{SHA: "new", Branch: branch}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "feature-x.json")
	info, err := os.Stat(file)
	if err != nil {
		t.Fatalf("expected %s: %v", file, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("state file mode = %v, want 0600", info.Mode().Perm())
	}
	if dinfo, _ := os.Stat(dir); dinfo.Mode().Perm() != 0o700 {
		t.Errorf("state dir mode = %v, want 0700", dinfo.Mode().Perm())
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Errorf("legacy file was removed: %v", err)
	}
	if got, err := s.Load(branch); err != nil || got == nil || got.SHA != "new" {
		t.Errorf("roundtrip: got=%+v err=%v", got, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(home, ".codecanary")); len(entries) != 1 || entries[0].Name() != "state" {
		t.Errorf("override wrote under HOME/.codecanary: %v", entries)
	}
}

func TestLocalPlatformUsesStateStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s, _ := NewStateStore(t.TempDir())
	w := &LocalPlatform{Branch: "b", State: s}
	if err := w.SaveState(&ReviewResult{SHA: "abc"}, nil, false); err != nil {
		t.Fatal(err)
	}
	_, sha, _ := (&LocalPlatform{Branch: "b", State: s}).LoadPreviousFindings()
	if sha != "abc" {
		t.Errorf("previous SHA = %q, want abc", sha)
	}
}

func TestStateStoreDefaultDirHoldsBranchFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	s := StateStore{}
	if err := s.Save("b", &LocalState{SHA: "x"}); err != nil {
		t.Fatal(err)
	}
	preferred, _ := s.filePaths("b")
	if _, err := os.Stat(preferred); err != nil {
		t.Errorf("default layout did not write %s: %v", preferred, err)
	}
	if want := filepath.Join(home, ".codecanary"); !strings.HasPrefix(preferred, want) {
		t.Errorf("state file %q is not under %q", preferred, want)
	}
}
