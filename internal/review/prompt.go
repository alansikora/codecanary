package review

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// escapePromptTag neutralises any XML-like tag matching tagName in content,
// preventing adversarial repos from injecting fake prompt sections.
// Replaces every "<" immediately followed by tagName or /tagName with "&lt;"
// which covers all variants: opening, closing, self-closing, with or without
// attributes or whitespace. Only "<" needs escaping — a trailing ">" without
// a preceding "<tagName" is inert text and cannot form or close a tag.
func escapePromptTag(content, tagName string) string {
	content = strings.ReplaceAll(content, "</"+tagName, "&lt;/"+tagName)
	content = strings.ReplaceAll(content, "<"+tagName, "&lt;"+tagName)
	return content
}

// escapeAllTags replaces every "<" and ">" in content with their HTML entities,
// fully neutralising any XML-like tag injection. Both characters are escaped so
// that LLM parsers that resolve "&lt;" back to "<" still cannot match a closing
// ">" to form a complete tag. Use this for untrusted user content (PR title,
// body, thread replies) where no structural tags should survive.
func escapeAllTags(content string) string {
	content = strings.ReplaceAll(content, "<", "&lt;")
	content = strings.ReplaceAll(content, ">", "&gt;")
	return content
}

// writeFencedBlock writes content inside a dynamic-length code fence with the
// given language specifier, preventing content containing backtick runs from
// breaking out.
func writeFencedBlock(b *strings.Builder, lang, content string) {
	fence := codeFence(content)
	fmt.Fprintf(b, "%s%s\n", fence, lang)
	b.WriteString(content)
	if !strings.HasSuffix(content, "\n") {
		b.WriteString("\n")
	}
	fmt.Fprintf(b, "%s\n", fence)
}

// BuildPrompt constructs the review prompt from PR data and review config.
// startIndex is the number of existing findings across prior reviews so that
// fix_ref numbering continues from where the last review left off.
func BuildPrompt(pr *PRData, cfg *ReviewConfig, startIndex int, projectDocs map[string]string) string {
	var b strings.Builder

	b.WriteString("You are a code reviewer. Review the following pull request and report findings.\n")
	b.WriteString("You will be given the full contents of changed files for context, along with the diff. Only report issues that are directly related to the changes in the diff — do not flag pre-existing issues in unchanged code. Do not report a finding if your analysis concludes that the code is correct and no action is needed — only report findings that require the author to make a change or consider a specific alternative.\n")
	b.WriteString("Also consider whether the changes could cause side effects in other files that depend on or interact with the modified code (e.g. callers, importers, shared state). If you identify a potential side effect, anchor your finding to the relevant line in the diff and describe the affected downstream code in the description.\n\n")

	// PR / branch metadata.
	if pr.Number > 0 {
		fmt.Fprintf(&b, "## Pull Request #%d\n", pr.Number)
	} else {
		fmt.Fprintf(&b, "## Branch Review: %s\n", pr.HeadBranch)
	}
	fmt.Fprintf(&b, "<pr-title>%s</pr-title>\n", escapeAllTags(pr.Title))
	fmt.Fprintf(&b, "**Author:** %s\n", pr.Author)
	// Under intent review only the intent and testing sections of the body
	// reach the prompt (writeIntentSection); the rest is left out.
	intent := ExtractIntent(pr, cfg)
	if pr.Body != "" && intent == nil {
		fmt.Fprintf(&b, "<pr-body>\n%s\n</pr-body>\n", escapeAllTags(pr.Body))
	}
	b.WriteString("\n")
	writeIntentSection(&b, intent, false)

	// Context from config.
	if cfg != nil && cfg.Context != "" {
		fmt.Fprintf(&b, "## Additional Context\n%s\n\n", cfg.Context)
	}

	// Project documentation (CLAUDE.md files).
	writeProjectDocs(&b, projectDocs)

	// Review rules — filter to rules whose path scope matches at least one
	// PR file. Emitting irrelevant rules dilutes LLM attention and wastes
	// context (see `review.yml` rules scoped to paths not in this diff).
	writeRulesSection(&b, cfg, pr.Files)

	// Ignore patterns.
	if cfg != nil && len(cfg.Ignore) > 0 {
		b.WriteString("## Ignore Patterns\nDo NOT report findings for files matching these patterns:\n")
		for _, pat := range cfg.Ignore {
			fmt.Fprintf(&b, "- `%s`\n", pat)
		}
		b.WriteString("\n")
	}

	// Explicit allowlist of files in this diff.
	if len(pr.Files) > 0 {
		b.WriteString("## Files in This Diff\n")
		b.WriteString("The following files — and ONLY these files — are part of this diff. Every finding you report MUST reference one of these exact paths. Do NOT reference any file that is not in this list.\n\n")
		for _, f := range pr.Files {
			fmt.Fprintf(&b, "- `%s`\n", f)
		}
		b.WriteString("\n")
	}

	// Changed file contents for full context.
	writeFileContents(&b, pr.FileContents, pr.Files)

	// Diff.
	b.WriteString("## Diff\n")
	writeFencedBlock(&b, "diff", pr.Diff)
	b.WriteString("\n")

	writeOutputFormat(&b, pr.Number, startIndex, false)

	return b.String()
}

