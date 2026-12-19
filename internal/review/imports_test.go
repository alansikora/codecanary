package review

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandImports(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, outside, "secret.md", "OUTSIDE-SECRET")

	tests := []struct {
		name    string
		files   map[string]string
		doc     string // path of the importing doc
		content string
		want    string
	}{
		{
			name:    "relative to root doc",
			files:   map[string]string{"AGENTS.md": "agent rules\n"},
			doc:     "CLAUDE.md",
			content: "@AGENTS.md",
			want:    "@AGENTS.md\n--- imported from AGENTS.md ---\nagent rules\n--- end AGENTS.md ---\n",
		},
		{
			name:    "relative to the importing file's directory",
			files:   map[string]string{"sub/a.md": "see @b.md\n", "sub/b.md": "B\n"},
			doc:     "CLAUDE.md",
			content: "@sub/a.md\n",
			want:    "@sub/a.md\n--- imported from sub/a.md ---\nsee @b.md\n--- imported from sub/b.md ---\nB\n--- end sub/b.md ---\n--- end sub/a.md ---\n",
		},
		{
			name:    "parent directory inside the repo",
			files:   map[string]string{"AGENTS.md": "A\n"},
			doc:     "pkg/CLAUDE.md",
			content: "@../AGENTS.md\n",
			want:    "@../AGENTS.md\n--- imported from AGENTS.md ---\nA\n--- end AGENTS.md ---\n",
		},
		{
			name:    "token after text, trailing punctuation dropped",
			files:   map[string]string{"AGENTS.md": "A\n"},
			doc:     "CLAUDE.md",
			content: "Rules are in @AGENTS.md.\nmore\n",
			want:    "Rules are in @AGENTS.md.\n--- imported from AGENTS.md ---\nA\n--- end AGENTS.md ---\nmore\n",
		},
		{
			name:    "cycle is ignored",
			files:   map[string]string{"a.md": "A @CLAUDE.md @b.md\n", "b.md": "B @a.md\n"},
			doc:     "CLAUDE.md",
			content: "@a.md\n",
			want:    "@a.md\n--- imported from a.md ---\nA @CLAUDE.md @b.md\n--- imported from b.md ---\nB @a.md\n--- end b.md ---\n--- end a.md ---\n",
		},
		{
			name:    "fenced code is not an import",
			files:   map[string]string{"AGENTS.md": "A\n"},
			doc:     "CLAUDE.md",
			content: "```\n@AGENTS.md\n```\n~~~sh\n@AGENTS.md\n~~~\n",
			want:    "```\n@AGENTS.md\n```\n~~~sh\n@AGENTS.md\n~~~\n",
		},
		{
			name:    "four-backtick fence wrapping a three-backtick block",
			files:   map[string]string{"AGENTS.md": "A\n"},
			doc:     "CLAUDE.md",
			content: "````md\n```\n@AGENTS.md\n```\n@AGENTS.md\n````\n",
			want:    "````md\n```\n@AGENTS.md\n```\n@AGENTS.md\n````\n",
		},
		{
			name:    "a fence with an info string does not close an open fence",
			files:   map[string]string{"AGENTS.md": "A\n"},
			doc:     "CLAUDE.md",
			content: "```\n```sh\n@AGENTS.md\n```\n",
			want:    "```\n```sh\n@AGENTS.md\n```\n",
		},
		{
			name:    "tilde fence containing a backtick fence",
			files:   map[string]string{"AGENTS.md": "A\n"},
			doc:     "CLAUDE.md",
			content: "~~~\n```\n@AGENTS.md\n```\n@AGENTS.md\n~~~\n",
			want:    "~~~\n```\n@AGENTS.md\n```\n@AGENTS.md\n~~~\n",
		},
		{
			name:    "unclosed fence runs to the end of the document",
			files:   map[string]string{"AGENTS.md": "A\n"},
			doc:     "CLAUDE.md",
			content: "```\n@AGENTS.md\n\n@AGENTS.md\n",
			want:    "```\n@AGENTS.md\n\n@AGENTS.md\n",
		},
		{
			name:    "import after a closed longer fence is expanded",
			files:   map[string]string{"AGENTS.md": "A\n"},
			doc:     "CLAUDE.md",
			content: "````\n@AGENTS.md\n`````\n@AGENTS.md\n",
			want:    "````\n@AGENTS.md\n`````\n@AGENTS.md\n--- imported from AGENTS.md ---\nA\n--- end AGENTS.md ---\n",
		},
		{
			name:    "inline code is not an import",
			files:   map[string]string{"AGENTS.md": "A\n"},
			doc:     "CLAUDE.md",
			content: "use `@AGENTS.md` to import\n",
			want:    "use `@AGENTS.md` to import\n",
		},
		{
			name:    "missing, mention, email, home, absolute and escaping stay literal",
			files:   map[string]string{},
			doc:     "CLAUDE.md",
			content: "@nothing.md @username me@example.com @~/x.md @/etc/passwd @../../x.md\n",
			want:    "@nothing.md @username me@example.com @~/x.md @/etc/passwd @../../x.md\n",
		},
		{
			name:    "directory and .git are not imports",
			files:   map[string]string{"d/x.md": "X", ".git/config": "TOKEN"},
			doc:     "CLAUDE.md",
			content: "@d @.git/config\n",
			want:    "@d @.git/config\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for p, c := range tt.files {
				writeFile(t, root, p, c)
			}
			if got := expandImports(root, tt.doc, tt.content, maxDocBytes); got != tt.want {
				t.Errorf("got:\n%q\nwant:\n%q", got, tt.want)
			}
		})
	}

	t.Run("symlink leaving the repository is not followed", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(root, "link.md")); err != nil {
			t.Skip("symlinks unavailable")
		}
		content := "@link.md\n"
		got := expandImports(root, "CLAUDE.md", content, maxDocBytes)
		if got != content {
			t.Errorf("got %q, want the literal text", got)
		}
	})

	t.Run("symlink inside the repository is followed", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "real.md", "REAL\n")
		if err := os.Symlink("real.md", filepath.Join(root, "link.md")); err != nil {
			t.Skip("symlinks unavailable")
		}
		got := expandImports(root, "CLAUDE.md", "@link.md\n", maxDocBytes)
		if !strings.Contains(got, "REAL") {
			t.Errorf("got %q, want the linked content", got)
		}
	})

	t.Run("depth is capped at five hops", func(t *testing.T) {
		root := t.TempDir()
		for i := 1; i <= 7; i++ {
			writeFile(t, root, "n"+string(rune('0'+i))+".md", "L"+string(rune('0'+i))+" @n"+string(rune('0'+i+1))+".md\n")
		}
		got := expandImports(root, "CLAUDE.md", "@n1.md\n", maxDocBytes)
		for i := 1; i <= 5; i++ {
			if !strings.Contains(got, "L"+string(rune('0'+i))+" ") {
				t.Errorf("hop %d missing:\n%s", i, got)
			}
		}
		if strings.Contains(got, "L6 ") {
			t.Errorf("hop 6 must not be followed:\n%s", got)
		}
	})

	t.Run("size cap stops the expansion", func(t *testing.T) {
		root := t.TempDir()
		big := strings.Repeat("x", 100) + "\n"
		writeFile(t, root, "a.md", big)
		writeFile(t, root, "b.md", "SECOND\n")
		got := expandImports(root, "CLAUDE.md", "@a.md\n@b.md\n", 50)
		if strings.Contains(got, "SECOND") {
			t.Errorf("import past the limit was expanded:\n%s", got)
		}
	})
}

