package review

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// A review that may split its change into passes (RunOptions.MultiPass, set
// by a local review) reads every file it can instead of trimming the change
// to one prompt. When the change does not fit max_diff_size and
// max_total_size, its files are packed into groups that each fit, the review
// prompt runs once per group, and the findings are merged. Only a file that
// cannot be read whole on its own (its diff alone over max_diff_size, its
// contents over max_file_size), whose pass did not complete, or whose answer
// was cut short at the output limit is left partial.

// promptSource is what a review prompt is built from: the files it lists, the
// diff it shows and their contents. Build renders the prompt for any subset,
// so a change that does not fit one prompt can be reviewed in passes.
type promptSource struct {
	Files    []string
	Diff     string
	Contents map[string]string
	Build    func(files []string, diff string, contents map[string]string) string
}

// prompt renders the prompt for the whole source.
func (s *promptSource) prompt() string {
	return s.Build(s.Files, s.Diff, s.Contents)
}

// reviewPass is one group of files reviewed in its own prompt.
type reviewPass struct {
	Files    []string
	Diff     string
	Contents map[string]string
	// Truncated files had their diff trimmed to max_diff_size: alone, it
	// was over the limit.
	Truncated []string
	// DiffOnly files had their contents left out: alone, they were over
	// max_total_size.
	DiffOnly []string
	Prompt   string
}

// maxPassNoteFiles caps how many of the change's other files a pass prompt
// names.
const maxPassNoteFiles = 50

// planPasses splits src into review passes when it does not fit one prompt:
// its diff is over maxDiff or its files' contents are over maxTotal. It
// returns nil when src fits, so the caller sends the one prompt it already
// has.
//
// Files are taken in path order, so files of the same directory stay
// together, and packed greedily: a pass takes the next file while its diff
// and contents still fit. A file whose own diff is over maxDiff gets a pass
// of its own with its diff trimmed (capDiff); one whose own contents are over
// maxTotal gets a pass of its own without them. The plan is deterministic for
// a given source and limits.
func planPasses(src *promptSource, maxDiff, maxTotal int) []reviewPass {
	contentsSize := func(files []string) int {
		n := 0
		for _, f := range files {
			n += len(src.Contents[f])
		}
		return n
	}
	if len(src.Diff) <= maxDiff && contentsSize(src.Files) <= maxTotal {
		return nil
	}

	// A path's diff is every block for it (a local review appends the
	// working tree's diff to the branch's), in diff order. A block whose path
	// is not a listed file (a pure rename, a mode change, an empty new file:
	// FilesFromDiff lists none of them) is a few header lines: it rides with
	// the next pass that has a listed file (the last one, at the end), so
	// every block is shown exactly once and no pass is sent with an empty
	// file list.
	_, blocks := splitDiffBlocks(src.Diff)
	blockOf := make(map[string]string, len(blocks))
	for _, b := range blocks {
		blockOf[passBlockPath(b)] += b
	}
	files := slices.Sorted(slices.Values(src.Files))
	listed := make(map[string]bool, len(files))
	for _, f := range files {
		listed[f] = true
	}
	units := slices.Clone(files)
	for path := range blockOf {
		if !listed[path] {
			units = append(units, path)
		}
	}
	slices.Sort(units)
	units = slices.Compact(units)
	var passes []reviewPass
	var cur []string
	var riding string // header-less blocks waiting for a pass with a listed file
	curDiff, curContents := 0, 0
	flush := func() {
		if len(cur) == 0 {
			return
		}
		p := reviewPass{Files: cur, Contents: make(map[string]string)}
		var diff strings.Builder
		for _, f := range cur {
			diff.WriteString(blockOf[f])
			if c, ok := src.Contents[f]; ok {
				p.Contents[f] = c
			}
		}
		p.Diff = diff.String() + riding
		riding = ""
		passes = append(passes, p)
		cur, curDiff, curContents = nil, 0, 0
	}
	for _, f := range units {
		if !listed[f] {
			riding += blockOf[f]
			continue
		}
		d, c := len(blockOf[f]), len(src.Contents[f])
		if d > maxDiff || c > maxTotal {
			flush()
			p := reviewPass{Files: []string{f}, Contents: make(map[string]string)}
			var cut []string
			p.Diff, cut = capDiff(blockOf[f], maxDiff)
			if len(cut) > 0 {
				p.Truncated = []string{f}
				Stderrf(ansiYellow, "Diff of %s is %d bytes, over max_diff_size (%d) on its own — trimmed it, so it is reviewed partially\n", f, d, maxDiff)
			}
			if c > maxTotal {
				Stderrf(ansiYellow, "Contents of %s are %d bytes, over max_total_size (%d) on their own — reviewing it from the diff only\n", f, c, maxTotal)
				p.DiffOnly = []string{f}
			} else if content, ok := src.Contents[f]; ok {
				p.Contents[f] = content
			}
			p.Diff += riding
			riding = ""
			passes = append(passes, p)
			continue
		}
		if len(cur) > 0 && (curDiff+d > maxDiff || curContents+c > maxTotal) {
			flush()
		}
		cur = append(cur, f)
		curDiff += d
		curContents += c
	}
	flush()
	if riding != "" {
		if len(passes) == 0 {
			// Nothing but header-less blocks: one pass shows them.
			passes = append(passes, reviewPass{Contents: make(map[string]string)})
		}
		passes[len(passes)-1].Diff += riding
	}

	for i := range passes {
		p := &passes[i]
		p.Prompt = src.Build(p.Files, p.Diff, p.Contents)
		// One pass is one prompt: there are no other passes to tell the
		// model about.
		if len(passes) > 1 {
			p.Prompt = withPassNote(p.Prompt, i+1, len(passes), otherFiles(files, p.Files))
		}
	}
	return passes
}