// ResolvedContext describes a finding that was resolved during triage, used to
// prevent the incremental review from re-raising the same or similar issues.
//
// Description and Suggestion carry the full narrative of the original finding so
// the incremental reviewer can recognize cascading implementations of the fix
// (e.g. test updates that drop assertions for code that was just removed).
// Rationale is the evaluator's one-sentence explanation of why the finding was
// resolved, which links the prior guidance to the current diff.
type ResolvedContext struct {
	Path        string
	Line        int
	Title       string
	Description string
	Suggestion  string
	Reason      string // "code_change", "dismissed", "acknowledged", "rebutted"
	Rationale   string
}

// BuildIncrementalPrompt reviews only new code, avoiding duplicate reports.
// startIndex is the number of existing findings so fix_ref numbering continues.
// resolved provides context about recently resolved findings to prevent ping-ponging.
// intent is the PR's intent under intent review, nil otherwise.
func BuildIncrementalPrompt(diff string, cfg *ReviewConfig, knownIssues []ReviewThread, prNumber int, startIndex int, fileContents map[string]string, files []string, resolved []ResolvedContext, projectDocs map[string]string, intent *PRIntent) string {
	var b strings.Builder

	b.WriteString("You are a code reviewer. Review ONLY the following incremental changes and report NEW findings.\n")
	b.WriteString("You will be given the full contents of changed files for context, along with the diff. Only report issues that are directly related to the changes in the diff — do not flag pre-existing issues in unchanged code. Do not report a finding if your analysis concludes that the code is correct and no action is needed — only report findings that require the author to make a change or consider a specific alternative.\n")
	b.WriteString("Also consider whether the changes could cause side effects in other files that depend on or interact with the modified code (e.g. callers, importers, shared state). If you identify a potential side effect, anchor your finding to the relevant line in the diff and describe the affected downstream code in the description.\n\n")

	// Explicit allowlist of files in this diff.
	if len(files) > 0 {
		b.WriteString("## Files in This Diff\n")
		b.WriteString("The following files — and ONLY these files — are part of this incremental diff. Every finding you report MUST reference one of these exact paths. Do NOT reference any file that is not in this list.\n\n")
		for _, f := range files {
			fmt.Fprintf(&b, "- `%s`\n", f)
		}
		b.WriteString("\n")
	}

	// Context from config.
	if cfg != nil && cfg.Context != "" {
		fmt.Fprintf(&b, "## Additional Context\n%s\n\n", cfg.Context)
	}

	// Project documentation (CLAUDE.md files).
	writeProjectDocs(&b, projectDocs)

	// Review rules — filter to rules whose path scope matches at least one
	// incremental-diff file, for the same reason as BuildPrompt.
	writeRulesSection(&b, cfg, files)

	// Ignore patterns.
	if cfg != nil && len(cfg.Ignore) > 0 {
		b.WriteString("## Ignore Patterns\nDo NOT report findings for files matching these patterns:\n")
		for _, pat := range cfg.Ignore {
			fmt.Fprintf(&b, "- `%s`\n", pat)
		}
		b.WriteString("\n")
	}

	writeIntentSection(&b, intent, true)

	writeKnownIssuesSection(&b, knownIssues)

	// Recently resolved issues — anti-ping-pong context.
	if len(resolved) > 0 {
		b.WriteString("## Recently Resolved Issues\n")
		b.WriteString("These findings from previous reviews were addressed in this push. The entries below include the original description, the suggestion you gave, and the evaluator's rationale for marking it resolved.\n\n")
		b.WriteString("**Ping-pong guard — READ CAREFULLY:**\n")
		b.WriteString("- Do NOT re-raise these findings or close variants of them.\n")
		b.WriteString("- If a change in the incremental diff appears to *implement* the suggestion of a resolved finding (for example: removing code the previous cycle asked you to remove, dropping fields that were flagged as redundant, deleting assertions for behavior that was intentionally removed), do NOT flag it — doing so contradicts your own prior guidance.\n")
		b.WriteString("- Cascading changes count: a resolved finding in a source file often requires matching edits in tests, callers, documentation, or cleanup of now-dead code. Treat those edits as part of the same fix even when they land in files or lines the original finding did not point at.\n")
		b.WriteString("- Only flag a new issue in the same area if it is genuinely distinct — and when you do, open your `description` by explaining why it is NOT the resolved finding resurfacing.\n\n")
		for _, r := range resolved {
			reasonLabel := r.Reason
			switch r.Reason {
			case "code_change":
				reasonLabel = "fixed by code change"
			case "dismissed":
				reasonLabel = "dismissed by author"
			case "acknowledged":
				reasonLabel = "acknowledged by author"
			case "rebutted":
				reasonLabel = "rebutted by author"
			}
			// All four narrative fields below originate from prior LLM output
			// (stored findings or embedded JSON in PR comments) and must be
			// treated as untrusted — an earlier cycle could have emitted text
			// containing XML-like tags or markdown headers that would otherwise
			// corrupt the structure of this prompt. Neutralize with
			// escapeAllTags, matching the handling of other untrusted strings.
			title := r.Title
			if title == "" {
				title = "(no title)"
			}
			fmt.Fprintf(&b, "### `%s:%d` — %s\n", r.Path, r.Line, escapeAllTags(title))
			fmt.Fprintf(&b, "**Status:** %s\n", reasonLabel)
			if r.Rationale != "" {
				fmt.Fprintf(&b, "**Evaluator rationale:** %s\n", escapeAllTags(r.Rationale))
			}
			if r.Description != "" {
				fmt.Fprintf(&b, "\n**Original description:**\n%s\n", escapeAllTags(r.Description))
			}
			if r.Suggestion != "" {
				fmt.Fprintf(&b, "\n**Suggestion you gave:**\n%s\n", escapeAllTags(r.Suggestion))
			}
			b.WriteString("\n")
		}
	}

	// Changed file contents for full context.
	writeFileContents(&b, fileContents, files)

	// Incremental diff.
	b.WriteString("## Incremental Diff\n")
	writeFencedBlock(&b, "diff", diff)
	b.WriteString("\n")

	writeOutputFormat(&b, prNumber, startIndex, true)

	return b.String()
}

