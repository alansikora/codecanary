package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A local review that read the whole change, left no blocking finding open
// and saw the working tree hold still while it ran records an approval of
// the git tree it reviewed: a file under the state directory, keyed by the
// tree hash. `codecanary approved` reads it back, offline, so a pre-push gate
// can ask "did a review kept on this machine approve this tree?".
//
// The record is a file on this machine. It shows that a review ran here
// against that tree, to anyone who trusts this machine's user account; it is
// not a signature.

// ApprovalRecord is what an approval file holds.
type ApprovalRecord struct {
	Tree        string `json:"tree"`
	MergeBase   string `json:"merge_base"`
	BaseBranch  string `json:"base_branch"`
	HeadBranch  string `json:"head_branch"`
	Head        string `json:"head"` // HEAD commit when the review started
	ReviewedAt  string `json:"reviewed_at"`
	Version     string `json:"version"`
	Tier        string `json:"tier,omitempty"`
	ReviewModel string `json:"review_model"`
	// IntentHash is PRIntent.Hash of the intent the review was given; ""
	// when it had none.
	IntentHash string `json:"intent_hash,omitempty"`
	// RefusalsAccepted lists the findings on the branch a review waived
	// because it accepted the author's refusal: what the approval waives.
	RefusalsAccepted []WaivedFinding `json:"refusals_accepted,omitempty"`
}

// WaivedFinding is a waived finding as an approval record lists it.
type WaivedFinding struct {
	FixRef    string `json:"fix_ref"`
	ID        string `json:"id"`
	File      string `json:"file"`
	Line      int    `json:"line"`
	Title     string `json:"title"`
	Reason    string `json:"reason"`    // the author's refusal
	Rationale string `json:"rationale"` // the reviewer's reason for accepting it
}

// approvalsDir is the directory under the state directory that holds the
// approval records.
const approvalsDir = "approvals"

// approvalPath returns the record file of tree. tree must be a full object
// id, so it cannot name a path outside the directory.
func (s StateStore) approvalPath(tree string) (string, error) {
	if !validSHA.MatchString(tree) {
		return "", fmt.Errorf("invalid tree id %q", tree)
	}
	return filepath.Join(s.Dir(), approvalsDir, tree+".json"), nil
}

// SaveApproval writes rec as the approval of rec.Tree (file 0600, directory
// 0700), replacing any earlier one.
func (s StateStore) SaveApproval(rec *ApprovalRecord) error {
	path, err := s.approvalPath(rec.Tree)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating approvals directory: %w", err)
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling approval: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".approval-*")
	if err != nil {
		return fmt.Errorf("writing approval: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing approval: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing approval: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("writing approval: %w", err)
	}
	return nil
}

// RemoveApproval deletes the approval of tree, if there is one.
func (s StateStore) RemoveApproval(tree string) error {
	path, err := s.approvalPath(tree)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing approval: %w", err)
	}
	return nil
}

// LoadApproval reads the approval of tree. It returns nil, nil when there is
// none.
func (s StateStore) LoadApproval(tree string) (*ApprovalRecord, error) {
	path, err := s.approvalPath(tree)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading approval: %w", err)
	}
	var rec ApprovalRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("parsing approval %s: %w", path, err)
	}
	if rec.Tree != tree {
		return nil, fmt.Errorf("approval %s is for tree %q", path, rec.Tree)
	}
	return &rec, nil
}

// ErrNotApproved is returned by CheckApproval when no review kept here
// approved the tree (or not against the required merge-base).
var ErrNotApproved = errors.New("not approved")

// CheckApproval answers whether a review recorded in store approved the tree
// of rev (a commit, a branch or a tree id). With mergeBase set, the record's
// merge-base must also be the commit mergeBase names. It runs git only.
//
// It returns the record when approved; an error wrapping ErrNotApproved when
// not; any other error when it could not tell.
func CheckApproval(store StateStore, rev, mergeBase string) (*ApprovalRecord, error) {
	tree, err := resolveObject(rev, "tree")
	if err != nil {
		return nil, err
	}
	rec, err := store.LoadApproval(tree)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, fmt.Errorf("%w: no review kept in %s approved tree %s", ErrNotApproved, store.Dir(), tree)
	}
	if mergeBase != "" {
		want, err := resolveObject(mergeBase, "commit")
		if err != nil {
			return nil, err
		}
		if rec.MergeBase != want {
			return nil, fmt.Errorf("%w: tree %s was approved against merge-base %s, not %s (%s)", ErrNotApproved, tree, rec.MergeBase, want, mergeBase)
		}
	}
	return rec, nil
}

// resolveObject returns the full id of the object of the given type that rev
// peels to (git rev-parse <rev>^{<kind>}).
func resolveObject(rev, kind string) (string, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("invalid revision %q", rev)
	}
	out, err := gitOutput("rev-parse", "--verify", "--quiet", rev+"^{"+kind+"}")
	if err != nil {
		return "", fmt.Errorf("resolving %s to a %s: %w", rev, kind, err)
	}
	return strings.TrimSpace(out), nil
}

// newApprovalRecord builds the record of an approving review of pr.
func newApprovalRecord(result *ReviewResult, pr *PRData, intent *PRIntent, version string, waived []Waiver) *ApprovalRecord {
	rec := &ApprovalRecord{
		Tree:       pr.TreeSHA,
		MergeBase:  pr.MergeBaseSHA,
		BaseBranch: pr.BaseBranch,
		HeadBranch: pr.HeadBranch,
		Head:       result.SHA,
		ReviewedAt: time.Now().UTC().Format(time.RFC3339),
		Version:    version,
		IntentHash: intent.Hash(),
	}
	if result.Cost != nil {
		rec.Tier, rec.ReviewModel = result.Cost.Tier, result.Cost.ReviewModel
	}
	for _, w := range waived {
		f := w.Finding
		rec.RefusalsAccepted = append(rec.RefusalsAccepted, WaivedFinding{
			FixRef: f.FixRef, ID: f.ID, File: f.File, Line: f.Line, Title: f.Title,
			Reason: w.Refusal.Reason, Rationale: w.Refusal.Rationale,
		})
	}
	return rec
}

// TreeMovedError is returned by a local review whose working tree changed
// while it ran: the findings are about the snapshot it took, which is no
// longer what is checked out, so it approves nothing and exits non-zero.
type TreeMovedError struct {
	Reviewed string // the tree the review read
	Now      string // the tree at the end; "" when it could not be taken
	Err      error  // why it could not be taken
}

func (e *TreeMovedError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("could not re-check the working tree after the review (%v): tree %s not approved", e.Err, e.Reviewed)
	}
	return fmt.Sprintf("the working tree changed while the review ran (reviewed tree %s, now %s): not approved — review again", e.Reviewed, e.Now)
}
