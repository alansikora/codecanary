package review

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// threadLabel returns a short label for logging: "path:line — severity — id".
// It extracts the severity and finding ID from the thread body's header line
// and formats them cleanly without raw markdown syntax.
func threadLabel(t ReviewThread) string {
	sev := severityFromThreadBody(t.Body)
	id := FindingIDFromThread(t.Body)
	icon := severityIcon(sev)
	if id != "" {
		return fmt.Sprintf("%s:%d \u2014 %s %s \u2014 %s", t.Path, t.Line, icon, sev, id)
	}
	return fmt.Sprintf("%s:%d", t.Path, t.Line)
}

// severityIcon returns the emoji icon for a severity level.
func severityIcon(severity string) string {
	switch strings.ToLower(severity) {
	case "critical":
		return "\U0001F534" // 🔴
	case "bug":
		return "\U0001F7E0" // 🟠
	case "warning":
		return "\U0001F7E1" // 🟡
	case "suggestion":
		return "\U0001F535" // 🔵
	case "nitpick":
		return "\u26AA" // ⚪
	default:
		return "\U0001F535" // 🔵
	}
}

// severityOrder returns a sort rank for a severity level (lower = more severe).
func severityOrder(severity string) int {
	switch strings.ToLower(severity) {
	case "critical":
		return 0
	case "bug":
		return 1
	case "warning":
		return 2
	case "suggestion":
		return 3
	case "nitpick":
		return 4
	default:
		return 5
	}
}

// sortFindings sorts findings by severity (most severe first), preserving
// relative order among findings of the same severity.
func sortFindings(findings []Finding) {
	sort.SliceStable(findings, func(i, j int) bool {
		return severityOrder(findings[i].Severity) < severityOrder(findings[j].Severity)
	})
}

// severityLabel returns a human-friendly plural-aware label for counts.
func severityLabel(sev string, n int) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, sev)
	}
	switch sev {
	case "warning":
		return fmt.Sprintf("%d warnings", n)
	case "nitpick":
		return fmt.Sprintf("%d nitpicks", n)
	default:
		return fmt.Sprintf("%d %ss", n, sev)
	}
}

// FormatMarkdown formats review findings as a markdown string suitable for a
// PR comment.
func FormatMarkdown(result *ReviewResult) string {
	var b strings.Builder

	// Sort findings by severity.
	sortFindings(result.Findings)

	fmt.Fprintf(&b, "## \U0001F425 CodeCanary \u2014 PR #%d\n\n", result.PRNumber)

	// Summary section.
	if result.Summary != "" {
		fmt.Fprintf(&b, "### Summary\n%s\n", result.Summary)
	} else {
		b.WriteString("### Summary\n")
		b.WriteString(buildSeveritySummary(result.Findings))
		b.WriteString("\n")
	}

	// Individual findings.
	for _, f := range result.Findings {
		b.WriteString("\n---\n\n")
		icon := severityIcon(f.Severity)
		fmt.Fprintf(&b, "### %s `%s` in `%s:%d`%s\n", icon, f.ID, f.File, f.Line, markdownFixRef(result, f))
		fmt.Fprintf(&b, "**%s**\n\n", f.Title)
		fmt.Fprintf(&b, "%s\n", f.Description)

		if f.Suggestion != "" {
			fmt.Fprintf(&b, "\n> **Suggestion**: %s\n", f.Suggestion)
		}

	}
	b.WriteString(markdownRefusals(result))

	b.WriteString(formatOpenQuestions(result.Questions))
	b.WriteString(renderCoverageNote(result.Coverage))
	if line := localGateLine(result); line != "" {
		fmt.Fprintf(&b, "\n**%s**\n", line)
	}

	// Embed review data as hidden HTML comment for review data extraction.
	jsonData, err := json.Marshal(result)
	if err == nil {
		fmt.Fprintf(&b, "\n%s%s%s\n", reviewMarkerPrefixes[0], string(jsonData), reviewMarkerSuffix)
	}

	return b.String()
}