// writeRulesSection renders the "## Review Rules" block, scoped to rules
// applicable to the given file set. Centralised so BuildPrompt and
// BuildIncrementalPrompt stay in lockstep on rule scoping and on the
// fallback message when no rules apply.
func writeRulesSection(b *strings.Builder, cfg *ReviewConfig, files []string) {
	var rules []Rule
	if cfg != nil {
		rules = FilterRules(cfg.Rules, files)
	}
	switch {
	case len(rules) > 0:
		b.WriteString("## Review Rules\n")
		b.WriteString("Apply the following rules when reviewing:\n\n")
		for _, rule := range rules {
			fmt.Fprintf(b, "- **%s** (severity: %s): %s\n", rule.ID, rule.Severity, rule.Description)
		}
		b.WriteString("\n")
	case cfg != nil && len(cfg.Rules) > 0:
		// Rules are configured, but none match the files in this diff.
		b.WriteString("## Review Rules\nNo rules from the project configuration apply to the files in this diff. Perform a general code review covering correctness, security, performance, and maintainability.\n\n")
	default:
		b.WriteString("## Review Rules\nNo specific rules are defined. Perform a general code review covering correctness, security, performance, and maintainability.\n\n")
	}
}

// writeProjectDocs adds a "Project Documentation" section to the prompt builder
// if any CLAUDE.md files are provided.
func writeProjectDocs(b *strings.Builder, docs map[string]string) {
	if len(docs) == 0 {
		return
	}
	b.WriteString("## Project Documentation\n")
	b.WriteString("The following project documentation describes conventions and standards for this codebase. Use these to inform your review — flag violations of these conventions when relevant.\n\n")
	for _, path := range slices.Sorted(maps.Keys(docs)) {
		safe := escapePromptTag(docs[path], "project-doc")
		fmt.Fprintf(b, "<project-doc path=%q>\n%s\n</project-doc>\n\n", path, safe)
	}
}

