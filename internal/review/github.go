package review

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// runGH runs a gh command and returns stdout; on failure, the returned error
// includes gh's stderr so upstream API messages surface in logs instead of just
// "exit status 1".
func runGH(label string, args ...string) ([]byte, error) {
	cmd := exec.Command("gh", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return nil, fmt.Errorf("%s: %w", label, err)
		}
		return nil, fmt.Errorf("%s: %s: %w", label, msg, err)
	}
	return out, nil
}

// parseRepoSlug splits a "owner/name" repository slug into its two parts.
func parseRepoSlug(repo string) (owner, name string, err error) {
	parts := strings.SplitN(repo, "/", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid repo format %q, expected owner/name", repo)
	}
	return parts[0], parts[1], nil
}

// MaxFindingProximity is the maximum number of lines a finding may be from the
// nearest added line in the PR diff. Findings beyond this distance are dropped
// (anchorFinding, used by both validation and PostReview). This enforces review
// scope — keeping findings anchored to the PR's actual changes — and catches
// hallucinated line numbers.
const MaxFindingProximity = 20

// HTML comment markers for embedding and detecting review data.
// Dual prefixes support both current (codecanary) and legacy (clanopy) markers.
var reviewMarkerPrefixes = []string{"<!-- codecanary:review ", "<!-- clanopy:review "}

const (
	// markerPrefix starts every CodeCanary HTML marker.
	markerPrefix        = "<!-- codecanary:"
	reviewMarkerSuffix  = " -->"
	findingMarkerPrefix = markerPrefix + "finding "
	ackMarkerPrefix     = markerPrefix + "ack:"
	// rejectedReplyMarker marks the bot's answer to an author reply triage
	// did not accept (resolve_accepted_replies).
	rejectedReplyMarker = markerPrefix + "reply-rejected" + reviewMarkerSuffix
	// fixedMarker marks the bot's reply on a thread a review judged fixed by
	// a code change but could not resolve itself (the action's review token
	// cannot). Later runs read it and resolve the thread without judging it
	// again; see TriagePreviouslyFixed.
	fixedMarker     = markerPrefix + "fixed" + reviewMarkerSuffix
	legacyAckPrefix = "<!-- clanopy:ack:"
)

// PRData holds PR metadata and diff.
type PRData struct {
	Number       int
	Title        string
	Body         string
	Author       string
	BaseBranch   string
	HeadBranch   string
	BaseSHA      string   // base branch tip the PR targets (GitHub mode)
	HeadSHA      string   // PR head commit (GitHub mode)
	Labels       []string // PR labels (GitHub mode)
	Diff         string
	FullDiff     string // unfiltered diff for finding validation (set by prepareReview)
	Files        []string
	FileContents map[string]string // path -> full file content

	// Local mode only (empty for a PR): TreeSHA is the git tree of the
	// working tree that was reviewed (see WorkingTreeSnapshot) and
	// MergeBaseSHA the commit it was diffed against.
	TreeSHA      string
	MergeBaseSHA string
	// LocalIntent is the intent a local review's caller passed (nil: none),
	// playing the role of the PR body for intent review. Body stays empty
	// locally, so nothing else that reads the description is affected.
	LocalIntent *string
}

// ValidationDiff returns the unfiltered diff for finding validation. When
// files were skipped during prepareReview, FullDiff holds the original diff
// while Diff is filtered for the LLM prompt.
func (pr *PRData) ValidationDiff() string {
	if pr.FullDiff != "" {
		return pr.FullDiff
	}
	return pr.Diff
}

// ghPRView is the JSON shape returned by gh pr view.
type ghPRView struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	Author struct {
		Login string `json:"login"`
	} `json:"author"`
	BaseRefName string `json:"baseRefName"`
	HeadRefName string `json:"headRefName"`
	BaseRefOid  string `json:"baseRefOid"`
	HeadRefOid  string `json:"headRefOid"`
	Labels      []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// FetchPR gets PR metadata and diff using the gh CLI.
func FetchPR(repo string, number int) (*PRData, error) {
	numStr := fmt.Sprintf("%d", number)

	// Fetch PR metadata as JSON.
	viewOut, err := runGH("gh pr view", "pr", "view", numStr,
		"--repo", repo,
		"--json", "title,body,author,baseRefName,headRefName,baseRefOid,headRefOid,labels",
	)
	if err != nil {
		return nil, err
	}

	var view ghPRView
	if err := json.Unmarshal(viewOut, &view); err != nil {
		return nil, fmt.Errorf("parsing gh pr view output: %w", err)
	}

	// Fetch the full changed-file list. gh pr view --json files stops at
	// 100 files; the paginated files API returns up to 3000.
	filesOut, err := runGH("gh api pulls files", "api", "--paginate",
		fmt.Sprintf("repos/%s/pulls/%d/files?per_page=100", repo, number),
		"--jq", ".[].filename",
	)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(string(filesOut), "\n") {
		if f := strings.TrimSpace(line); f != "" {
			files = append(files, f)
		}
	}

	// Fetch the diff. This hits GitHub's pull request diff API
	// (GET /repos/{owner}/{repo}/pulls/{n} with Accept: application/vnd.github.v3.diff).
	diffOut, err := runGH("gh pr diff", "pr", "diff", numStr, "--repo", repo)
	if err != nil {
		if isDiffTooLarge(err) {
			return nil, &DiffTooLargeError{Files: len(files), Err: err}
		}
		return nil, fmt.Errorf("%w (GitHub pull request diff API; if this looks like a transient 5xx/timeout, retrying the job may help)", err)
	}

	labels := make([]string, len(view.Labels))
	for i, l := range view.Labels {
		labels[i] = l.Name
	}

	return &PRData{
		Number:     number,
		Title:      view.Title,
		Body:       view.Body,
		Author:     view.Author.Login,
		BaseBranch: view.BaseRefName,
		HeadBranch: view.HeadRefName,
		BaseSHA:    view.BaseRefOid,
		HeadSHA:    view.HeadRefOid,
		Labels:     labels,
		Diff:       string(diffOut),
		Files:      files,
	}, nil
}