// planNote is the line that says how a planned review runs. A plan of one
// pass is a change that could not be split (a single file too large on its
// own): it is reviewed in one prompt, trimmed to fit.
func planNote(passes []reviewPass, maxDiff, maxTotal int) string {
	if len(passes) == 1 {
		p := passes[0]
		if len(p.Truncated)+len(p.DiffOnly) > 0 {
			return fmt.Sprintf("Change is over max_diff_size (%d) or max_total_size (%d) and cannot be split — reviewing it in one prompt, trimmed to fit, so partially\n", maxDiff, maxTotal)
		}
		return fmt.Sprintf("Change is over max_diff_size (%d) or max_total_size (%d) and cannot be split — reviewing it in one prompt\n", maxDiff, maxTotal)
	}
	return fmt.Sprintf("Change is over max_diff_size (%d) or max_total_size (%d) — reviewing it in %d passes\n", maxDiff, maxTotal, len(passes))
}

// passBlockPath returns the path a diff block is packed under: diffBlockPath,
// or, for a block with no ---/+++ lines (a pure rename or copy, a mode-only
// change, an empty new or deleted file), the new path from its "rename to" /
// "copy to" line or its "diff --git a/x b/y" header. capDiff keeps
// diffBlockPath as it is, so a PR review is unchanged.
func passBlockPath(block string) string {
	if p := diffBlockPath(block); p != "" {
		return p
	}
	lines := strings.Split(block, "\n")
	for _, line := range lines[1:] {
		line = strings.TrimRight(line, "\r")
		for _, prefix := range []string{"rename to ", "copy to "} {
			if p, ok := strings.CutPrefix(line, prefix); ok {
				return p
			}
		}
	}
	header, ok := strings.CutPrefix(strings.TrimRight(lines[0], "\r"), "diff --git ")
	if !ok {
		return ""
	}
	// "a/P b/P": the same path on both sides, which may itself contain " b/".
	if n := len(header); n%2 == 1 {
		a, b := header[:n/2], header[n/2+1:]
		if header[n/2] == ' ' && strings.HasPrefix(a, "a/") && strings.HasPrefix(b, "b/") && a[2:] == b[2:] {
			return b[2:]
		}
	}
	if i := strings.LastIndex(header, " b/"); i >= 0 {
		return header[i+3:]
	}
	return ""
}

// otherFiles returns the files of all that are not in mine, in order.
func otherFiles(all, mine []string) []string {
	in := make(map[string]bool, len(mine))
	for _, f := range mine {
		in[f] = true
	}
	var out []string
	for _, f := range all {
		if !in[f] {
			out = append(out, f)
		}
	}
	return out
}

// passResult is what running the passes of a review produced.
type passResult struct {
	Findings []Finding
	// Failed are the files of the passes that failed or were skipped for
	// the budget.
	Failed []string
	// Truncated are the files of the passes whose answer hit the output
	// limit and could not be parsed whole; their salvaged findings are kept.
	Truncated []string
}

// truncatedNote is the line that says a review call's answer was cut short,
// so its files count as not read in full.
func truncatedNote(what string, files int) string {
	return fmt.Sprintf("%s was cut short at the output limit — its %d file(s) count as not read in full\n", what, files)
}