func TestReadProjectDocs_ImportsOffIsUnchanged(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "CLAUDE.md", "@AGENTS.md")
	writeFile(t, root, "AGENTS.md", "AGENTS-MARKER")
	got := readProjectDocsFrom(root, nil, false)
	if len(got) != 1 || got["CLAUDE.md"] != "@AGENTS.md" {
		t.Errorf("got %v, want the literal doc only", got)
	}
}

func TestReadProjectDocs_ImportsCappedAfterExpansion(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "CLAUDE.md", "@AGENTS.md")
	writeFile(t, root, "AGENTS.md", strings.Repeat("y", 2*maxDocBytes))
	got := readProjectDocsFrom(root, nil, true)["CLAUDE.md"]
	if !strings.HasSuffix(got, "\n... (truncated)") || len(got) > maxDocBytes+len("\n... (truncated)") {
		t.Errorf("expanded doc not capped: %d bytes", len(got))
	}
}

func TestReadClaudeRules_FollowsImports(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, ".claude/rules/r.md", "---\ndescription: d\n---\n@docs/x.md\n")
	writeFile(t, root, ".claude/rules/docs/x.md", "X-MARKER\n")
	writeFile(t, root, "docs/x.md", "ROOT-X\n")
	if got := readClaudeRulesFrom(root, nil, false)[".claude/rules/r.md"]; strings.Contains(got, "MARKER") {
		t.Errorf("imports followed while off: %q", got)
	}
	got := readClaudeRulesFrom(root, nil, true)[".claude/rules/r.md"]
	if !strings.Contains(got, "X-MARKER") || strings.Contains(got, "ROOT-X") {
		t.Errorf("got %q, want import resolved from the rule's directory", got)
	}
}

func TestLocalLoadRulesFollowsImports(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "CLAUDE.md", "@AGENTS.md")
	writeFile(t, root, "AGENTS.md", "AGENTS-MARKER-QQQ")
	writeFile(t, root, ".codecanary/config.yml", "provider: claude\nreview_model: sonnet\ntriage_model: haiku\n")
	t.Chdir(root)

	rules, err := (&LocalPlatform{}).LoadRules(&PRData{}, filepath.Join(root, ".codecanary", "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !rules.FollowImports {
		t.Fatal("local rules must follow imports")
	}
	rc, err := prepareReview(&PRData{}, rules, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rc.ProjectDocs["CLAUDE.md"], "AGENTS-MARKER-QQQ") {
		t.Errorf("import not in project docs: %q", rc.ProjectDocs["CLAUDE.md"])
	}

	// The GitHub-mode rule source never asks for it.
	if (&RuleSources{}).FollowImports {
		t.Error("zero RuleSources must not follow imports")
	}
}