// severityLevels defines the canonical ordering of severity levels.
// NOTE: validSeverities in config.go is derived from this slice,
// so any entry added here becomes an accepted config value.
var severityLevels = []string{"critical", "bug", "warning", "suggestion", "nitpick"}

// ValidateSeverity reports whether s is one of the canonical severity levels.
func ValidateSeverity(s string) error {
	for _, level := range severityLevels {
		if s == level {
			return nil
		}
	}
	return fmt.Errorf("invalid severity %q: must be one of: %s", s, strings.Join(severityLevels, ", "))
}

// countSeverities counts findings by severity across one or more lists.
func countSeverities(lists ...[]Finding) (counts map[string]int, total int) {
	counts = map[string]int{}
	for _, list := range lists {
		for _, f := range list {
			counts[strings.ToLower(f.Severity)]++
			total++
		}
	}
	return counts, total
}

// buildSeveritySummary builds a default summary line from severity counts.
func buildSeveritySummary(findings []Finding) string {
	counts, total := countSeverities(findings)
	var parts []string
	for _, sev := range severityLevels {
		if n := counts[sev]; n > 0 {
			parts = append(parts, severityLabel(sev, n))
		}
	}
	return fmt.Sprintf("Found %d issues (%s)", total, strings.Join(parts, ", "))
}

// FormatReviewBody renders the summary body for a PR review, including hidden
// review data. Every finding is posted as its own comment (inline or
// file-level, see buildReviewPosts); hasComments says whether any were, so
// the body can point to them. Open questions are listed in a collapsed
// section of their own.
func FormatReviewBody(result *ReviewResult, hasComments bool) string {
	var b strings.Builder

	fmt.Fprintf(&b, "## \U0001F425 CodeCanary \u2014 PR #%d\n\n", result.PRNumber)

	// Summary section.
	switch {
	case result.Summary != "":
		fmt.Fprintf(&b, "### Summary\n%s\n", result.Summary)
	case len(result.Findings) == 0:
		b.WriteString("### Summary\nNo issues found.\n")
	default:
		b.WriteString("### Summary\n")
		b.WriteString(buildSeveritySummary(result.Findings))
		b.WriteString("\n")
	}

	if hasComments {
		b.WriteString("\n\U0001F4AC See the review comments for details.\n")
	}

	b.WriteString(formatOpenQuestions(result.Questions))

	// Fix-all prompt in a collapsible section.
	if len(result.Findings) > 0 {
		b.WriteString("\n<details>\n<summary>\U0001F527 Fix all with AI</summary>\n\n")
		b.WriteString("Copy the prompt below and paste it into your AI coding tool:\n\n")
		prompt := buildFixAllPrompt(result.Findings)
		fence := codeFence(prompt)
		fmt.Fprintf(&b, "%s\n", fence)
		b.WriteString(prompt)
		fmt.Fprintf(&b, "%s\n\n", fence)
		b.WriteString("</details>\n")
	}

	b.WriteString(renderCoverageNote(result.Coverage))

	// Embed review data as hidden HTML comment for review data extraction.
	jsonData, err := json.Marshal(result)
	if err == nil {
		fmt.Fprintf(&b, "\n%s%s%s\n", reviewMarkerPrefixes[0], string(jsonData), reviewMarkerSuffix)
	}

	return b.String()
}

// formatOpenQuestions renders findings flagged needs_verification as a
// collapsed Markdown section, or "" when there are none. Questions are not
// threads: nothing to reply to or resolve, and they never block the PR.
func formatOpenQuestions(questions []Finding) string {
	if len(questions) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n<details>\n<summary>❓ Open questions (%d) — could not be verified from the diff; no reply needed</summary>\n\n", len(questions))
	for _, q := range questions {
		loc := q.File
		if q.Line > 0 {
			loc = fmt.Sprintf("%s:%d", q.File, q.Line)
		}
		fmt.Fprintf(&b, "- **%s** (`%s`)\n", q.Title, loc)
		if d := strings.TrimSpace(q.Description); d != "" {
			fmt.Fprintf(&b, "\n  %s\n", strings.ReplaceAll(d, "\n", "\n  "))
		}
		b.WriteString("\n")
	}
	b.WriteString("</details>\n")
	return b.String()
}

