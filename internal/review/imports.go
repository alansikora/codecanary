package review

import (
	"bytes"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Memory imports. Claude Code lets a CLAUDE.md pull in other files with
// `@path` tokens (the common case is a CLAUDE.md that only says
// `@AGENTS.md`). When a rule source asks for it (RuleSources.FollowImports),
// the project-doc and Claude-rule readers expand those tokens here.
//
// Placement: the import token stays where it is, and the imported text is
// inserted right after the line that holds it, between marker lines that name
// the file ("--- imported from <path> ---" ... "--- end <path> ---"). The
// model sees where each piece came from, and the order follows the order of
// the imports in the document, so the result is deterministic.

// maxImportDepth is how many hops of imports are followed (Claude Code's own limit).
const maxImportDepth = 5

// importTokenRe matches `@path` at the start of a line or after whitespace.
var importTokenRe = regexp.MustCompile(`(^|\s)@(\S+)`)

// expandImports returns content (the text of the repository file docPath)
// with its imports followed. All reads go through readRepoFile under root, so
// a link leaving the repository is never followed. An `@token` that is not an
// existing regular file inside the repository stays as literal text. Each
// file is inserted at most once per document, which also ends cycles. The
// expansion stops growing once it reaches limit bytes; the caller's own size
// cap then applies to the result.
func expandImports(root, docPath, content string, limit int) string {
	seen := map[string]bool{path.Clean(filepath.ToSlash(docPath)): true}
	return expandImportsAt(root, path.Clean(filepath.ToSlash(docPath)), content, limit, 0, seen)
}

func expandImportsAt(root, docPath, content string, limit, depth int, seen map[string]bool) string {
	if depth >= maxImportDepth || !strings.Contains(content, "@") {
		return content
	}
	var out strings.Builder
	var fence fenceState
	for _, line := range strings.SplitAfter(content, "\n") {
		out.WriteString(line)
		if fence.update(line) {
			continue
		}
		if fence.open || out.Len() >= limit {
			continue
		}
		for _, m := range importTokenRe.FindAllStringSubmatch(maskInlineCode(line), -1) {
			rel, data, ok := resolveImport(root, docPath, m[2])
			if !ok || seen[rel] {
				continue
			}
			seen[rel] = true
			if !strings.HasSuffix(out.String(), "\n") {
				out.WriteString("\n")
			}
			out.WriteString("--- imported from " + rel + " ---\n")
			body := expandImportsAt(root, rel, string(data), limit, depth+1, seen)
			out.WriteString(body)
			if !strings.HasSuffix(body, "\n") {
				out.WriteString("\n")
			}
			out.WriteString("--- end " + rel + " ---\n")
			if out.Len() >= limit {
				break
			}
		}
	}
	return out.String()
}

// fenceState tracks a CommonMark fenced code block across lines: the opening
// fence's character and run length decide which line closes it.
type fenceState struct {
	open bool
	char byte
	size int
}

// update feeds one line and reports whether it is a fence line (an opening or
// closing fence), which is never scanned for imports. A fence is a run of at
// least three backticks or tildes after at most three spaces of indent. The
// info string of a backtick fence cannot contain a backtick. A fence closes
// only on a run of the same character, at least as long as the opening run,
// followed by nothing but whitespace. An unclosed fence runs to the end of the
// document.
func (f *fenceState) update(line string) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || trimmed == "" || (trimmed[0] != '`' && trimmed[0] != '~') {
		return false
	}
	c := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == c {
		n++
	}
	if n < 3 {
		return false
	}
	rest := trimmed[n:]
	if f.open {
		if c != f.char || n < f.size || strings.TrimSpace(rest) != "" {
			return false
		}
		f.open = false
		return true
	}
	if c == '`' && strings.Contains(rest, "`") {
		return false
	}
	f.open, f.char, f.size = true, c, n
	return true
}

// maskInlineCode blanks out `code spans` so an @ inside one is not an import.
func maskInlineCode(line string) string {
	if !strings.Contains(line, "`") {
		return line
	}
	b := []byte(line)
	for i := 0; i < len(b); i++ {
		if b[i] != '`' {
			continue
		}
		j := bytes.IndexByte(b[i+1:], '`')
		if j < 0 {
			break
		}
		for k := i; k <= i+1+j; k++ {
			b[k] = ' '
		}
		i += 1 + j
	}
	return string(b)
}

// resolveImport turns an `@token` found in docPath into the repository path
// and content of the file it names. ok is false when the token is not an
// import: not a relative path, leaves the repository, points into .git, is
// not a regular file, is binary, or cannot be read through readRepoFile.
// Trailing sentence punctuation is tried off if the bare token is not a file.
func resolveImport(root, docPath, token string) (rel string, data []byte, ok bool) {
	for {
		if rel, data, ok = readImport(root, docPath, token); ok {
			return rel, data, true
		}
		trimmed := strings.TrimRight(token, ".,;:!?)]}\"'")
		if trimmed == token || trimmed == "" {
			return "", nil, false
		}
		token = trimmed
	}
}

// isRegularRepoFile reports whether root/rel is a regular file (after following
// links; readRepoFile still decides whether the link may be followed).
func isRegularRepoFile(root, rel string) bool {
	st, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil && st.Mode().IsRegular()
}

func readImport(root, docPath, token string) (string, []byte, bool) {
	if strings.HasPrefix(token, "~") || strings.HasPrefix(token, "/") || filepath.IsAbs(token) ||
		strings.ContainsAny(token, "\\\x00") || strings.Contains(token, "://") {
		return "", nil, false
	}
	rel := path.Join(path.Dir(docPath), token)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || rel == ".git" || strings.HasPrefix(rel, ".git/") {
		return "", nil, false
	}
	if !isRegularRepoFile(root, rel) {
		return "", nil, false
	}
	data, err := readRepoFile(root, filepath.FromSlash(rel))
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return "", nil, false
	}
	return rel, data, true
}
