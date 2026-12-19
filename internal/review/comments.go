package review

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// runGhJSON runs `gh <args...>` capturing stdout and — on failure —
// surfacing gh's stderr in the returned error. Plain `exec.Output()`
// drops stderr, making gh auth / rate-limit failures opaque.
func runGhJSON(args ...string) ([]byte, error) {
	cmd := exec.Command("gh", args...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("%w: %s",
				err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, err
	}
	return out, nil
}

// BotLogin is the REST-API form of the codecanary review bot's login
// (includes the `[bot]` suffix). GraphQL returns the same principal as
// plain `codecanary-bot` — use isBotAuthor to compare against either.
const BotLogin = "codecanary-bot[bot]"

// botLoginPrefix matches both the REST (`codecanary-bot[bot]`) and
// GraphQL (`codecanary-bot`) author forms returned by the GitHub API
// for the review bot.
const botLoginPrefix = "codecanary-bot"

// isBotAuthor reports whether the given login refers to the codecanary
// review bot, normalising over the REST/GraphQL spelling difference.
func isBotAuthor(login string) bool {
	return login == botLoginPrefix || login == BotLogin
}

// reviewCheckName is the name of the GitHub check emitted by the codecanary
// action. WaitForReview polls for this check to reach COMPLETED.
const reviewCheckName = "review"

// PRReviewComment mirrors the subset of the GitHub review comment payload
// we care about. Fields follow the `gh api repos/.../pulls/N/comments`
// response shape.
type PRReviewComment struct {
	ID   int64 `json:"id"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Body         string `json:"body"`
	Path         string `json:"path"`
	Line         int    `json:"line"`
	OriginalLine int    `json:"original_line"`
	CommitID     string `json:"commit_id"`
	CreatedAt    string `json:"created_at"`
	HTMLURL      string `json:"html_url"`
	// InReplyToID is the id of the thread's first comment on a reply, and
	// 0 on that first comment.
	InReplyToID    int64  `json:"in_reply_to_id"`
	PullRequestURL string `json:"pull_request_url"`
}

// PRFinding is a Finding augmented with the GitHub comment context it was
// posted from. Used by the `codecanary findings` command.
type PRFinding struct {
	Finding
	CommentURL string `json:"comment_url,omitempty"`
	CommitID   string `json:"commit_id,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"`
	// Resolved reports whether the enclosing GitHub review thread has
	// been marked resolved (by the bot's own triage or by a human).
	// FetchPRFindings omits resolved findings by default.
	Resolved bool `json:"resolved,omitempty"`
	// LeftOpenOn lists the heads on which the CI fix already replied that
	// it left this finding open (leftOpenSHAs).
	LeftOpenOn []string `json:"-"`
}

// FetchPRComments returns all line-anchored review comments on the given
// PR, oldest first, via gh API pagination (see decodePaginated).
func FetchPRComments(repo string, prNumber int) ([]PRReviewComment, error) {
	owner, name, err := parseRepoSlug(repo)
	if err != nil {
		return nil, err
	}
	apiPath := fmt.Sprintf("repos/%s/%s/pulls/%d/comments", owner, name, prNumber)
	out, err := runGhJSON("api", "--paginate", apiPath)
	if err != nil {
		return nil, fmt.Errorf("fetching PR comments: %w", err)
	}
	all, err := decodePaginated[PRReviewComment](out)
	if err != nil {
		return nil, fmt.Errorf("parsing PR comments page: %w", err)
	}
	return all, nil
}

// decodePaginated decodes `gh api --paginate` output for a list endpoint:
// one JSON array per page, back to back. Decoding them as a stream rather
// than string-splicing keeps bodies that contain a "][" sequence intact.
func decodePaginated[T any](out []byte) ([]T, error) {
	dec := json.NewDecoder(bytes.NewReader(out))
	var all []T
	for {
		var page []T
		if err := dec.Decode(&page); err != nil {
			if errors.Is(err, io.EOF) {
				return all, nil
			}
			return nil, err
		}
		all = append(all, page...)
	}
}

// ParseFindingMarkers filters to bot-authored comments and extracts the
// embedded `<!-- codecanary:finding {...} -->` JSON marker from each body.
// Comments without a finding marker are silently skipped.
func ParseFindingMarkers(comments []PRReviewComment) []PRFinding {
	var out []PRFinding
	for _, c := range comments {
		if !isBotAuthor(c.User.Login) {
			continue
		}
		idx := strings.Index(c.Body, findingMarkerPrefix)
		if idx < 0 {
			continue
		}
		start := idx + len(findingMarkerPrefix)
		endIdx := strings.Index(c.Body[start:], reviewMarkerSuffix)
		if endIdx < 0 {
			continue
		}
		jsonData := c.Body[start : start+endIdx]
		var f Finding
		if err := json.Unmarshal([]byte(jsonData), &f); err != nil {
			continue
		}
		out = append(out, PRFinding{
			Finding:    f,
			CommentURL: c.HTMLURL,
			CommitID:   c.CommitID,
			CreatedAt:  c.CreatedAt,
		})
	}
	return out
}

// ReviewStatus captures the state of the codecanary `review` check on a PR,
// along with the PR's current head SHA for convenience.
type ReviewStatus struct {
	Status     string `json:"status"`     // queued | in_progress | completed | ""
	Conclusion string `json:"conclusion"` // success | failure | cancelled | ""
	HeadSHA    string `json:"head_sha"`
}

// ghStatusRollup is the subset of `gh pr view --json ...` we parse.
type ghStatusRollup struct {
	HeadRefOid        string `json:"headRefOid"`
	IsDraft           bool   `json:"isDraft"`
	StatusCheckRollup []struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	} `json:"statusCheckRollup"`
}

// FetchReviewStatus queries the current state of the `review` check for
// the given PR. Returns a ReviewStatus with empty Status/Conclusion if
// the check isn't present (e.g. the action hasn't started yet).
func FetchReviewStatus(repo string, prNumber int) (ReviewStatus, error) {
	args := []string{"pr", "view", fmt.Sprintf("%d", prNumber),
		"--json", "headRefOid,isDraft,statusCheckRollup"}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	out, err := runGhJSON(args...)
	if err != nil {
		return ReviewStatus{}, fmt.Errorf("gh pr view: %w", err)
	}
	var rollup ghStatusRollup
	if err := json.Unmarshal(out, &rollup); err != nil {
		return ReviewStatus{}, fmt.Errorf("parsing pr view: %w", err)
	}
	return reviewStatusFromRollup(rollup), nil
}

// reviewStatusFromRollup picks the state of the `review` check from a head
// commit's check rollup, which can hold several runs of it: a push made
// while the PR was a draft leaves a `skipped` one, and marking the PR ready
// starts another on the same commit. So:
//   - any run still queued or in progress → that state (still waiting);
//   - else a completed run that wasn't skipped → that run's result;
//   - else only skipped runs: on a draft PR no review is coming, so report
//     completed/skipped; on a ready PR the next run hasn't been created yet,
//     so report nothing (keep waiting).
func reviewStatusFromRollup(rollup ghStatusRollup) ReviewStatus {
	rs := ReviewStatus{HeadSHA: rollup.HeadRefOid}
	var done *ReviewStatus
	sawSkipped := false
	for _, c := range rollup.StatusCheckRollup {
		if !strings.EqualFold(c.Name, reviewCheckName) {
			continue
		}
		status, conclusion := strings.ToLower(c.Status), strings.ToLower(c.Conclusion)
		switch {
		case status != "completed":
			rs.Status, rs.Conclusion = status, conclusion
			return rs
		case conclusion == "skipped":
			sawSkipped = true
		case done == nil:
			done = &ReviewStatus{HeadSHA: rs.HeadSHA, Status: status, Conclusion: conclusion}
		}
	}
	if done != nil {
		return *done
	}
	if sawSkipped && rollup.IsDraft {
		rs.Status, rs.Conclusion = "completed", "skipped"
	}
	return rs
}

// graphQLFindingsResponse is the JSON shape of the reviewThreads query
// used by FetchPRFindings. It carries enough per-comment metadata to
// build a PRFinding without a second REST round-trip.
//
// Errors is populated on partial GraphQL failures (insufficient scope,
// resource not found, etc.); when `data` is null or incomplete, those
// errors are the only signal of what went wrong.
type findingsCommentNode struct {
	Body         string `json:"body"`
	Path         string `json:"path"`
	Line         int    `json:"line"`
	OriginalLine int    `json:"originalLine"`
	URL          string `json:"url"`
	CreatedAt    string `json:"createdAt"`
	Commit       struct {
		Oid string `json:"oid"`
	} `json:"commit"`
	Author struct {
		Login string `json:"login"`
	} `json:"author"`
}

type graphQLFindingsResponse struct {
	Data struct {
		Repository struct {
			PullRequest struct {
				ReviewThreads struct {
					Nodes []struct {
						IsResolved bool `json:"isResolved"`
						IsOutdated bool `json:"isOutdated"`
						Comments   struct {
							Nodes []findingsCommentNode `json:"nodes"`
						} `json:"comments"`
					} `json:"nodes"`
				} `json:"reviewThreads"`
			} `json:"pullRequest"`
		} `json:"repository"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
		Path    []any  `json:"path,omitempty"`
		Type    string `json:"type,omitempty"`
	} `json:"errors"`
}