// writeFileContents adds a "Changed File Contents" section to the prompt builder.
func writeFileContents(b *strings.Builder, fileContents map[string]string, files []string) {
	if len(fileContents) == 0 {
		return
	}

	b.WriteString("## Changed File Contents\n")
	b.WriteString("Below are the full contents of changed files. Use these to understand surrounding code, types, imports, and control flow. Do NOT report findings on unchanged code — only flag issues directly related to changes in the diff.\n\n")

	for _, path := range files {
		content, ok := fileContents[path]
		if !ok {
			continue
		}
		safePath := strings.ReplaceAll(path, "`", "'")
		fmt.Fprintf(b, "### `%s`\n", safePath)
		var numbered strings.Builder
		lines := strings.Split(content, "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		for i, line := range lines {
			fmt.Fprintf(&numbered, "%d: %s\n", i+1, line)
		}
		writeFencedBlock(b, "", numbered.String())
		b.WriteString("\n")
	}
}

// writeKnownIssuesSection renders the still-open findings carried into the
// incremental review with enough context (title, severity, description) for
// the LLM to (a) avoid emitting duplicates with different wording and (b)
// recognize when the incremental diff invalidates an open finding's premise.
//
// The previous version of this section emitted only `path:line`, which left
// the LLM with no way to tell why the finding was open in the first place.
// That made it hard to relate new findings to existing ones, and impossible
// to flag "evidence that an open finding is now wrong."
//
// Untrusted body text is neutralised via escapeAllTags — the same treatment
// applied to the Recently Resolved Issues section.
func writeKnownIssuesSection(b *strings.Builder, knownIssues []ReviewThread) {
	if len(knownIssues) == 0 {
		return
	}
	b.WriteString("## Known Issues (Open)\n")
	b.WriteString("These findings from prior reviews are still open. Do NOT emit them again — including as variants with different wording. Where the author has replied (for example, that they checked and nothing needs to change), the question is settled: do not raise the same concern again in any form.\n\n")
	b.WriteString("**If the incremental diff provides new evidence that an open finding's premise is wrong** (e.g. a documentation update or refactor in the diff makes the original concern moot, an assumption no longer holds, or the relevant code path is now unreachable), do NOT silently re-emit the original finding. Instead, emit a NEW finding anchored to the relevant diff line whose `description` notes the conflict (e.g. \"Contradicts open finding at `path:line`: …\"). Don't fabricate evidence — only flag this when the incremental diff actually undermines the open finding.\n\n")
	for _, t := range knownIssues {
		f := FindingFromThread(t)
		title := f.Title
		if title == "" {
			title = "(no title)"
		}
		fmt.Fprintf(b, "### `%s:%d` — %s\n", t.Path, t.Line, escapeAllTags(title))
		if f.Severity != "" {
			fmt.Fprintf(b, "**Severity:** %s\n", f.Severity)
		}
		if f.Description != "" {
			fmt.Fprintf(b, "\n**Description:**\n%s\n", escapeAllTags(f.Description))
		}
		if reply := lastAuthorReply(t); reply != "" {
			fmt.Fprintf(b, "\n**Author's reply:**\n%s\n", escapeAllTags(reply))
		}
		b.WriteString("\n")
	}
}

// maxKnownIssueReply caps how much of an author's reply goes into the
// Known Issues section. The gist ("checked, no caller remains") comes first.
const maxKnownIssueReply = 600

// lastAuthorReply returns the latest reply on t that is not one of the bot's
// ack replies, cut to maxKnownIssueReply bytes, or "" when there is none.
func lastAuthorReply(t ReviewThread) string {
	for i := len(t.Replies) - 1; i >= 0; i-- {
		body := strings.TrimSpace(t.Replies[i].Body)
		if body == "" || isAckReply(body) || strings.Contains(body, rejectedReplyMarker) {
			continue
		}
		if len(body) > maxKnownIssueReply {
			body = strings.ToValidUTF8(body[:maxKnownIssueReply], "") + " …"
		}
		return body
	}
	return ""
}