// runPasses runs each pass's prompt through reviewCall and merges the
// findings: in pass order, a finding that restates one an earlier pass raised
// dropped, and fix_refs renumbered from startIndex+1 so they stay unique. The
// budget is checked before every pass. A pass that fails does not stop the
// others: its files are returned as failed. A pass whose answer was cut short
// keeps the findings salvaged from it, and its files are returned as
// truncated. Only when every pass failed with
// an error is the first error returned, as a single review call's would be.
func runPasses(passes []reviewPass, provider ModelProvider, pr *PRData, incremental bool, cfg *ReviewConfig, tracker *UsageTracker, prNumber, startIndex int) (passResult, error) {
	var res passResult
	var firstErr error
	failed := 0
	for i, p := range passes {
		Stderrf(ansiBold, "Review pass %d of %d: %d file(s), %d-byte prompt\n", i+1, len(passes), len(p.Files), len(p.Prompt))
		if err := CheckBudget(tracker, cfg.MaxBudgetUSD); err != nil {
			Stderrf(ansiYellow, "Skipping review pass %d of %d: %v\n", i+1, len(passes), err)
			res.Failed = append(res.Failed, p.Files...)
			continue
		}
		findings, truncated, err := reviewCall(provider, p.Prompt, pr, incremental, cfg, tracker)
		if err != nil {
			Stderrf(ansiYellow, "Review pass %d of %d failed: %v\n", i+1, len(passes), err)
			res.Failed = append(res.Failed, p.Files...)
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if truncated {
			Stderrf(ansiYellow, "%s", truncatedNote(fmt.Sprintf("Review pass %d of %d's answer", i+1, len(passes)), len(p.Files)))
			res.Truncated = append(res.Truncated, p.Files...)
		}
		res.Findings = append(res.Findings, FilterKnownDuplicates(findings, res.Findings)...)
	}
	if failed == len(passes) && firstErr != nil {
		return passResult{}, firstErr
	}
	prefix := fixRefPrefix(prNumber)
	for i := range res.Findings {
		res.Findings[i].FixRef = fmt.Sprintf("%s-%d", prefix, startIndex+1+i)
	}
	return res, nil
}

// PartialReviewError is returned by a local review that finished but did not
// read the whole change, unless the caller accepts that (--allow-partial).
// Like FailOnSeverityError it is a finished review, not a failed run: the
// result was published and the state saved.
type PartialReviewError struct {
	Unread []UnreadFile // the files that make the review partial
}

func (e *PartialReviewError) Error() string {
	return fmt.Sprintf("partial review: %d file(s) not read in full (--allow-partial accepts a partial review)", len(e.Unread))
}

// partialUnread returns the files that make a review partial, without the
// ignored and binary ones.
func partialUnread(c *ReviewCoverage) []UnreadFile {
	var out []UnreadFile
	for _, u := range c.Unread() {
		if unreadIsPartial(u.Reason) {
			out = append(out, u)
		}
	}
	return out
}

// partialNote is the one line that names the files a partial review did not
// read whole.
func partialNote(unread []UnreadFile) string {
	parts := make([]string, len(unread))
	for i, u := range unread {
		parts[i] = fmt.Sprintf("%s (%s)", u.Path, u.Reason)
	}
	return fmt.Sprintf("Partial review — not read in full: %s\n", strings.Join(parts, ", "))
}

// checkPartial prints the partial note when coverage is partial and returns
// a PartialReviewError unless allow is set.
func checkPartial(c *ReviewCoverage, allow bool) error {
	unread := partialUnread(c)
	if len(unread) == 0 {
		return nil
	}
	Stderrf(ansiYellow, "%s", partialNote(unread))
	if allow {
		return nil
	}
	return &PartialReviewError{Unread: unread}
}

// joinFinished combines the errors of a finished review (--fail-on, partial)
// so both are visible. A single one is returned as is.
func joinFinished(failOn, partial error) error {
	switch {
	case partial == nil:
		return failOn
	case failOn == nil:
		return partial
	default:
		return errors.Join(failOn, partial)
	}
}

// addUnique appends to list the files not already in it.
func addUnique(list []string, files ...string) []string {
	have := make(map[string]bool, len(list))
	for _, f := range list {
		have[f] = true
	}
	for _, f := range files {
		if !have[f] {
			list = append(list, f)
			have[f] = true
		}
	}
	return list
}