// threadHasAckReply reports whether any of the given replies carries a
// codecanary ack marker, meaning the bot already recorded the author's
// deferral (dismissed / rebutted / acknowledged). Findings in that state
// are filtered out of `codecanary findings` by default so the fix loop
// doesn't re-surface deferrals every cycle.
func threadHasAckReply(replies []findingsCommentNode) bool {
	for _, r := range replies {
		if strings.Contains(r.Body, ackMarkerPrefix) || strings.Contains(r.Body, legacyAckPrefix) {
			return true
		}
	}
	return false
}

// threadHasFixedReply reports whether the bot replied with fixedMarker.
func threadHasFixedReply(replies []findingsCommentNode) bool {
	for _, r := range replies {
		if isBotAuthor(r.Author.Login) && strings.Contains(r.Body, fixedMarker) {
			return true
		}
	}
	return false
}

// leftOpenSHAs returns the head SHAs of the bot's fix-left-open replies.
func leftOpenSHAs(replies []findingsCommentNode) []string {
	var shas []string
	for _, r := range replies {
		if !isBotAuthor(r.Author.Login) {
			continue
		}
		if _, rest, ok := strings.Cut(r.Body, fixLeftOpenMarkerPrefix); ok {
			if sha, _, ok := strings.Cut(rest, " -->"); ok {
				shas = append(shas, sha)
			}
		}
	}
	return shas
}