// githubDiffMaxFiles is the file limit of GitHub's pull request diff API.
const githubDiffMaxFiles = 300

// DiffTooLargeError reports a PR whose diff GitHub refuses to serve
// (over 300 files or roughly 20,000 lines), so the PR cannot be reviewed.
type DiffTooLargeError struct {
	Files int
	Err   error
}

func (e *DiffTooLargeError) Error() string {
	return fmt.Sprintf("PR is too large to review: it changes %d files, and GitHub's diff API serves at most %d files or about 20,000 lines; split it into smaller PRs (%v)",
		e.Files, githubDiffMaxFiles, e.Err)
}

func (e *DiffTooLargeError) Unwrap() error { return e.Err }

// isDiffTooLarge reports whether a gh pr diff error is GitHub's 406
// "diff exceeded the maximum number of files/lines" response.
func isDiffTooLarge(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "HTTP 406") || strings.Contains(msg, "exceeded the maximum")
}

// PostComment posts a review comment on a PR.
func PostComment(repo string, number int, body string) error {
	numStr := fmt.Sprintf("%d", number)
	cmd := exec.Command("gh", "pr", "comment", numStr,
		"--repo", repo,
		"--body", body,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh pr comment: %w\n%s", err, string(out))
	}
	return nil
}

// reviewPayload is the JSON structure for the GitHub PR review API.
type reviewPayload struct {
	Event    string          `json:"event"`
	Body     string          `json:"body"`
	Comments []reviewComment `json:"comments"`
	CommitID string          `json:"commit_id,omitempty"`
}

// reviewComment is a single inline comment in a PR review.
type reviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Body string `json:"body"`
}

// countDiffLines counts the number of added and removed lines in a unified diff.
func countDiffLines(diff string) (added, removed int) {
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			added++
		} else if strings.HasPrefix(line, "-") {
			removed++
		}
	}
	return
}

// diffLineMap maps each file to its sorted list of valid line numbers from the diff.
type diffLineMap map[string][]int

// parseDiffLines extracts valid line numbers per file from a unified diff.
func parseDiffLines(diff string) diffLineMap {
	valid := make(diffLineMap)
	var currentFile string
	var lineNum int

	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++ b/") {
			currentFile = line[6:]
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			// Parse hunk header: @@ -old,count +new,count @@
			if idx := strings.Index(line, "+"); idx >= 0 {
				rest := line[idx+1:]
				if comma := strings.IndexAny(rest, ", "); comma >= 0 {
					rest = rest[:comma]
				}
				_, _ = fmt.Sscanf(rest, "%d", &lineNum)
			}
			continue
		}
		if currentFile == "" || lineNum == 0 {
			continue
		}
		if strings.HasPrefix(line, "-") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			valid[currentFile] = append(valid[currentFile], lineNum)
			lineNum++
			continue
		}
		if strings.HasPrefix(line, " ") {
			lineNum++
			continue
		}
	}
	return valid
}

