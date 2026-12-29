package review

import (
	"fmt"
	"strings"
	"time"
)

// A local finding has no review thread to answer, so the author refuses it
// with `codecanary refuse <finding> --reason <text>`: the reason is stored on
// the finding in the local state. The next local review presents it to triage
// as the author's reply on the finding's thread (LocalPlatform
// .LoadPreviousFindings), and the reply is judged exactly as on a pull
// request. A reason the reviewer accepts closes the finding as waived; one it
// rejects, or reads as a bare dismissal, is held, with the reviewer's reason,
// and the finding stays open.

// Refusal verdicts. A refusal no review has judged yet has none.
const (
	RefusalHeld     = "held"     // the reviewer kept the finding open
	RefusalAccepted = "accepted" // the reviewer accepted the reason: the finding is waived
)

// Refusal is the author's refusal of a local finding and, once a review has
// judged it, the verdict.
type Refusal struct {
	Reason    string `json:"reason"`
	RefusedAt string `json:"refused_at"`
	// Verdict is "" until a review judges the reason, then RefusalHeld or
	// RefusalAccepted.
	Verdict string `json:"verdict,omitempty"`
	// Kind is the evaluator's resolution reason for an accepted refusal:
	// acknowledged or rebutted.
	Kind string `json:"kind,omitempty"`
	// Rationale is the reviewer's one-sentence reason for its verdict.
	Rationale string `json:"rationale,omitempty"`
}

// Waiver is a finding closed because a review accepted its refusal.
type Waiver struct {
	Finding Finding `json:"finding"`
	Refusal Refusal `json:"refusal"`
}

// maxRefusalReason bounds a refusal's reason: it goes into the next review's
// prompt whole.
const maxRefusalReason = 4000

// refusalAuthor is who a refusal reply is from on the finding's thread.
// Triage counts a reply as the author's when its author is not the bot, and
// locally the bot is "" (LocalPlatform.ExcludedAuthor).
const refusalAuthor = "author"

// refusalReplies are the replies a local finding's thread carries for its
// refusal, so triage treats them as it treats replies on a pull request: a
// pending refusal is a new author reply (judged); a held one is followed by
// the bot's rejection marker (not judged again until refused anew); an
// accepted one by an ack marker (carried forward as handled, no model call).
func refusalReplies(r Refusal) []ThreadReply {
	replies := []ThreadReply{{Author: refusalAuthor, Body: r.Reason}}
	switch r.Verdict {
	case RefusalHeld:
		replies = append(replies, ThreadReply{Body: rejectedReplyMarker})
	case RefusalAccepted:
		replies = append(replies, ThreadReply{Body: fmt.Sprintf("%s%s -->", ackMarkerPrefix, r.Kind)})
	}
	return replies
}

// RefuseFinding records the author's refusal of an open finding of branch in
// store: ref is the finding's fix_ref, or its id when that names exactly one
// open finding. A new refusal replaces an earlier one and its verdict. It
// returns the refused finding.
func RefuseFinding(store StateStore, branch, ref, reason string) (*Finding, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, fmt.Errorf("the reason is empty: say why the finding does not apply")
	}
	if len(reason) > maxRefusalReason {
		return nil, fmt.Errorf("the reason is %d bytes, over the %d-byte limit: it is shown to the reviewer in full", len(reason), maxRefusalReason)
	}
	state, err := store.Load(branch)
	if err != nil {
		return nil, err
	}
	if state == nil || state.SHA == "" {
		return nil, fmt.Errorf("no local review found for branch %q in %s — run 'codecanary review' first", branch, store.Dir())
	}
	f, err := findOpenFinding(state.Findings, ref)
	if err != nil {
		return nil, err
	}
	if state.Refusals == nil {
		state.Refusals = make(map[string]Refusal)
	}
	state.Refusals[f.FixRef] = Refusal{Reason: reason, RefusedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := store.put(branch, state); err != nil {
		return nil, err
	}
	return f, nil
}

// findOpenFinding returns the open finding ref names: by fix_ref, or by id
// when exactly one open finding has it.
func findOpenFinding(open []Finding, ref string) (*Finding, error) {
	ref = strings.TrimSpace(ref)
	for _, match := range []func(Finding) bool{
		func(f Finding) bool { return f.FixRef == ref },
		func(f Finding) bool { return f.ID == ref },
	} {
		var found []int
		for i, f := range open {
			if match(f) {
				found = append(found, i)
			}
		}
		switch {
		case len(found) == 1:
			return &open[found[0]], nil
		case len(found) > 1:
			return nil, fmt.Errorf("%q names %d open findings; refuse one by its fix_ref:\n%s", ref, len(found), listFindings(open))
		}
	}
	if len(open) == 0 {
		return nil, fmt.Errorf("%q names no open finding: the last local review left none open", ref)
	}
	return nil, fmt.Errorf("%q names no open finding; the open findings are:\n%s", ref, listFindings(open))
}

// listFindings lists findings one per line: fix_ref, id, file:line, title.
func listFindings(findings []Finding) string {
	var b strings.Builder
	for _, f := range findings {
		fmt.Fprintf(&b, "  %s  %s  %s:%d  %s\n", f.FixRef, f.ID, f.File, f.Line, f.Title)
	}
	return b.String()
}