// buildFixAllPrompt constructs a copy-pasteable prompt that addresses all findings.
func buildFixAllPrompt(findings []Finding) string {
	var b strings.Builder

	b.WriteString("Fix the following code review findings. For each finding, apply the suggested fix or resolve the described issue.\n")

	for _, f := range findings {
		b.WriteString("\n---\n\n")
		fmt.Fprintf(&b, "## File: %s, Line: %d\n", f.File, f.Line)
		fmt.Fprintf(&b, "**Issue (%s):** %s\n", f.Severity, f.Title)
		fmt.Fprintf(&b, "%s\n", f.Description)
		if f.Suggestion != "" {
			fmt.Fprintf(&b, "Suggested fix: %s\n", f.Suggestion)
		}
	}

	return b.String()
}

// codeFence returns a backtick fence long enough to safely wrap content.
// It scans for the longest consecutive backtick run and returns one longer,
// with a minimum of 3.
func codeFence(content string) string {
	max := 0
	cur := 0
	for _, ch := range content {
		if ch == '`' {
			cur++
			if cur > max {
				max = cur
			}
		} else {
			cur = 0
		}
	}
	n := max + 1
	if n < 3 {
		n = 3
	}
	return strings.Repeat("`", n)
}

// The tags that open the first visible line of every finding comment, so a
// script can tell blocking from non-blocking findings with a grep.
const (
	blockingTag    = "[blocking]"
	nonBlockingTag = "[non-blocking]"
)

// blockingLabel returns the tag for a finding of the given severity.
func blockingLabel(severity string) string {
	if isBlocking(severity) {
		return blockingTag
	}
	return nonBlockingTag
}

// FormatFindingComment renders a single finding as markdown for an inline PR
// review comment. The finding data is embedded as JSON in the HTML marker so it
// can be round-tripped without lossy body parsing.
func FormatFindingComment(f *Finding) string {
	var b strings.Builder

	// Embed finding JSON for lossless roundtripping.
	if jsonData, err := json.Marshal(f); err == nil {
		fmt.Fprintf(&b, "%s%s%s\n", findingMarkerPrefix, string(jsonData), reviewMarkerSuffix)
	} else {
		fmt.Fprintf(&b, "%s%s\n", findingMarkerPrefix, reviewMarkerSuffix)
	}
	icon := severityIcon(f.Severity)
	fmt.Fprintf(&b, "%s %s **%s** \u2014 `%s`\n\n", blockingLabel(f.Severity), icon, f.Severity, f.ID)
	if isBodyFinding(*f) {
		b.WriteString(bodyFindingNote + "\n\n")
	}
	fmt.Fprintf(&b, "%s\n", f.Description)

	if f.Suggestion != "" {
		fmt.Fprintf(&b, "\n> **Suggestion**: %s\n", f.Suggestion)
	}

	return b.String()
}

// FormatTerminal formats review findings with ANSI colors for terminal display.
func FormatTerminal(result *ReviewResult) string {
	var b strings.Builder
	colors := colorsEnabled()

	sortFindings(result.Findings)
	sortFindings(result.StillOpen)

	// Header.
	b.WriteString("\n")
	if result.PRNumber > 0 {
		fmt.Fprintf(&b, "  %s — PR #%d\n\n", applyStyle(colors, ansiBold, "CodeCanary"), result.PRNumber)
	} else {
		fmt.Fprintf(&b, "  %s — Local Review\n\n", applyStyle(colors, ansiBold, "CodeCanary"))
	}

	// Summary.
	if result.Summary != "" {
		fmt.Fprintf(&b, "  %s\n\n", result.Summary)
	} else if len(result.Findings) > 0 || len(result.StillOpen) > 0 {
		fmt.Fprintf(&b, "  %s\n\n", buildTerminalSummary(result.Findings, result.StillOpen, colors))
	} else {
		fmt.Fprintf(&b, "  %s\n\n", applyStyle(colors, ansiGreen, "No issues found"))
	}

	// Separator.
	sep := terminalSeparator()
	b.WriteString(sep)
	b.WriteString("\n")

	// New findings.
	for _, f := range result.Findings {
		writeTerminalFinding(&b, &f, colors)
		b.WriteString(sep)
		b.WriteString("\n")
	}

	// Still-open findings from previous reviews.
	for _, f := range result.StillOpen {
		writeTerminalFinding(&b, &f, colors)
		if r, ok := result.Refusals[f.FixRef]; ok {
			fmt.Fprintf(&b, "  %s\n", applyStyle(colors, ansiYellow, refusalLine(r)))
		}
		b.WriteString(sep)
		b.WriteString("\n")
	}
	writeTerminalWaived(&b, result.RefusalsAccepted, colors)

	writeTerminalOpenQuestions(&b, result.Questions, colors)
	writeTerminalCoverage(&b, result.Coverage, colors)
	if line := localGateLine(result); line != "" {
		style := ansiYellow
		if *result.Approved {
			style = ansiGreen
		}
		fmt.Fprintf(&b, "\n  %s\n", applyStyle(colors, style, line))
	}

	return b.String()
}