// nearestLine returns the closest valid diff line for a file:line pair.
// Returns the line itself if valid, the nearest valid line in that file,
// or 0 if the file is not in the diff at all.
func (d diffLineMap) nearestLine(file string, line int) int {
	lines, ok := d[file]
	if !ok || len(lines) == 0 {
		return 0
	}
	best := lines[0]
	bestDist := abs(line - best)
	for _, l := range lines[1:] {
		dist := abs(line - l)
		if dist < bestDist {
			best = l
			bestDist = dist
		}
	}
	return best
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// fileComment is a file-level PR review comment, for POST
// /repos/{owner}/{repo}/pulls/{n}/comments with subject_type "file". The
// create-review endpoint's comments[] has no subject_type, so these are
// posted one by one after the review.
type fileComment struct {
	Body        string `json:"body"`
	CommitID    string `json:"commit_id"`
	Path        string `json:"path"`
	SubjectType string `json:"subject_type"`
}

// buildReviewPosts builds the review payload (body plus inline comments) and
// the file-level comments for a review, without touching the network. Every
// finding goes where anchorFinding puts it — against the same files and diff
// validateFindings used — so each one gets a thread carrying its finding
// marker. Findings anchorFinding would drop are left out; validation has
// already removed them.
func buildReviewPosts(result *ReviewResult, prFiles []string, diff, commitSHA, notes string, summary ReviewSummary) (reviewPayload, []fileComment) {
	sortFindings(result.Findings)

	files := fileSet(prFiles)
	validLines := parseDiffLines(diff)

	comments := make([]reviewComment, 0)
	var fileComments []fileComment
	for _, f := range result.Findings {
		a := anchorFinding(f, files, validLines)
		switch a.Kind {
		case anchorLine:
			comments = append(comments, reviewComment{
				Path: f.File,
				Line: a.Line,
				Body: FormatFindingComment(&f),
			})
		case anchorFile:
			fileComments = append(fileComments, fileComment{
				Body:        FormatFindingComment(&f),
				CommitID:    commitSHA,
				Path:        f.File,
				SubjectType: "file",
			})
		}
	}

	body := withSummary(FormatReviewBody(result, len(comments)+len(fileComments) > 0)+notes, summary)
	return reviewPayload{
		Event:    "COMMENT",
		Body:     body,
		Comments: comments,
		CommitID: commitSHA,
	}, fileComments
}

// PostReview posts a PR review using the GitHub API. Findings anchored to an
// added line become inline comments in the review; findings in PR files with
// no line to anchor to become file-level comments posted right after it. The
// summary block is appended to the body so the status dashboard appears on
// every CodeCanary top-level review.
func PostReview(repo string, prNumber int, result *ReviewResult, prFiles []string, diff string, commitSHA, notes string, summary ReviewSummary) error {
	payload, fileComments := buildReviewPosts(result, prFiles, diff, commitSHA, notes, summary)

	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling review payload: %w", err)
	}

	owner, name, err := parseRepoSlug(repo)
	if err != nil {
		return err
	}

	// No fallback — if this fails, the apiError carries stderr and response
	// body so the caller surfaces full diagnostics for debugging.
	apiPath := fmt.Sprintf("repos/%s/%s/pulls/%d/reviews", owner, name, prNumber)
	if _, err := ghAPIPOST(apiPath, payloadJSON); err != nil {
		return err
	}

	// A failed file-level comment would leave a finding counted as new with
	// no thread, so it fails the run rather than being skipped silently.
	commentsPath := fmt.Sprintf("repos/%s/%s/pulls/%d/comments", owner, name, prNumber)
	var failed []string
	for _, c := range fileComments {
		cJSON, err := json.Marshal(c)
		if err != nil {
			return fmt.Errorf("marshaling file comment payload: %w", err)
		}
		if _, err := ghAPIPOST(commentsPath, cJSON); err != nil {
			fmt.Fprintf(os.Stderr, "Error: could not post file-level comment on %s: %v\n", c.Path, err)
			failed = append(failed, c.Path)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("posting %d file-level comment(s) failed: %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}

// PostReviewCommitStatus POSTs a commit status on the given SHA summarising
// the review outcome. state is "success" when all findings are resolved or
// handled by the author, "failure" otherwise. Description is shown on the
// PR checks list, so keep it short and human-readable. Errors are returned
// so the caller can log them — a failed status post should not abort the
// larger Publish flow, since the review itself has already been posted.
// statusContext names the status (status_context, see
// ReviewConfig.EffectiveStatusContext); "" means DefaultStatusContext.
func PostReviewCommitStatus(repo, statusContext, sha, state, description string) error {
	if sha == "" {
		return fmt.Errorf("commit status requires a SHA")
	}
	owner, name, err := parseRepoSlug(repo)
	if err != nil {
		return err
	}
	payload := map[string]string{
		"state":       state,
		"context":     cmp.Or(statusContext, DefaultStatusContext),
		"description": description,
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling commit status payload: %w", err)
	}
	apiPath := fmt.Sprintf("repos/%s/%s/statuses/%s", owner, name, sha)
	_, err = ghAPIPOST(apiPath, payloadJSON)
	return err
}

// DetectRepo gets owner/name from the current git remote.
func DetectRepo() (string, error) {
	out, err := exec.Command("gh", "repo", "view",
		"--json", "nameWithOwner",
		"--jq", ".nameWithOwner",
	).Output()
	if err != nil {
		return "", fmt.Errorf("gh repo view: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// DetectPRNumber detects the PR number for the current branch using gh.
// If repo is non-empty, it is passed as --repo to scope the lookup.
func DetectPRNumber(repo string) (int, error) {
	args := []string{"pr", "view", "--json", "number", "--jq", ".number"}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	out, err := exec.Command("gh", args...).Output()
	if err != nil {
		return 0, fmt.Errorf("no open pull request found for the current branch")
	}
	num, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("unexpected PR number from gh: %w", err)
	}
	return num, nil
}

// ThreadReply represents a reply to a review thread (i.e. any comment after the first).
type ThreadReply struct {
	Author string
	Body   string
}

// ReviewThread represents a review thread from a PR.
type ReviewThread struct {
	ID       string
	Path     string
	Line     int
	Body     string
	Author   string // login of the first comment author (the bot for review threads)
	Outdated bool   // true if GitHub marked the comment position as outdated (code changed)
	Resolved bool
	Replies  []ThreadReply
}

// graphQLThreadsResponse is the JSON shape returned by the review threads query.
type graphQLThreadsResponse struct {
	Data struct {
		Repository struct {
			PullRequest struct {
				ReviewThreads struct {
					Nodes []struct {
						ID         string `json:"id"`
						IsResolved bool   `json:"isResolved"`
						Comments   struct {
							Nodes []struct {
								Body         string `json:"body"`
								Path         string `json:"path"`
								Line         int    `json:"line"`
								OriginalLine int    `json:"originalLine"`
								Outdated     bool   `json:"outdated"`
								Author       struct {
									Login string `json:"login"`
								} `json:"author"`
							} `json:"nodes"`
						} `json:"comments"`
					} `json:"nodes"`
				} `json:"reviewThreads"`
			} `json:"pullRequest"`
		} `json:"repository"`
	} `json:"data"`
}

// FetchReviewThreads gets all review threads from a PR via GraphQL.
func FetchReviewThreads(repo string, prNumber int) ([]ReviewThread, error) {
	owner, name, err := parseRepoSlug(repo)
	if err != nil {
		return nil, err
	}

	query := `query($owner:String!,$name:String!,$pr:Int!){
  repository(owner:$owner,name:$name){
    pullRequest(number:$pr){
      reviewThreads(first:100){
        nodes{
          id
          isResolved
          comments(first:100){
            nodes{body path line originalLine outdated author{login}}
          }
        }
      }
    }
  }
}`

	cmd := exec.Command("gh", "api", "graphql",
		"-f", "query="+query,
		"-f", fmt.Sprintf("owner=%s", owner),
		"-f", fmt.Sprintf("name=%s", name),
		"-F", fmt.Sprintf("pr=%d", prNumber),
	)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("gh api graphql: %w", err)
	}

	var resp graphQLThreadsResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("parsing graphql response: %w", err)
	}

	var threads []ReviewThread
	for _, node := range resp.Data.Repository.PullRequest.ReviewThreads.Nodes {
		if len(node.Comments.Nodes) == 0 {
			continue
		}
		comment := node.Comments.Nodes[0]

		// Filter to review threads only (new marker + legacy markers for backward compat).
		if !strings.Contains(comment.Body, findingMarkerPrefix) &&
			!strings.Contains(comment.Body, "codecanary fix") &&
			!strings.Contains(comment.Body, "clanopy fix") {
			continue
		}

		var replies []ThreadReply
		for _, c := range node.Comments.Nodes[1:] {
			replies = append(replies, ThreadReply{
				Author: c.Author.Login,
				Body:   c.Body,
			})
		}

		line := comment.Line
		if comment.Outdated && line == 0 && comment.OriginalLine > 0 {
			line = comment.OriginalLine
		}
		// File-level comments (subject_type "file") have no line on GitHub.
		// Fall back to the line the finding named, so triage snippets and
		// prompts point at the code the finding is about. Stays 0 when the
		// finding named none either.
		if line == 0 && comment.OriginalLine == 0 {
			if f, ok := findingFromEmbeddedJSON(comment.Body); ok && f.Line > 0 {
				line = f.Line
			}
		}

		threads = append(threads, ReviewThread{
			ID:       node.ID,
			Path:     comment.Path,
			Line:     line,
			Body:     comment.Body,
			Author:   comment.Author.Login,
			Outdated: comment.Outdated,
			Resolved: node.IsResolved,
			Replies:  replies,
		})
	}

	return threads, nil
}

// ResolveThread resolves a review thread via GraphQL mutation.
func ResolveThread(threadID string) error {
	cmd := exec.Command("gh", "api", "graphql",
		"-f", "query=mutation($threadId:ID!){resolveReviewThread(input:{threadId:$threadId}){thread{isResolved}}}",
		"-f", fmt.Sprintf("threadId=%s", threadID),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh api graphql resolve: %w\n%s", err, string(out))
	}
	return nil
}

// ReplyToThread posts a reply on a review thread via GraphQL.
func ReplyToThread(threadID, body string) error {
	cmd := exec.Command("gh", "api", "graphql",
		"-f", "query=mutation($threadId:ID!,$body:String!){addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$threadId,body:$body}){comment{id}}}",
		"-f", fmt.Sprintf("threadId=%s", threadID),
		"-f", fmt.Sprintf("body=%s", body),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh api graphql reply: %w\n%s", err, string(out))
	}
	return nil
}

// ghReview is the JSON shape for a PR review from the REST API.
type ghReview struct {
	ID     int64  `json:"id"`
	NodeID string `json:"node_id"`
	Body   string `json:"body"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
}

// fetchBotReviews returns the reviews the CodeCanary bot posted on the PR,
// oldest first. Every marker CodeCanary reads back from a review (the
// baseline SHA, finding IDs, gate keys) is trusted only from these: anyone
// who can comment on the PR, its author included, can post a review whose
// body carries a marker, and a forged baseline naming an unreviewed head
// would make the next run skip it.
func fetchBotReviews(repo string, prNumber int) ([]ghReview, error) {
	owner, name, err := parseRepoSlug(repo)
	if err != nil {
		return nil, err
	}
	apiPath := fmt.Sprintf("repos/%s/%s/pulls/%d/reviews", owner, name, prNumber)
	out, err := exec.Command("gh", "api", "--paginate", apiPath).Output()
	if err != nil {
		return nil, fmt.Errorf("fetching PR reviews: %w", err)
	}
	var reviews []ghReview
	// --paginate concatenates one JSON array per page.
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var page []ghReview
		if err := dec.Decode(&page); err != nil {
			return nil, fmt.Errorf("parsing PR reviews: %w", err)
		}
		reviews = append(reviews, page...)
	}
	return botReviews(reviews), nil
}

// LatestCodecanaryReview captures the identity and body of the most recent
// CodeCanary top-level review, together with the commit SHA embedded in its
// hidden marker. Returned by FetchLatestCodecanaryReview for the
// "edit if same SHA, otherwise post new" publish decision.
type LatestCodecanaryReview struct {
	ID   int64
	SHA  string
	Body string
}

// FetchLatestCodecanaryReview returns the most recent top-level review on
// the PR that carries a CodeCanary marker, along with the commit SHA
// embedded in that marker. Returns (nil, nil) when no matching review
// exists. A non-nil error is returned only for transport/parsing failures.
func FetchLatestCodecanaryReview(repo string, prNumber int) (*LatestCodecanaryReview, error) {
	reviews, err := fetchBotReviews(repo, prNumber)
	if err != nil {
		return nil, err
	}

	// Walk newest → oldest so we return the latest CodeCanary review.
	for i := len(reviews) - 1; i >= 0; i-- {
		rev := reviews[i]
		for _, prefix := range reviewMarkerPrefixes {
			idx := strings.Index(rev.Body, prefix)
			if idx < 0 {
				continue
			}
			start := idx + len(prefix)
			endIdx := strings.Index(rev.Body[start:], reviewMarkerSuffix)
			if endIdx < 0 {
				continue
			}
			jsonData := rev.Body[start : start+endIdx]
			var payload struct {
				SHA string `json:"sha"`
			}
			// Ignore unmarshal errors so old reviews that embed a richer
			// ReviewResult (also containing a "sha" field) still match.
			_ = json.Unmarshal([]byte(jsonData), &payload)
			return &LatestCodecanaryReview{
				ID:   rev.ID,
				SHA:  payload.SHA,
				Body: rev.Body,
			}, nil
		}
	}

	return nil, nil
}

// UpdateReviewBody replaces the body of an existing PR review via the
// GitHub REST API. Used when a reply-only run (or a duplicate synchronize
// webhook on the same HEAD) needs to refresh the latest CodeCanary review's
// counts instead of posting a new top-level comment.
func UpdateReviewBody(repo string, prNumber int, reviewID int64, body string) error {
	owner, name, err := parseRepoSlug(repo)
	if err != nil {
		return err
	}

	payload, err := json.Marshal(struct {
		Body string `json:"body"`
	}{Body: body})
	if err != nil {
		return fmt.Errorf("marshaling update payload: %w", err)
	}

	apiPath := fmt.Sprintf("repos/%s/%s/pulls/%d/reviews/%d", owner, name, prNumber, reviewID)
	_, err = ghAPIRequest("PUT", apiPath, payload)
	return err
}

// ghAPIRequest is a generic gh api wrapper that preserves the temp-file
// pattern used by ghAPIPOST (avoids stdin pipe truncation on large bodies).
func ghAPIRequest(method, apiPath string, payloadJSON []byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "codecanary-*")
	if err != nil {
		return nil, fmt.Errorf("creating temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	tmpFile, err := os.CreateTemp(dir, "payload.json")
	if err != nil {
		return nil, fmt.Errorf("creating temp file: %w", err)
	}
	if _, err := tmpFile.Write(payloadJSON); err != nil {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("writing payload to temp file: %w", err)
	}
	_ = tmpFile.Close()

	cmd := exec.Command("gh", "api", apiPath, "--method", method, "--input", tmpFile.Name())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &apiError{Err: err, Stderr: stderr.String(), Response: stdout.String()}
	}
	return stdout.Bytes(), nil
}

// FetchPreviousReviewSHA gets the SHA from the last review's hidden data.
func FetchPreviousReviewSHA(repo string, prNumber int) string {
	reviews, err := fetchBotReviews(repo, prNumber)
	if err != nil {
		return ""
	}
	// Search from most recent to oldest.
	for i := len(reviews) - 1; i >= 0; i-- {
		if sha := reviewMarkerSHA(reviews[i].Body); sha != "" {
			return sha
		}
	}
	return ""
}

// botReviews keeps the reviews the CodeCanary bot wrote.
func botReviews(reviews []ghReview) []ghReview {
	return slices.DeleteFunc(reviews, func(r ghReview) bool { return !isBotAuthor(r.User.Login) })
}

// FetchReviewedSHAs returns the heads the PR's CodeCanary reviews were
// posted for, oldest first, each once.
func FetchReviewedSHAs(repo string, prNumber int) ([]string, error) {
	reviews, err := fetchBotReviews(repo, prNumber)
	if err != nil {
		return nil, err
	}
	return reviewedSHAs(reviews), nil
}

// reviewedSHAs returns the head SHAs in the reviews' baseline markers, each
// once, in order.
func reviewedSHAs(reviews []ghReview) []string {
	var shas []string
	for _, r := range reviews {
		if sha := reviewMarkerSHA(r.Body); sha != "" {
			shas = appendNew(shas, sha)
		}
	}
	return shas
}

// reviewMarkerSHA returns the head SHA in a review body's baseline marker,
// "" when it has none (a gate, or another bot's review).
func reviewMarkerSHA(body string) string {
	for _, prefix := range reviewMarkerPrefixes {
		idx := strings.Index(body, prefix)
		if idx < 0 {
			continue
		}
		start := idx + len(prefix)
		endIdx := strings.Index(body[start:], reviewMarkerSuffix)
		if endIdx < 0 {
			continue
		}
		var result ReviewResult
		if err := json.Unmarshal([]byte(body[start:start+endIdx]), &result); err != nil {
			continue
		}
		if result.SHA != "" {
			return result.SHA
		}
	}
	return ""
}

// FilesFromDiff extracts the list of file paths touched in a unified diff.
func FilesFromDiff(diff string) []string {
	var files []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++ b/") {
			path := strings.TrimRight(line[6:], "\r")
			if !seen[path] {
				seen[path] = true
				files = append(files, path)
			}
		}
	}
	return files
}

// ScopeDiffToFiles filters a unified diff to only include hunks for files in
// the allowed set. This prevents rebase noise (main-branch changes) from
// leaking into incremental reviews.
func ScopeDiffToFiles(diff string, allowedFiles map[string]bool) string {
	if len(allowedFiles) == 0 {
		return diff
	}

	lines := strings.Split(diff, "\n")
	var result []string
	blockStart := -1
	blockAllowed := false

	for i := 0; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "diff --git") {
			// Flush previous block if allowed.
			if blockStart >= 0 && blockAllowed {
				result = append(result, lines[blockStart:i]...)
			}
			blockStart = i
			blockAllowed = false

			// Look ahead for +++ b/<path> to determine if this block is allowed.
			for j := i + 1; j < len(lines) && !strings.HasPrefix(lines[j], "diff --git"); j++ {
				if strings.HasPrefix(lines[j], "+++ b/") {
					path := strings.TrimRight(lines[j][6:], "\r")
					if allowedFiles[path] {
						blockAllowed = true
					}
					break
				}
			}
			continue
		}
	}

	// Flush last block.
	if blockStart >= 0 && blockAllowed {
		result = append(result, lines[blockStart:]...)
	}

	if len(result) == 0 {
		return ""
	}
	return strings.Join(result, "\n")
}

// historyDeepenSteps are the --deepen amounts tried, in order, when a shallow
// CI clone does not reach the merge-base of the PR and its base branch. The
// first entry is also the --depth used for the initial fetches.
var historyDeepenSteps = []int{100, 500, 2000}

// fetchIncrementalHistory makes sure the clone has what IncrementalDiff needs
// after a rebase or force-push: the previously reviewed commit (fetched by
// SHA, which GitHub serves even once no branch points at it) and the base
// branch with enough history to compute merge-bases. All steps are
// best-effort; failures are logged and IncrementalDiff reports the missing
// piece so the caller falls back to the full PR diff.
//
// Returns the base ref to compute merge-bases against, or "" when it is not
// needed (linear history) or could not be fetched.
func fetchIncrementalHistory(previousSHA, baseBranch string) string {
	if !validSHA.MatchString(previousSHA) {
		return ""
	}
	shallow := isShallowRepo()
	depthArgs := func(arg string, n int) []string {
		// Never pass --depth/--deepen to a full clone: it would make it shallow.
		if !shallow {
			return nil
		}
		return []string{fmt.Sprintf("%s=%d", arg, n)}
	}

	if !commitExists(previousSHA) {
		fmt.Fprintf(os.Stderr, "Previous review commit %s not in clone (likely force-pushed); fetching it\n", shortSHA(previousSHA))
		args := append([]string{"fetch", "--no-tags"}, depthArgs("--depth", historyDeepenSteps[0])...)
		if _, err := gitOutput(append(args, "origin", previousSHA)...); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not fetch previous review commit: %v\n", err)
			return ""
		}
	}
	if linear, err := isAncestor(previousSHA, "HEAD"); err != nil || linear {
		return ""
	}
	if baseBranch == "" {
		return ""
	}

	baseRef := "refs/remotes/origin/" + baseBranch
	refspec := "+refs/heads/" + baseBranch + ":" + baseRef
	args := append([]string{"fetch", "--no-tags"}, depthArgs("--depth", historyDeepenSteps[0])...)
	if _, err := gitOutput(append(args, "origin", refspec)...); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not fetch base branch %s: %v\n", baseBranch, err)
		return ""
	}
	if !shallow {
		return baseRef
	}

	// Shallow clone: deepen until both sides reach their merge-base with the base branch.
	for _, n := range historyDeepenSteps {
		if _, err := mergeBase(previousSHA, baseRef); err == nil {
			if _, err := mergeBase("HEAD", baseRef); err == nil {
				return baseRef
			}
		}
		head, err := HeadSHA()
		if err != nil {
			break
		}
		args := append([]string{"fetch", "--no-tags"}, depthArgs("--deepen", n)...)
		if _, err := gitOutput(append(args, "origin", previousSHA, head, refspec)...); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not deepen history: %v\n", err)
			break
		}
	}
	// The final deepen is not re-checked here; IncrementalDiff reports a
	// merge-base that is still missing.
	return baseRef
}

// isShallowRepo reports whether the working repository is a shallow clone.
func isShallowRepo() bool {
	out, err := gitOutput("rev-parse", "--is-shallow-repository")
	return err == nil && strings.TrimSpace(out) == "true"
}

// PostCleanReview posts a review when the first review finds no issues. The
// commitSHA is embedded in a hidden marker so future runs treat it as the
// baseline for incremental reviews, avoiding a redundant full re-review on the
// next push.
func PostCleanReview(repo string, prNumber int, commitSHA, notes string, summary ReviewSummary) error {
	return postSimpleReview(repo, prNumber, buildCleanReviewBody(commitSHA, notes, summary))
}

// PostAllClearReview posts a review when all previous findings have been
// resolved. If minimizeFailed is true, a note is appended warning about
// visible old reviews. The commitSHA is embedded in a hidden marker so future
// runs treat it as the baseline for incremental reviews; without it, the next
// push would fall back to reviewing the entire PR again.
func PostAllClearReview(repo string, prNumber int, commitSHA string, minimizeFailed bool, notes string, summary ReviewSummary) error {
	return postSimpleReview(repo, prNumber, buildAllClearReviewBody(commitSHA, minimizeFailed, notes, summary))
}

// PostActivityReview posts a review when no new findings were raised but
// there is cycle activity worth surfacing (dismissals, acknowledgments,
// rebuttals, still-open threads). This keeps every commit push producing a
// visible top-level status comment instead of silently logging.
func PostActivityReview(repo string, prNumber int, commitSHA, notes string, summary ReviewSummary) error {
	return postSimpleReview(repo, prNumber, buildActivityReviewBody(commitSHA, notes, summary))
}

// notes is optional Markdown appended to the body of the simple reviews
// below (e.g. the open-questions section, the update notice); pass "" for none.

// buildCleanReviewBody renders the full Markdown body posted by
// PostCleanReview. Split out from the poster so tests can assert the exact
// string that lands on GitHub without having to mock gh.
func buildCleanReviewBody(commitSHA, notes string, summary ReviewSummary) string {
	return withSummary("CodeCanary reviewed this PR \u2014 no issues found."+notes, summary) + embedBaselineMarker(commitSHA)
}

// buildAllClearReviewBody renders the full Markdown body posted by
// PostAllClearReview. Split out for the same reason as buildCleanReviewBody.
func buildAllClearReviewBody(commitSHA string, minimizeFailed bool, notes string, summary ReviewSummary) string {
	body := "## \U0001F425 CodeCanary\n\n\u2705 All previous findings have been addressed. No new issues found. \u2728"
	if minimizeFailed {
		body += "\n\n> \u26A0\uFE0F Some previous review comments could not be minimized and may still be visible."
	}
	return withSummary(body+notes, summary) + embedBaselineMarker(commitSHA)
}

// buildActivityReviewBody renders the body for a commit push that raised no
// new findings but has cycle activity (dismissals/acknowledgments/rebuttals
// or still-open threads carried forward).
func buildActivityReviewBody(commitSHA, notes string, summary ReviewSummary) string {
	body := "## \U0001F425 CodeCanary\n\nReviewed this push \u2014 no new issues found."
	return withSummary(body+notes, summary) + embedBaselineMarker(commitSHA)
}

// withSummary appends the status summary block to a review body. The block
// is skipped when the summary has no non-zero counts, so existing clean/
// all-clear bodies render identically when nothing happened.
func withSummary(body string, summary ReviewSummary) string {
	block := renderSummaryBlock(summary)
	if block == "" {
		return body
	}
	return body + block
}

// embedBaselineMarker returns a hidden HTML comment containing the commitSHA
// so FetchPreviousReviewSHA can use this review as the incremental baseline.
// Returns an empty string if commitSHA is empty (local mode, dry run). The
// marker carries only the SHA — FetchPreviousReviewSHA is the sole reader and
// it only needs that field.
func embedBaselineMarker(commitSHA string) string {
	if commitSHA == "" {
		return ""
	}
	data, err := json.Marshal(struct {
		SHA string `json:"sha"`
	}{SHA: commitSHA})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("\n%s%s%s\n", reviewMarkerPrefixes[0], string(data), reviewMarkerSuffix)
}

func postSimpleReview(repo string, prNumber int, body string) error {
	owner, repoName, err := parseRepoSlug(repo)
	if err != nil {
		return err
	}

	payload := reviewPayload{
		Event:    "COMMENT",
		Body:     body,
		Comments: make([]reviewComment, 0),
	}

	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling payload: %w", err)
	}

	_, err = ghAPIPOST(fmt.Sprintf("repos/%s/%s/pulls/%d/reviews", owner, repoName, prNumber), payloadJSON)
	return err
}

// apiError is returned by ghAPIPOST so callers can inspect the stderr output
// from gh (which contains the HTTP status line) separately from the response body.
type apiError struct {
	Err      error
	Stderr   string
	Response string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("gh api: %v\nstderr: %s\nresponse: %s", e.Err, e.Stderr, e.Response)
}

func (e *apiError) Unwrap() error { return e.Err }

// ghAPIPOST sends a JSON payload to the GitHub API via gh, using a temp file
// to avoid stdin pipe issues that can cause "unexpected end of JSON input"
// errors on large payloads.
func ghAPIPOST(apiPath string, payloadJSON []byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "codecanary-*")
	if err != nil {
		return nil, fmt.Errorf("creating temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	tmpFile, err := os.CreateTemp(dir, "payload.json")
	if err != nil {
		return nil, fmt.Errorf("creating temp file: %w", err)
	}

	if _, err := tmpFile.Write(payloadJSON); err != nil {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("writing payload to temp file: %w", err)
	}
	_ = tmpFile.Close()

	cmd := exec.Command("gh", "api", apiPath, "--method", "POST", "--input", tmpFile.Name())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &apiError{Err: err, Stderr: stderr.String(), Response: stdout.String()}
	}
	return stdout.Bytes(), nil
}

// FindReviewNodeIDs returns the node_ids of all reviews on a PR.
func FindReviewNodeIDs(repo string, prNumber int) ([]string, error) {
	reviews, err := fetchBotReviews(repo, prNumber)
	if err != nil {
		return nil, err
	}

	prefixes := reviewMarkerPrefixes

	var nodeIDs []string
	for _, rev := range reviews {
		for _, prefix := range prefixes {
			if strings.Contains(rev.Body, prefix) {
				nodeIDs = append(nodeIDs, rev.NodeID)
				break
			}
		}
	}

	return nodeIDs, nil
}

// threadHeaderLine returns the first non-empty, non-HTML-comment line from
// a thread body. This is the header line containing severity and finding ID.
func threadHeaderLine(body string) string {
	for _, line := range strings.SplitN(body, "\n", 5) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "<!--") {
			continue
		}
		return line
	}
	return ""
}

// FindingIDFromThread extracts the finding ID from a thread body.
// Thread bodies follow the format: 🟠 **bug** — `finding-id`
func FindingIDFromThread(body string) string {
	firstLine := threadHeaderLine(body)
	// The separator is " — `" (space, em-dash U+2014, space, backtick).
	marker := " \u2014 `"
	start := strings.Index(firstLine, marker)
	if start < 0 {
		return ""
	}
	start += len(marker)
	end := strings.Index(firstLine[start:], "`")
	if end < 0 {
		return ""
	}
	return firstLine[start : start+end]
}

// severityFromThreadBody extracts the severity string from a thread body.
// Thread bodies follow the format: {icon} **severity** — `id`
var threadSeverityRe = regexp.MustCompile(`\*\*(\w+)\*\*`)

func severityFromThreadBody(body string) string {
	firstLine := threadHeaderLine(body)
	if m := threadSeverityRe.FindStringSubmatch(firstLine); len(m) > 1 {
		return strings.ToLower(m[1])
	}
	return "warning"
}

// findingFromEmbeddedJSON tries to parse a Finding from the JSON embedded in the
// codecanary:finding HTML comment marker. Returns the finding and true if successful.
func findingFromEmbeddedJSON(body string) (Finding, bool) {
	prefix := findingMarkerPrefix
	suffix := reviewMarkerSuffix
	start := strings.Index(body, prefix)
	if start < 0 {
		return Finding{}, false
	}
	start += len(prefix)
	end := strings.Index(body[start:], suffix)
	if end < 0 {
		return Finding{}, false
	}
	raw := body[start : start+end]
	if len(raw) == 0 || raw[0] != '{' {
		return Finding{}, false
	}
	var f Finding
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		return Finding{}, false
	}
	return f, true
}

// parseThreadBody extracts the description and suggestion from a thread comment
// body. This is the fallback parser for older comments that don't embed JSON.
func parseThreadBody(body string) (description, suggestion string) {
	lines := strings.Split(body, "\n")

	// Skip leading HTML markers and the header line (icon **sev** — `id`).
	contentStart := 0
	pastHeader := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "<!--") {
			continue
		}
		if !pastHeader {
			// First non-empty non-marker line is the header — skip it.
			pastHeader = true
			contentStart = i + 1
			continue
		}
		contentStart = i
		break
	}

	if contentStart >= len(lines) {
		return "", ""
	}

	// Split content into description and suggestion.
	var descLines []string
	var suggLines []string
	inSuggestion := false
	suggestionPrefix := "> **Suggestion**: "

	for _, line := range lines[contentStart:] {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, suggestionPrefix) {
			inSuggestion = true
			suggLines = append(suggLines, strings.TrimPrefix(trimmed, suggestionPrefix))
			continue
		}
		if inSuggestion {
			// Continuation of suggestion (blockquote lines).
			if strings.HasPrefix(trimmed, "> ") {
				suggLines = append(suggLines, strings.TrimPrefix(trimmed, "> "))
			} else if trimmed == ">" {
				suggLines = append(suggLines, "")
			} else {
				suggLines = append(suggLines, line)
			}
			continue
		}
		descLines = append(descLines, line)
	}

	description = strings.TrimSpace(strings.Join(descLines, "\n"))
	suggestion = strings.TrimSpace(strings.Join(suggLines, "\n"))
	return description, suggestion
}

