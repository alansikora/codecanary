package review

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// GitHub reads for `codecanary review precision`. Read-only: review
// comments, review thread states and the review policy file.

// Review policy files on the default branch, the source of rule ids. The
// local one is appended to the shared one, as when CI reads them
// (mergeLocalPolicy). config.yml is not a source: loadConfig ignores a
// `rules:` there (ReviewConfig.Rules is yaml:"-").
const (
	reviewPolicyPath      = ".codecanary/review.yml"
	reviewLocalPolicyPath = ".codecanary/review.local.yml"
)

// PrecisionData is what ComputePrecision needs from GitHub.
type PrecisionData struct {
	Comments []PRReviewComment
	States   map[int64]ThreadState
	Rules    []string
	// RulesFound is false when the repo has neither policy file on its
	// default branch, so every finding lands in the free-form row.
	RulesFound bool
}

// FetchPrecisionData reads the repository's review comments updated since
// since, the thread states of every PR carrying a finding among them, and the
// rule ids of the review policy on the default branch.
func FetchPrecisionData(repo string, since time.Time) (*PrecisionData, error) {
	owner, name, err := parseRepoSlug(repo)
	if err != nil {
		return nil, err
	}
	comments, err := fetchRepoReviewComments(owner, name, since)
	if err != nil {
		return nil, err
	}

	var pulls []int
	seen := map[int]bool{}
	for _, c := range comments {
		if !strings.Contains(c.Body, findingMarkerPrefix) {
			continue
		}
		n, err := pullNumberFromURL(c.PullRequestURL)
		if err != nil {
			return nil, err
		}
		if !seen[n] {
			seen[n] = true
			pulls = append(pulls, n)
		}
	}
	sort.Ints(pulls)

	states := map[int64]ThreadState{}
	for _, n := range pulls {
		if err := fetchThreadStates(owner, name, n, states); err != nil {
			return nil, err
		}
	}

	rules, found, err := fetchRuleIDs(owner, name)
	if err != nil {
		return nil, err
	}
	return &PrecisionData{Comments: comments, States: states, Rules: rules, RulesFound: found}, nil
}

// fetchRepoReviewComments lists every review comment of the repository
// updated at or after since (GitHub filters on updated_at; the caller
// filters findings on created_at).
func fetchRepoReviewComments(owner, name string, since time.Time) ([]PRReviewComment, error) {
	apiPath := fmt.Sprintf("repos/%s/%s/pulls/comments?since=%s&per_page=100",
		owner, name, since.UTC().Format(time.RFC3339))
	out, err := runGhJSON("api", "--paginate", apiPath)
	if err != nil {
		return nil, fmt.Errorf("fetching review comments: %w", err)
	}
	all, err := decodePaginated[PRReviewComment](out)
	if err != nil {
		return nil, fmt.Errorf("parsing review comments page: %w", err)
	}
	return all, nil
}

func pullNumberFromURL(u string) (int, error) {
	n, err := strconv.Atoi(u[strings.LastIndex(u, "/")+1:])
	if err != nil {
		return 0, fmt.Errorf("no pull request number in %q", u)
	}
	return n, nil
}

const threadResolutionsQuery = `query($owner: String!, $name: String!, $number: Int!, $endCursor: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $endCursor) {
        pageInfo { hasNextPage endCursor }
        nodes { isResolved resolvedBy { login } comments(first: 1) { nodes { databaseId } } }
      }
    }
  }
}`

type threadResolutionsPage struct {
	Data struct {
		Repository struct {
			PullRequest struct {
				ReviewThreads struct {
					Nodes []struct {
						IsResolved bool `json:"isResolved"`
						ResolvedBy *struct {
							Login string `json:"login"`
						} `json:"resolvedBy"`
						Comments struct {
							Nodes []struct {
								DatabaseID int64 `json:"databaseId"`
							} `json:"nodes"`
						} `json:"comments"`
					} `json:"nodes"`
				} `json:"reviewThreads"`
			} `json:"pullRequest"`
		} `json:"repository"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// fetchThreadStates adds every review thread of PR number to states,
// keyed by the database id of the thread's first comment.
func fetchThreadStates(owner, name string, number int, states map[int64]ThreadState) error {
	out, err := runGhJSON("api", "graphql", "--paginate",
		"-f", "owner="+owner, "-f", "name="+name, "-F", fmt.Sprintf("number=%d", number),
		"-f", "query="+threadResolutionsQuery)
	if err != nil {
		return fmt.Errorf("fetching review threads of PR #%d: %w", number, err)
	}
	// --paginate writes one JSON object per page, back to back.
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page threadResolutionsPage
		if err := dec.Decode(&page); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("parsing review threads of PR #%d: %w", number, err)
		}
		if len(page.Errors) > 0 {
			return fmt.Errorf("review threads of PR #%d: %s", number, page.Errors[0].Message)
		}
		for _, t := range page.Data.Repository.PullRequest.ReviewThreads.Nodes {
			if len(t.Comments.Nodes) == 0 {
				continue
			}
			s := ThreadState{Resolved: t.IsResolved}
			if t.ResolvedBy != nil {
				s.ResolvedBy = t.ResolvedBy.Login
			}
			states[t.Comments.Nodes[0].DatabaseID] = s
		}
	}
}

// fetchRuleIDs reads the rule ids of the review policy on the repository's
// default branch. found is false when neither policy file exists there.
func fetchRuleIDs(owner, name string) (ids []string, found bool, err error) {
	policy, err := fetchReviewPolicy(owner, name, reviewPolicyPath)
	if err != nil {
		return nil, false, err
	}
	local, err := fetchReviewPolicy(owner, name, reviewLocalPolicyPath)
	if err != nil {
		return nil, false, err
	}
	merged := mergeLocalPolicy(policy, local)
	if merged == nil {
		return nil, false, nil
	}
	for _, r := range merged.Rules {
		ids = append(ids, r.ID)
	}
	return ids, true, nil
}

// fetchReviewPolicy reads one policy file from the default branch; nil when
// it does not exist.
func fetchReviewPolicy(owner, name, path string) (*ReviewPolicy, error) {
	out, err := runGhJSON("api", "-H", "Accept: application/vnd.github.raw",
		fmt.Sprintf("repos/%s/%s/contents/%s", owner, name, path))
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return nil, nil
		}
		return nil, fmt.Errorf("fetching %s: %w", path, err)
	}
	var policy ReviewPolicy
	if err := yaml.Unmarshal(out, &policy); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return &policy, nil
}