// markdownFixRef is a finding's fix_ref as a local review's Markdown heading
// shows it (the name `codecanary refuse` takes); "" for a pull request's
// result, whose Markdown is unchanged.
func markdownFixRef(result *ReviewResult, f Finding) string {
	if result.Approved == nil || f.FixRef == "" {
		return ""
	}
	return fmt.Sprintf(" (`%s`)", f.FixRef)
}

// refusalLine is the line shown under an open finding the author refused:
// the reason and, when a review judged it, why the finding was kept open.
func refusalLine(r Refusal) string {
	line := "Refused: " + oneLine(r.Reason)
	switch {
	case r.Verdict == RefusalHeld && r.Rationale != "":
		line += " — held by the reviewer: " + oneLine(r.Rationale)
	case r.Verdict == RefusalHeld:
		line += " — held by the reviewer"
	default:
		line += " — not judged yet"
	}
	return line
}

// waiverLine is one waived finding: what it was, the refusal, and why the
// reviewer accepted it.
func waiverLine(w Waiver) string {
	f := w.Finding
	line := fmt.Sprintf("%s %s (%s:%d) %s — refused: %s", f.FixRef, f.ID, f.File, f.Line, oneLine(f.Title), oneLine(w.Refusal.Reason))
	if w.Refusal.Rationale != "" {
		line += " — accepted: " + oneLine(w.Refusal.Rationale)
	}
	return line
}

// oneLine joins text onto one line.
func oneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// markdownRefusals renders a local review's still-open findings (with their
// refusals) and its accepted refusals; "" when there are neither.
func markdownRefusals(result *ReviewResult) string {
	var b strings.Builder
	if result.Approved != nil && len(result.StillOpen) > 0 {
		fmt.Fprintf(&b, "\n### Still open (%d)\n\n", len(result.StillOpen))
		for _, f := range result.StillOpen {
			fmt.Fprintf(&b, "- %s `%s` in `%s:%d`%s: %s\n", severityIcon(f.Severity), f.ID, f.File, f.Line, markdownFixRef(result, f), oneLine(f.Title))
			if r, ok := result.Refusals[f.FixRef]; ok {
				fmt.Fprintf(&b, "  - %s\n", refusalLine(r))
			}
		}
	}
	if len(result.RefusalsAccepted) > 0 {
		fmt.Fprintf(&b, "\n### Refusals accepted (%d)\n\n", len(result.RefusalsAccepted))
		for _, w := range result.RefusalsAccepted {
			fmt.Fprintf(&b, "- %s\n", waiverLine(w))
		}
	}
	return b.String()
}

// writeTerminalWaived lists a local review's accepted refusals.
func writeTerminalWaived(b *strings.Builder, waived []Waiver, colors bool) {
	if len(waived) == 0 {
		return
	}
	fmt.Fprintf(b, "\n  %s\n", applyStyle(colors, ansiBold, fmt.Sprintf("Refusals accepted (%d) — waived, not blocking", len(waived))))
	for _, w := range waived {
		fmt.Fprintf(b, "  %s\n", applyStyle(colors, ansiDim, waiverLine(w)))
	}
}