// FindingFromThread extracts a Finding from a ReviewThread. It first tries to
// parse the embedded JSON (new format), then falls back to body parsing.
func FindingFromThread(t ReviewThread) Finding {
	// Try embedded JSON first (lossless roundtrip).
	if f, ok := findingFromEmbeddedJSON(t.Body); ok {
		f.File = t.Path
		f.Line = t.Line
		f.Status = "still open"
		return f
	}

	// Fallback: parse the markdown body.
	desc, suggestion := parseThreadBody(t.Body)
	return Finding{
		ID:          FindingIDFromThread(t.Body),
		File:        t.Path,
		Line:        t.Line,
		Severity:    severityFromThreadBody(t.Body),
		Title:       firstSentence(desc),
		Description: desc,
		Suggestion:  suggestion,
		Status:      "still open",
	}
}

// firstSentence returns the first sentence (or first line) of text as a title.
func firstSentence(text string) string {
	if text == "" {
		return ""
	}
	// Use first line.
	line := text
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		line = text[:idx]
	}
	line = strings.TrimSpace(line)
	// Truncate to 120 runes if very long.
	runes := []rune(line)
	if len(runes) > 120 {
		return string(runes[:117]) + "..."
	}
	return line
}

// ReviewInfo represents a review with its node ID and finding IDs.
type ReviewInfo struct {
	NodeID     string
	FindingIDs []string
}