// writeOutputFormat renders the "## Output Format" block shared by the full
// and incremental review prompts: the finding JSON schema, the emission rules,
// and an example. incremental only changes the closing instruction, which
// restricts the review to issues in the incremental diff.
func writeOutputFormat(b *strings.Builder, prNumber, startIndex int, incremental bool) {
	b.WriteString("## Output Format\n")
	b.WriteString("Return your findings as a JSON array inside a ```json code fence. Each finding must have these fields:\n\n")
	b.WriteString("- `id` (string): The rule ID that was violated, or a short kebab-case identifier for general findings.\n")
	b.WriteString("- `file` (string): The file path where the issue was found. **Must be one of the exact paths listed in \"Files in This Diff\" above.** If a file path does not appear in that list, do NOT reference it. If your finding relates to a file not in the diff (e.g. a downstream consequence), set `file` and `line` to the diff location that triggers the issue and mention the affected file in `description`.\n")
	b.WriteString("- `line` (int): The line number in the file. **Must be a line that was added or modified in the diff** (a `+` line in the diff hunk). Omit it only for a finding with `target` \"body\" (below). If your finding is about a side effect on a distant line, set `line` to the diff line that *causes* the issue and describe the affected location in `description`.\n")
	b.WriteString("- `severity` (string): One of \"critical\", \"bug\", \"warning\", \"suggestion\", or \"nitpick\".\n")
	b.WriteString("  - \"critical\": Security vulnerabilities, data loss, crashes.\n")
	b.WriteString("  - \"bug\": A logic error that causes incorrect runtime behavior for real inputs. Missing test coverage, unused parameters, typos in identifiers that happen to compile, or \"what if a future caller…\" concerns do NOT qualify — use \"suggestion\" or \"nitpick\" for those. If you cannot name the concrete input and the concrete wrong output, it is not a bug.\n")
	b.WriteString("  - \"warning\": Potential issues, performance problems, code smells.\n")
	b.WriteString("  - \"suggestion\": Better patterns, readability improvements.\n")
	b.WriteString("  - \"nitpick\": Minor style, naming, formatting.\n")
	b.WriteString("- `title` (string): A short title for the finding.\n")
	b.WriteString("- `description` (string): A concise explanation of the issue — 2-3 sentences max. State what is wrong and why it matters. Do not repeat the code or walk through the logic step by step.\n")
	b.WriteString("- `suggestion` (string, optional): A concise suggested fix — 1-2 sentences of prose, then a code block if helpful. Do not explain what the code block does. For suggestions about broader patterns or improvements beyond the current PR scope, recommend opening a separate PR — do not imply they should fix it here.\n")
	first := startIndex + 1
	prefix := fixRefPrefix(prNumber)
	fmt.Fprintf(b, "- `fix_ref` (string): A reference ID in the format `%s-<index>` where index starts at %d (e.g. `%s-%d`, `%s-%d`).\n", prefix, first, prefix, first, prefix, first+1)
	b.WriteString("- `actionable` (boolean): Set to `false` if your analysis concludes the code is correct and no change is needed. Set to `true` if the finding requires the author to act. **Prefer returning an empty array over emitting findings with `actionable: false`.**\n")
	b.WriteString("- `needs_verification` (boolean, optional): Set to `true` when the finding is an open question you could not settle — its validity depends on code, callers, configuration, or behavior that is not in the diff, file contents, or project docs above (e.g. \"is anything else still calling the removed helper?\", \"does the dispatcher pass this argument through?\"). These are not posted as review threads and do not block the PR; they are listed as open questions in the review summary. Omit the field when the diff and files above are enough to confirm the issue. Never title a finding \"Verify …\" without setting this flag.\n")
	b.WriteString("- `target` (string, optional): Set to `\"body\"` when the problem is in the pull request description itself and editing the description is the fix — a placeholder left in, a claim about testing or results that nothing backs, a section that misstates what the PR does. Still set `file` to a file in the diff (the one the description's claim is about, or any) and omit `line`: the finding is posted on that file but judged against the description. Omit `target` when the code is what needs to change.\n")
	b.WriteString("\n**IMPORTANT — JSON escaping:** When your description or suggestion references code containing backslash sequences (e.g. `\\n`, `\\t`, `\\\"`), you MUST double-escape the backslash in the JSON string value. For example, to mention `fmt.Print(\"\\n\")` in a JSON string, write `fmt.Print(\"\\\\n\")`. A single `\\n` in JSON is a newline character, not the literal text `\\n`.\n")
	b.WriteString("\n**Do not include findings where your conclusion is that the code is correct or no action is needed.** If you evaluate something and determine it is fine, omit it entirely rather than reporting it. Specifically: if you begin analyzing a potential issue but then realize the code handles it correctly, do NOT emit a finding that walks through the concern and then concludes \"this is actually fine\" or \"no bug here\" — simply drop it. Every finding you emit must represent a real, actionable problem.\n")
	b.WriteString("\n**Check against project documentation before emitting.** The \"Project Documentation\" section above defines conventions for this codebase (e.g. \"don't add error handling for scenarios that can't happen\", \"keep the core engine agnostic\"). Before emitting a finding, verify it does not contradict those conventions. If your suggested fix would violate a project-doc rule, drop the finding — the author has already made that tradeoff deliberately.\n")
	b.WriteString("\n**Label uncertainty.** If your finding's validity depends on something you cannot confirm from the diff, file contents, and project docs above — a third-party API, webhook payload shape, framework internal, or code and callers not shown — you MUST (a) cap severity at \"suggestion\", (b) state the assumption in `description` (e.g. \"Assumes `github.event.pull_request.number` is unset on `pull_request_review_comment` events — verify against GitHub's webhook docs before acting.\"), and (c) set `needs_verification: true`. A finding that asserts unverified behavior as fact is a false-positive risk. If the diff and files above already show the problem, it is not uncertain — report it as a regular finding without the flag.\n")
	b.WriteString("\n**CRITICAL: Do NOT invent or hallucinate file paths, function names, or code that does not appear in the diff or the provided file contents. If a file or function is not shown above, do not reference it.**\n")
	if incremental {
		b.WriteString("\nOnly report NEW issues found in the incremental diff. If there are no new findings, return an empty array: `[]`.\n")
	} else {
		b.WriteString("\nIf there are no findings, return an empty array: `[]`.\n")
	}
	b.WriteString("\nExample:\n```json\n[\n  {\n    \"id\": \"rule-id\",\n    \"file\": \"src/main.go\",\n    \"line\": 42,\n    \"severity\": \"warning\",\n    \"title\": \"Short title\",\n    \"description\": \"The value is used after the error check, so a non-nil error silently proceeds with stale data.\",\n    \"suggestion\": \"Return early on error.\\n\\n```go\\nif err != nil {\\n    return err\\n}\\n```\",\n")
	fmt.Fprintf(b, "    \"fix_ref\": \"%s-%d\",\n    \"actionable\": true\n  }\n]\n```\n", prefix, first)
}