// FetchPRFindings returns the findings posted by the codecanary bot on
// the given PR, keyed off GitHub's reviewThreads GraphQL endpoint so we
// can honour per-thread resolution state. By default, threads the bot
// considers handled are omitted — that covers both GitHub-resolved
// threads and threads carrying a codecanary ack marker (dismissed,
// rebutted, acknowledged). Pass includeResolved=true to keep them.
//
// Uses GraphQL (not the REST comments endpoint) because isResolved
// isn't exposed via REST. That's what caused the first iteration of
// this command to re-report findings the bot had already closed.
func FetchPRFindings(repo string, prNumber int, includeResolved bool) ([]PRFinding, error) {
	owner, name, err := parseRepoSlug(repo)
	if err != nil {
		return nil, err
	}
	// Note: first:100 for both threads and comments is the GitHub page
	// size. A PR with more than 100 review threads would be truncated
	// — fine for now, revisit with cursor-based pagination if the cap
	// is ever hit in practice.
	query := `query($owner:String!,$name:String!,$pr:Int!){
  repository(owner:$owner,name:$name){
    pullRequest(number:$pr){
      reviewThreads(first:100){
        nodes{
          isResolved
          isOutdated
          comments(first:100){
            nodes{
              body path line originalLine url createdAt
              commit{oid}
              author{login}
            }
          }
        }
      }
    }
  }
}`

	out, err := runGhJSON("api", "graphql",
		"-f", "query="+query,
		"-f", "owner="+owner,
		"-f", "name="+name,
		"-F", fmt.Sprintf("pr=%d", prNumber),
	)
	if err != nil {
		return nil, fmt.Errorf("gh api graphql (reviewThreads): %w", err)
	}

	var resp graphQLFindingsResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("parsing graphql response: %w", err)
	}
	// GraphQL may return a partial response: http 200 with `errors` set
	// and `data` either null or only populated for the fields the token
	// had access to. Fail only when the returned data is empty (nothing
	// usable to work with); otherwise log the errors and carry on with
	// what we got.
	threadNodes := resp.Data.Repository.PullRequest.ReviewThreads.Nodes
	if len(resp.Errors) > 0 {
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			msgs = append(msgs, e.Message)
		}
		joined := strings.Join(msgs, "; ")
		if len(threadNodes) == 0 {
			return nil, fmt.Errorf("graphql error: %s", joined)
		}
		_, _ = fmt.Fprintf(os.Stderr,
			"warning: partial graphql response: %s\n", joined)
	}

	var findings []PRFinding
	for _, thread := range threadNodes {
		if thread.IsResolved && !includeResolved {
			continue
		}
		if len(thread.Comments.Nodes) == 0 {
			continue
		}
		head := thread.Comments.Nodes[0]
		if !isBotAuthor(head.Author.Login) {
			continue
		}
		// Skip threads the bot has already ack'd as
		// dismissed/rebutted/acknowledged — the author deferred them,
		// so re-surfacing them every cycle is noise. Callers that want
		// the full history can pass includeResolved=true.
		if !includeResolved && threadHasAckReply(thread.Comments.Nodes[1:]) {
			continue
		}
		// Likewise a thread the bot judged fixed but could not resolve: it
		// is waiting to be resolved, not to be fixed again.
		if !includeResolved && threadHasFixedReply(thread.Comments.Nodes[1:]) {
			continue
		}
		// Extract the finding marker from the body.
		idx := strings.Index(head.Body, findingMarkerPrefix)
		if idx < 0 {
			continue
		}
		start := idx + len(findingMarkerPrefix)
		endIdx := strings.Index(head.Body[start:], reviewMarkerSuffix)
		if endIdx < 0 {
			continue
		}
		var f Finding
		if err := json.Unmarshal([]byte(head.Body[start:start+endIdx]), &f); err != nil {
			continue
		}
		// Prefer the live line; fall back to originalLine if the thread
		// has become outdated (code shifted out from under the anchor).
		if f.Line == 0 {
			if head.Line > 0 {
				f.Line = head.Line
			} else {
				f.Line = head.OriginalLine
			}
		}
		findings = append(findings, PRFinding{
			Finding:    f,
			CommentURL: head.URL,
			CommitID:   head.Commit.Oid,
			CreatedAt:  head.CreatedAt,
			Resolved:   thread.IsResolved,
			LeftOpenOn: leftOpenSHAs(thread.Comments.Nodes[1:]),
		})
	}
	return findings, nil
}

// WaitForReview polls until the `review` check reaches the COMPLETED state
// for the given PR. Progress is printed to stderr as a dot per poll so
// stdout stays clean for JSON consumption. If timeout is zero, waits
// indefinitely.
func WaitForReview(repo string, prNumber int, timeout time.Duration) (ReviewStatus, error) {
	return waitForReview(repo, prNumber, timeout, 15*time.Second, os.Stderr)
}

// waitForReview is the testable inner loop — injectable poll interval and
// progress sink so tests don't actually sleep or write to stderr.
func waitForReview(
	repo string,
	prNumber int,
	timeout, pollInterval time.Duration,
	progress io.Writer,
) (ReviewStatus, error) {
	deadline := time.Time{}
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	for {
		status, err := FetchReviewStatus(repo, prNumber)
		if err != nil {
			return status, err
		}
		if status.Status == "completed" {
			_, _ = fmt.Fprintln(progress)
			return status, nil
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			return status, fmt.Errorf(
				"timed out after %s waiting for review check on PR #%d (last status=%q)",
				timeout, prNumber, status.Status)
		}
		_, _ = fmt.Fprint(progress, ".")
		time.Sleep(pollInterval)
	}
}
