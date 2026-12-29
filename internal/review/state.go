package review

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LocalState holds the persisted state from a previous local review.
type LocalState struct {
	SHA        string    `json:"sha"`
	Tree       string    `json:"tree,omitempty"`       // working-tree snapshot reviewed; absent in older state files
	MergeBase  string    `json:"merge_base,omitempty"` // commit that snapshot was diffed against
	Branch     string    `json:"branch"`
	Findings   []Finding `json:"findings"`
	ReviewedAt string    `json:"reviewed_at"`
	// Unread lists the changed files this review left partial (reasons
	// other than binary/ignored). The next round reviews the files whose
	// pass failed or whose diff was trimmed again in full; a file stays here
	// until a round reads it whole. Absent in older state files.
	Unread []UnreadFile `json:"unread,omitempty"`
	// LastRef is the highest fix_ref number handed out on this branch, so a
	// new finding never reuses the fix_ref of one still open.
	LastRef int `json:"last_ref,omitempty"`
	// Refusals holds, by fix_ref, the refusal of each open finding the
	// author refused (codecanary refuse): pending until a review judges it,
	// then held. Absent in older state files.
	Refusals map[string]Refusal `json:"refusals,omitempty"`
	// Waived lists the findings closed because a review accepted their
	// refusal, kept as the record of what was waived.
	Waived []Waiver `json:"waived,omitempty"`
}

// StateDirEnvVar names the environment variable that overrides where the
// local review state lives. The --state-dir flag wins over it.
const StateDirEnvVar = "CODECANARY_STATE_DIR"

// StateStore is the single source of truth for where the local review state
// for a branch lives. The zero value is the default layout under
// ~/.codecanary; NewStateStore builds one that honours --state-dir and
// CODECANARY_STATE_DIR.
type StateStore struct {
	override string // absolute directory chosen by the caller; empty = default layout
}

// NewStateStore resolves the state location once: flag, then
// CODECANARY_STATE_DIR, then the default layout. A relative path resolves
// against the current working directory and is stored absolute.
func NewStateStore(flag string) (StateStore, error) {
	dir := flag
	if dir == "" {
		dir = os.Getenv(StateDirEnvVar)
	}
	if dir == "" {
		return StateStore{}, nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return StateStore{}, fmt.Errorf("resolving state dir %q: %w", dir, err)
	}
	return StateStore{override: abs}, nil
}

// overridden reports whether the caller chose the state directory.
func (s StateStore) overridden() bool { return s.override != "" }

// Dir returns the directory that holds the <branch>.json state files. With
// the default layout this is the repo-scoped directory (or the legacy one
// when the repo slug cannot be derived).
func (s StateStore) Dir() string {
	preferred, _ := s.filePaths("")
	return filepath.Dir(preferred)
}

// Load reads the state file for the given branch.
// Returns nil, nil if no state file exists.
//
// With the default layout, if the preferred (repo-scoped) file is missing but
// a legacy (branch-only) file exists, the legacy file is read — the next Save
// migrates it to the preferred location. With an overridden directory there is
// no legacy fallback.
func (s StateStore) Load(branch string) (*LocalState, error) {
	preferred, legacy := s.filePaths(branch)

	data, err := os.ReadFile(preferred)
	if err != nil && os.IsNotExist(err) && preferred != legacy {
		data, err = os.ReadFile(legacy)
	}
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading local state: %w", err)
	}

	var state LocalState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parsing local state: %w", err)
	}
	return &state, nil
}

// Save writes the state file for the given branch. With the default layout it
// goes to the repo-scoped path and any legacy (branch-only) file is removed
// afterwards. With an overridden directory the legacy file is left alone: the
// caller owns that directory.
func (s StateStore) Save(branch string, state *LocalState) error {
	state.ReviewedAt = time.Now().UTC().Format(time.RFC3339)
	return s.put(branch, state)
}

// put writes state as it is (Save stamps the review time first): the
// preferred file, then the legacy one is removed (see Save).
func (s StateStore) put(branch string, state *LocalState) error {
	preferred, legacy := s.filePaths(branch)

	dirMode := os.FileMode(0o755)
	if s.overridden() {
		dirMode = 0o700
	}
	if err := os.MkdirAll(filepath.Dir(preferred), dirMode); err != nil {
		return fmt.Errorf("creating state directory: %w", err)
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling local state: %w", err)
	}
	data = append(data, '\n')

	if err := os.WriteFile(preferred, data, 0o600); err != nil {
		return fmt.Errorf("writing local state: %w", err)
	}
	if preferred != legacy {
		// Clean up any legacy file left over from before repo-scoped state
		// landed. Best-effort: ignore errors (e.g., permissions, gone already).
		_ = os.Remove(legacy)
	}
	return nil
}

// filePaths returns the preferred and legacy state file paths for the branch.
//
//	override:  <dir>/<branch>.json            (legacy == preferred)
//	preferred: ~/.codecanary/repos/<owner>/<repo>/state/<branch>.json
//	legacy:    ~/.codecanary/state/<branch>.json
//
// With the default layout, if the repo slug cannot be derived (no git
// remote), both paths collapse to the legacy path — we keep working rather
// than erroring. Branch-name slashes are replaced with dashes for filesystem
// safety.
func (s StateStore) filePaths(branch string) (preferred, legacy string) {
	safe := strings.ReplaceAll(branch, "/", "-") + ".json"
	if s.overridden() {
		p := filepath.Join(s.override, safe)
		return p, p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	legacy = filepath.Join(home, ".codecanary", "state", safe)

	slug, err := RepoSlug()
	if err != nil {
		return legacy, legacy
	}
	preferred = filepath.Join(home, ".codecanary", "repos", slug, "state", safe)
	return preferred, legacy
}

// mergeFindings appends new findings to existing ones, deduplicating by
// finding ID and file:line to prevent state file bloat across repeated runs.
func mergeFindings(existing, new []Finding) []Finding {
	seen := make(map[string]bool, len(existing))
	for _, f := range existing {
		key := f.ID + "\x00" + f.File + "\x00" + fmt.Sprintf("%d", f.Line)
		seen[key] = true
	}
	merged := make([]Finding, len(existing))
	copy(merged, existing)
	for _, f := range new {
		key := f.ID + "\x00" + f.File + "\x00" + fmt.Sprintf("%d", f.Line)
		if !seen[key] {
			merged = append(merged, f)
			seen[key] = true
		}
	}
	return merged
}

// findingsToKnownIssues converts saved findings to the ReviewThread shape
// expected by BuildIncrementalPrompt's knownIssues parameter.
func findingsToKnownIssues(findings []Finding) []ReviewThread {
	var threads []ReviewThread
	for _, f := range findings {
		threads = append(threads, ReviewThread{
			Path: f.File,
			Line: f.Line,
			Body: fmt.Sprintf("**%s** (%s): %s", f.Title, f.Severity, f.Description),
		})
	}
	return threads
}