// localGateLine is the line a local review ends with: whether it approved
// the tree it read and, if not, why. "" when the result carries no approval
// verdict (a pull request).
func localGateLine(result *ReviewResult) string {
	if result.Approved == nil {
		return ""
	}
	if *result.Approved {
		return fmt.Sprintf("Approved: tree %s", result.Tree)
	}
	var why []string
	if result.Complete != nil && !*result.Complete {
		why = append(why, "not every changed file was read whole")
	}
	if state, desc := CommitStatusForFindings(slices.Concat(result.Findings, result.StillOpen)); state != "success" {
		why = append(why, "open findings ("+desc+")")
	}
	if result.treeNote != "" {
		why = append(why, result.treeNote)
	}
	return "Not approved: " + strings.Join(why, "; ")
}

// writeTerminalOpenQuestions lists findings flagged needs_verification in a
// short section after the findings. They are not saved as open findings.
func writeTerminalOpenQuestions(b *strings.Builder, questions []Finding, colors bool) {
	if len(questions) == 0 {
		return
	}
	fmt.Fprintf(b, "\n  %s\n", applyStyle(colors, ansiBold,
		fmt.Sprintf("Open questions (%d) — could not be verified from the diff; not tracked", len(questions))))
	for _, q := range questions {
		loc := q.File
		if q.Line > 0 {
			loc = fmt.Sprintf("%s:%d", q.File, q.Line)
		}
		fmt.Fprintf(b, "\n  ? %s  %s\n", stripInlineMarkdown(q.Title, colors), applyStyle(colors, ansiDim, loc))
		if d := strings.TrimSpace(q.Description); d != "" {
			writeFormattedText(b, d, colors)
		}
	}
	b.WriteString("\n")
}

// coverageGroup is one labelled bucket of a ReviewCoverage.
type coverageGroup struct {
	Label string
	Files []string
}

// coverageGroups returns the non-empty coverage buckets with their labels,
// in display order. Shared by the Markdown and terminal renderers.
//
// Excluded files (ignore patterns, binaries) are left out on purpose: they
// are excluded by configuration on every review, so listing them would put
// the note on every review and bury the files that were actually cut short.
// They remain in ReviewCoverage for JSON output.
func coverageGroups(c *ReviewCoverage) []coverageGroup {
	if c.IsEmpty() {
		return nil
	}
	var groups []coverageGroup
	for _, g := range []coverageGroup{
		{"Reviewed from the diff only (contents over `max_file_size` / `max_total_size`, or a symlink)", c.DiffOnly},
		{"Diff truncated (over `max_diff_size`)", c.TruncatedDiff},
		{"Not reviewed (its review pass failed or was skipped for `max_budget_usd`)", c.PassFailed},
		{"Answer cut short (the model hit its output limit; findings after the cut are lost)", c.AnswerTruncated},
	} {
		if len(g.Files) > 0 {
			groups = append(groups, g)
		}
	}
	return groups
}

// renderCoverageNote renders a collapsed Markdown note listing changed files
// the review did not see in full. Returns "" when coverage is complete, so
// callers can append it unconditionally.
func renderCoverageNote(c *ReviewCoverage) string {
	groups := coverageGroups(c)
	if len(groups) == 0 {
		return ""
	}
	n := len(c.DiffOnly) + len(c.TruncatedDiff) + len(c.PassFailed) + len(c.AnswerTruncated)
	var b strings.Builder
	fmt.Fprintf(&b, "\n<details>\n<summary>\u2139\uFE0F Review coverage: %d file%s reviewed partially</summary>\n\n", n, pluralS(n))
	for _, g := range groups {
		fmt.Fprintf(&b, "**%s**\n", g.Label)
		for _, f := range g.Files {
			fmt.Fprintf(&b, "- `%s`\n", strings.ReplaceAll(f, "`", "'"))
		}
		b.WriteString("\n")
	}
	b.WriteString("</details>\n")
	return b.String()
}