// fixRefPrefix is the prefix of a finding's fix_ref: the PR number, or
// "local" for a review without a PR.
func fixRefPrefix(prNumber int) string {
	if prNumber == 0 {
		return "local"
	}
	return fmt.Sprintf("%d", prNumber)
}

// withPassNote adds to a review prompt the section that tells the model it
// sees pass n of total of a change too large for one prompt, and names the
// change's other files (up to maxPassNoteFiles) so it can still reason about
// cross-file effects. The section goes before "## Output Format". Only a
// plan of two or more passes adds it (planPasses).
func withPassNote(prompt string, n, total int, others []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Review Pass %d of %d\n", n, total)
	fmt.Fprintf(&b, "This change is too large for one review, so it is reviewed in %d passes. This pass shows only the files listed in \"Files in This Diff\"; the other passes review the rest. Report findings only on the files of this pass. ", total)
	b.WriteString("If a change here affects one of the change's other files, anchor the finding on the line here and name the other file in the description.\n\n")
	if len(others) > 0 {
		b.WriteString("Other files in this change (reviewed in other passes):\n")
		for i, f := range others {
			if i == maxPassNoteFiles {
				fmt.Fprintf(&b, "- … and %d more\n", len(others)-maxPassNoteFiles)
				break
			}
			fmt.Fprintf(&b, "- `%s`\n", strings.ReplaceAll(f, "`", "'"))
		}
		b.WriteString("\n")
	}
	const marker = "## Output Format\n"
	i := strings.LastIndex(prompt, marker)
	if i < 0 {
		return prompt + "\n" + b.String()
	}
	return prompt[:i] + b.String() + prompt[i:]
}

// fenceRetryInstruction is appended to the review prompt when the model's
// answer had no ```json code fence, for the one retry Run makes.
const fenceRetryInstruction = "\n\n---\n\n**Your previous answer to this review had no ```json code fence, so it could not be read.** " +
	"Answer again with your findings as a JSON array inside a single ```json code fence, in the format described above. " +
	"If there are no findings, the fence holds an empty array: `[]`. Do not answer in prose alone.\n"

// WithFenceRetry returns the review prompt with the instruction for the
// retry after an answer that had no ```json code fence.
func WithFenceRetry(prompt string) string {
	return prompt + fenceRetryInstruction
}