// FindReviews returns reviews with their parsed finding IDs.
func FindReviews(repo string, prNumber int) ([]ReviewInfo, error) {
	reviews, err := fetchBotReviews(repo, prNumber)
	if err != nil {
		return nil, err
	}

	prefixes := reviewMarkerPrefixes
	const suffix = " -->"

	var result []ReviewInfo
	for _, rev := range reviews {
		for _, prefix := range prefixes {
			idx := strings.Index(rev.Body, prefix)
			if idx < 0 {
				continue
			}
			start := idx + len(prefix)
			endIdx := strings.Index(rev.Body[start:], suffix)
			if endIdx < 0 {
				continue
			}
			jsonData := rev.Body[start : start+endIdx]
			var rr ReviewResult
			if err := json.Unmarshal([]byte(jsonData), &rr); err != nil {
				continue
			}
			var ids []string
			for _, f := range rr.Findings {
				ids = append(ids, f.ID)
			}
			result = append(result, ReviewInfo{
				NodeID:     rev.NodeID,
				FindingIDs: ids,
			})
			break
		}
	}

	return result, nil
}

// MinimizeComment hides a comment on GitHub using the minimizeComment GraphQL mutation.
func MinimizeComment(nodeID string) error {
	cmd := exec.Command("gh", "api", "graphql",
		"-f", "query=mutation($id:ID!){minimizeComment(input:{subjectId:$id,classifier:RESOLVED}){minimizedComment{isMinimized}}}",
		"-F", "id="+nodeID,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh api graphql minimize: %w\n%s", err, string(out))
	}
	return nil
}