// writeTerminalCoverage writes a dim footer listing changed files the review
// did not see in full. Writes nothing when coverage is complete.
func writeTerminalCoverage(b *strings.Builder, c *ReviewCoverage, colors bool) {
	groups := coverageGroups(c)
	if len(groups) == 0 {
		return
	}
	b.WriteString("\n")
	for _, g := range groups {
		label := strings.ReplaceAll(g.Label, "`", "")
		fmt.Fprintf(b, "  %s\n", applyStyle(colors, ansiDim, label+":"))
		for _, f := range g.Files {
			fmt.Fprintf(b, "  %s\n", applyStyle(colors, ansiDim, "  "+f))
		}
	}
}

// buildTerminalSummary builds a summary with severity counts and status breakdown.
func buildTerminalSummary(findings, stillOpen []Finding, colors bool) string {
	counts, total := countSeverities(findings, stillOpen)

	var parts []string
	for _, sev := range severityLevels {
		if n := counts[sev]; n > 0 {
			label := severityLabel(sev, n)
			parts = append(parts, applyStyle(colors, severityColor(sev), label))
		}
	}
	summary := fmt.Sprintf("Found %d issues (%s)", total, strings.Join(parts, ", "))

	// Add status breakdown when there are both new and still-open findings.
	if len(findings) > 0 && len(stillOpen) > 0 {
		newTag := applyStyle(colors, ansiGreen, fmt.Sprintf("%d new", len(findings)))
		openTag := applyStyle(colors, ansiYellow, fmt.Sprintf("%d still open", len(stillOpen)))
		summary += fmt.Sprintf(" — %s, %s", newTag, openTag)
	} else if len(stillOpen) > 0 && len(findings) == 0 {
		openTag := applyStyle(colors, ansiYellow, fmt.Sprintf("%d still open", len(stillOpen)))
		summary += fmt.Sprintf(" — %s", openTag)
	}

	return summary
}

// applyStyle wraps text in an ANSI style code if colors are enabled.
func applyStyle(colors bool, style, text string) string {
	if !colors {
		return text
	}
	return style + text + ansiReset
}

// terminalSeparator returns a horizontal rule sized to the terminal.
func terminalSeparator() string {
	w := terminalWidth(60)
	// Leave 2-char indent, cap at reasonable width.
	lineW := w - 4
	if lineW < 20 {
		lineW = 20
	}
	if lineW > 80 {
		lineW = 80
	}
	return "  " + strings.Repeat("━", lineW)
}

// statusTag returns a colored status label for terminal display.
func statusTag(status string, colors bool) string {
	switch status {
	case "new":
		return applyStyle(colors, ansiGreen, "new")
	case "still open":
		return applyStyle(colors, ansiYellow, "still open")
	default:
		return ""
	}
}

// writeTerminalFinding writes a single finding block with ANSI formatting.
func writeTerminalFinding(b *strings.Builder, f *Finding, colors bool) {
	b.WriteString("\n")

	// Finding header: ● severity  finding-id  [status]
	dot := "●"
	if colors {
		dot = severityDot(f.Severity)
	}
	sevLabel := applyStyle(colors, severityColor(f.Severity), f.Severity)
	findingID := applyStyle(colors, ansiCyan, f.ID)
	header := fmt.Sprintf("  %s %s  %s", dot, sevLabel, findingID)
	if f.FixRef != "" {
		header += "  " + applyStyle(colors, ansiDim, f.FixRef)
	}
	if tag := statusTag(f.Status, colors); tag != "" {
		header += "  " + tag
	}
	fmt.Fprintf(b, "%s\n", header)

	// File location.
	if f.File != "" {
		loc := fmt.Sprintf("%s:%d", f.File, f.Line)
		fmt.Fprintf(b, "  %s\n", applyStyle(colors, ansiDim, loc))
	}

	// Title — skip if empty or if it duplicates the start of the description
	// (e.g. findings reconstructed from thread bodies where title = first line of description).
	title := strings.TrimSpace(f.Title)
	if title != "" {
		titleRendered := stripInlineMarkdown(title, colors)
		showTitle := true
		if f.Description != "" {
			compareTitle := strings.TrimSuffix(title, "...")
			if strings.HasPrefix(strings.TrimSpace(f.Description), compareTitle) {
				showTitle = false
			}
		}
		if showTitle {
			fmt.Fprintf(b, "  %s\n", applyStyle(colors, ansiBold, titleRendered))
			b.WriteString("\n")
		}
	}

	// Description.
	if f.Description != "" {
		writeFormattedText(b, f.Description, colors)
		b.WriteString("\n")
	}

	// Suggestion.
	if f.Suggestion != "" {
		fmt.Fprintf(b, "  %s\n", applyStyle(colors, ansiBold, "Suggestion:"))
		writeFormattedText(b, f.Suggestion, colors)
		b.WriteString("\n")
	}
}

// writeFormattedText renders text with code blocks extracted and box-drawn.
func writeFormattedText(b *strings.Builder, text string, colors bool) {
	segments := splitCodeBlocks(text)
	for _, seg := range segments {
		if seg.isCode {
			writeCodeBlock(b, seg.content, colors)
		} else {
			// Wrap plain text lines with 2-space indent.
			plain := stripInlineMarkdown(strings.TrimSpace(seg.content), colors)
			for _, line := range strings.Split(plain, "\n") {
				fmt.Fprintf(b, "  %s\n", line)
			}
		}
	}
}

// textSegment represents a chunk of text that is either plain or a code block.
type textSegment struct {
	content string
	isCode  bool
}

// codeBlockRe matches fenced code blocks (```lang\n...\n```).
var codeBlockRe = regexp.MustCompile("(?s)```[a-zA-Z]*\n(.*?)```")

// splitCodeBlocks splits text into alternating plain text and code segments.
func splitCodeBlocks(text string) []textSegment {
	var segments []textSegment
	matches := codeBlockRe.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return []textSegment{{content: text, isCode: false}}
	}

	prev := 0
	for _, m := range matches {
		// m[0]:m[1] is the full match, m[2]:m[3] is the capture group (code content).
		if m[0] > prev {
			segments = append(segments, textSegment{content: text[prev:m[0]], isCode: false})
		}
		segments = append(segments, textSegment{content: text[m[2]:m[3]], isCode: true})
		prev = m[1]
	}
	if prev < len(text) {
		segments = append(segments, textSegment{content: text[prev:], isCode: false})
	}
	return segments
}

// writeCodeBlock renders a code block with box-drawing borders.
func writeCodeBlock(b *strings.Builder, code string, colors bool) {
	code = strings.TrimRight(code, "\n")
	lines := strings.Split(code, "\n")

	// Determine box width from longest line (rune count, not byte count).
	maxLen := 40
	for _, line := range lines {
		if w := utf8.RuneCountInString(line); w > maxLen {
			maxLen = w
		}
	}
	boxW := maxLen + 2 // padding
	if boxW > 78 {
		boxW = 78
	}

	border := applyStyle(colors, ansiDim, "┌"+strings.Repeat("─", boxW))
	fmt.Fprintf(b, "  %s\n", border)
	for _, line := range lines {
		pipe := applyStyle(colors, ansiDim, "│")
		fmt.Fprintf(b, "  %s %s\n", pipe, line)
	}
	border = applyStyle(colors, ansiDim, "└"+strings.Repeat("─", boxW))
	fmt.Fprintf(b, "  %s\n", border)
}

// inlineBoldRe matches **bold** markdown.
var inlineBoldRe = regexp.MustCompile(`\*\*(.+?)\*\*`)

// inlineCodeRe matches `code` markdown.
var inlineCodeRe = regexp.MustCompile("`([^`]+)`")

// stripInlineMarkdown converts inline markdown to ANSI styling or plain text.
func stripInlineMarkdown(text string, colors bool) string {
	// Replace **bold** with ANSI bold or plain text.
	text = inlineBoldRe.ReplaceAllStringFunc(text, func(m string) string {
		inner := inlineBoldRe.FindStringSubmatch(m)[1]
		return applyStyle(colors, ansiBold, inner)
	})
	// Replace `code` with ANSI cyan or plain text.
	text = inlineCodeRe.ReplaceAllStringFunc(text, func(m string) string {
		inner := inlineCodeRe.FindStringSubmatch(m)[1]
		return applyStyle(colors, ansiCyan, inner)
	})
	return text
}