// isSetupPR detects whether this is the initial setup PR.
// Returns true only when a new workflow file referencing codecanary is added AND
// the PR contains no other files beyond expected setup artifacts (workflow +
// config), so that PRs bundling real code changes are never silently skipped.
func isSetupPR(diff string, files []string) bool {
	// All files must be known setup paths.
	for _, f := range files {
		if !isSetupFile(f) {
			return false
		}
	}

	// At least one newly added workflow file must reference codecanary.
	lines := strings.Split(diff, "\n")
	for i := 0; i < len(lines)-1; i++ {
		if lines[i] != "--- /dev/null" {
			continue
		}
		plusLine := lines[i+1]
		if !strings.HasPrefix(plusLine, "+++ b/.github/workflows/") {
			continue
		}
		for j := i + 2; j < len(lines); j++ {
			if strings.HasPrefix(lines[j], "--- ") || strings.HasPrefix(lines[j], "diff --git") {
				break
			}
			if strings.HasPrefix(lines[j], "+") && (strings.Contains(lines[j], "codecanary") || strings.Contains(lines[j], "clanopy")) {
				return true
			}
		}
	}
	return false
}

// isSetupFile returns true if the file path is a known setup artifact.
func isSetupFile(path string) bool {
	return strings.HasPrefix(path, ".github/workflows/") ||
		strings.HasPrefix(path, ".codecanary/") || path == ".codecanary.yml" ||
		strings.HasPrefix(path, ".clanopy/")
}

// matchesIgnore checks if a path matches any of the ignore glob patterns.
// Uses doublestar to support ** recursive globs (e.g. "dist/**", "src/**/*.test.*").
func matchesIgnore(path string, patterns []string) bool {
	for _, pat := range patterns {
		if matched, _ := doublestar.Match(pat, path); matched {
			return true
		}
		// Also try matching against just the filename.
		if matched, _ := doublestar.Match(pat, filepath.Base(path)); matched {
			return true
		}
	}
	return false
}