// FormatUsageTable renders a usage table with per-model token counts and costs.
func FormatUsageTable(tracker *UsageTracker, colors bool) string {
	calls := tracker.Calls()
	if len(calls) == 0 {
		return ""
	}

	var b strings.Builder

	// Determine model column width from longest model name.
	modelW := 5 // minimum "Model"
	for _, c := range calls {
		if w := utf8.RuneCountInString(c.Model); w > modelW {
			modelW = w
		}
	}
	if modelW > 40 {
		modelW = 40
	}

	lineW := modelW + 52 // model + numeric columns + spacing
	sep := "  " + applyStyle(colors, ansiDim, strings.Repeat("─", lineW))

	b.WriteString("\n")
	b.WriteString(sep + "\n")
	header := fmt.Sprintf("  %-*s  %8s  %8s  %8s  %10s", modelW, "Model", "Input", "Output", "Cache", "Cost")
	b.WriteString(applyStyle(colors, ansiBold, header) + "\n")
	b.WriteString(sep + "\n")

	// Rows.
	var totalInput, totalOutput, totalCache int
	var totalCost float64
	var totalDuration int
	for _, c := range calls {
		cache := c.CacheReadTokens + c.CacheCreateTokens
		model := c.Model
		if utf8.RuneCountInString(model) > modelW {
			model = string([]rune(model)[:modelW-1]) + "…"
		}
		fmt.Fprintf(&b, "  %-*s  %8s  %8s  %8s  %10s\n",
			modelW, model,
			formatTokenCount(c.InputTokens),
			formatTokenCount(c.OutputTokens),
			formatTokenCount(cache),
			formatCostUSD(c.CostUSD),
		)
		totalInput += c.InputTokens
		totalOutput += c.OutputTokens
		totalCache += cache
		totalCost += c.CostUSD
		totalDuration += c.DurationMS
	}

	// Total row when there are multiple models.
	if len(calls) > 1 {
		b.WriteString(sep + "\n")
		total := fmt.Sprintf("  %-*s  %8s  %8s  %8s  %10s",
			modelW, "Total",
			formatTokenCount(totalInput),
			formatTokenCount(totalOutput),
			formatTokenCount(totalCache),
			formatCostUSD(totalCost),
		)
		b.WriteString(applyStyle(colors, ansiBold, total) + "\n")
	}

	// Duration footer.
	if totalDuration > 0 {
		durStr := formatDurationMS(totalDuration)
		fmt.Fprintf(&b, "  %s\n", applyStyle(colors, ansiDim, fmt.Sprintf("Duration: %s", durStr)))
	}

	// PR size footer.
	prAdded, prRemoved, prFiles := tracker.PRSize()
	if prAdded > 0 || prRemoved > 0 || prFiles > 0 {
		fmt.Fprintf(&b, "  %s\n", applyStyle(colors, ansiDim,
			fmt.Sprintf("PR size: +%d/-%d lines, %d files", prAdded, prRemoved, prFiles)))
	}

	b.WriteString("\n")
	return b.String()
}

// formatTokenCount formats a token count with thousand separators.
func formatTokenCount(n int) string {
	if n == 0 {
		return "–"
	}
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var result strings.Builder
	for i, ch := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			result.WriteByte(',')
		}
		result.WriteRune(ch)
	}
	return result.String()
}

// formatCostUSD formats a USD cost value.
func formatCostUSD(cost float64) string {
	if cost == 0 {
		return "–"
	}
	return fmt.Sprintf("$%.4f", cost)
}

// formatDurationMS formats milliseconds as a human-readable duration.
func formatDurationMS(ms int) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000)
}

// FormatJSON formats review findings as a JSON string.
func FormatJSON(result *ReviewResult) (string, error) {
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshaling review result: %w", err)
	}
	return string(data), nil
}
