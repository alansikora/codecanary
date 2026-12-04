package review

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Precision per rule, from the dispositions the bot leaves on each finding's
// review thread (`codecanary review precision`). A thread is a root comment
// carrying a finding marker plus its replies; the bot's last disposition
// marker decides it:
//
//	fixedMarker          a true positive: the code changed and the bot resolved the finding
//	ack:rebutted         a false positive: the author refuted it
//	fixReplyMarker       a false positive: the CI fix refuted it ("not applied")
//	ack:acknowledged     counted on its own, outside precision: acknowledged without a change
//	rejectedReplyMarker  undecided again: the review did not accept the reply
//	                     before it (a fix-reply refutation included), so the
//	                     finding stays open
//
// Any other marker (fix-left-open, ack:dismissed, ack:unknown, the legacy
// clanopy:ack, ...) decides nothing. A thread without a disposition is
// undecided, and split by its state on GitHub: resolved by the bot, resolved
// by a person, or open. What those mean is not established, so none counts
// as a true or a false positive. Dispositions and states are read as they are
// now, not as they were at the end of the window.

// precisionMinimumCases is the number of decided findings below which a
// rule's precision is flagged as too few to act on.
const precisionMinimumCases = 10

// PrecisionOtherRule names the row shared by findings whose id is not a
// configured rule (the reviewer's free-form findings).
const PrecisionOtherRule = "other findings (no configured rule)"

// precisionTotalRule names the totals row.
const precisionTotalRule = "all findings"

// disposition is a thread's outcome for precision.
type disposition int

const (
	dispOpen disposition = iota
	dispTruePositive
	dispFalsePositive
	dispAcknowledged
	dispResolvedByBot
	dispResolvedByPerson
	// dispReopened clears an earlier disposition: the thread falls back to
	// its state on GitHub.
	dispReopened
)

// precisionDispositions maps the bot's reply markers to the disposition they
// record. A reply is matched on the first CodeCanary marker in its body.
var precisionDispositions = []struct {
	marker string
	disp   disposition
}{
	{fixedMarker, dispTruePositive},
	{ackMarkerPrefix + "rebutted" + reviewMarkerSuffix, dispFalsePositive},
	{fixReplyMarker, dispFalsePositive},
	{ackMarkerPrefix + "acknowledged" + reviewMarkerSuffix, dispAcknowledged},
	{rejectedReplyMarker, dispReopened},
}

// ThreadState is a review thread's state on GitHub, keyed elsewhere by
// the database id of the thread's first comment.
type ThreadState struct {
	Resolved   bool
	ResolvedBy string
}

// PrecisionRow is one rule's counts.
type PrecisionRow struct {
	Rule             string   `json:"rule"`
	Findings         int      `json:"findings"`
	TruePositive     int      `json:"true_positive"`
	FalsePositive    int      `json:"false_positive"`
	Acknowledged     int      `json:"acknowledged"`
	ResolvedByBot    int      `json:"resolved_by_bot"`
	ResolvedByPerson int      `json:"resolved_by_person"`
	Open             int      `json:"open"`
	Precision        *float64 `json:"precision"`
	FewCases         bool     `json:"few_cases"`
}

// Decided is the number of findings with a true- or false-positive marker.
func (r PrecisionRow) Decided() int { return r.TruePositive + r.FalsePositive }

func (r *PrecisionRow) add(d disposition) {
	r.Findings++
	switch d {
	case dispTruePositive:
		r.TruePositive++
	case dispFalsePositive:
		r.FalsePositive++
	case dispAcknowledged:
		r.Acknowledged++
	case dispResolvedByBot:
		r.ResolvedByBot++
	case dispResolvedByPerson:
		r.ResolvedByPerson++
	default:
		r.Open++
	}
}

func (r *PrecisionRow) sum(o PrecisionRow) {
	r.Findings += o.Findings
	r.TruePositive += o.TruePositive
	r.FalsePositive += o.FalsePositive
	r.Acknowledged += o.Acknowledged
	r.ResolvedByBot += o.ResolvedByBot
	r.ResolvedByPerson += o.ResolvedByPerson
	r.Open += o.Open
}

// finish fills the derived fields.
func (r *PrecisionRow) finish() {
	r.Precision = nil
	if d := r.Decided(); d > 0 {
		p := float64(roundRatio(r.TruePositive, d, 1000)) / 1000
		r.Precision = &p
	}
	r.FewCases = r.Decided() < precisionMinimumCases
}

// roundRatio returns num/den*scale rounded half up, in integers so that a
// ratio landing exactly on a half (201/400 at 1000 is 502.5) is not pushed
// below it by a float.
func roundRatio(num, den, scale int) int {
	return (2*num*scale + den) / (2 * den)
}

// PrecisionReport is the command's result: one row per configured rule
// (by findings, then name), the free-form row last, and the totals.
type PrecisionReport struct {
	Rows  []PrecisionRow `json:"rows"`
	Total PrecisionRow   `json:"total"`
	// SkippedAuthors counts findings that carry a finding marker but were
	// not posted by the review bot, by login. They are not counted: anyone
	// who can comment can type a marker.
	SkippedAuthors map[string]int `json:"-"`
}

// ComputePrecision counts the bot's findings posted in [since, until) (a
// zero time leaves that end open) by rule and disposition. comments are the
// repository's review comments, roots and replies; states holds each
// thread's state by its root comment's id, and a thread missing from it is
// open.
func ComputePrecision(comments []PRReviewComment, rules []string, states map[int64]ThreadState, since, until time.Time) PrecisionReport {
	replies := map[int64][]PRReviewComment{}
	for _, c := range comments {
		if c.InReplyToID != 0 {
			replies[c.InReplyToID] = append(replies[c.InReplyToID], c)
		}
	}

	configured := map[string]*PrecisionRow{}
	var order []string
	for _, id := range rules {
		if _, dup := configured[id]; dup {
			continue
		}
		configured[id] = &PrecisionRow{Rule: id}
		order = append(order, id)
	}
	other := &PrecisionRow{Rule: PrecisionOtherRule}
	report := PrecisionReport{Total: PrecisionRow{Rule: precisionTotalRule}}

	for _, c := range comments {
		if c.InReplyToID != 0 || !withinWindow(c.CreatedAt, since, until) {
			continue
		}
		f, ok := findingFromEmbeddedJSON(c.Body)
		if !ok {
			continue
		}
		if !isBotAuthor(c.User.Login) {
			if report.SkippedAuthors == nil {
				report.SkippedAuthors = map[string]int{}
			}
			report.SkippedAuthors[c.User.Login]++
			continue
		}
		d, marked := lastDisposition(replies[c.ID])
		if !marked {
			d = threadState(states[c.ID])
		}
		row, ok := configured[f.ID]
		if !ok {
			row = other
		}
		row.add(d)
	}

	for _, id := range order {
		report.Rows = append(report.Rows, *configured[id])
	}
	sort.SliceStable(report.Rows, func(i, j int) bool {
		a, b := report.Rows[i], report.Rows[j]
		if a.Findings != b.Findings {
			return a.Findings > b.Findings
		}
		return a.Rule < b.Rule
	})
	report.Rows = append(report.Rows, *other)
	for i := range report.Rows {
		report.Rows[i].finish()
		report.Total.sum(report.Rows[i])
	}
	report.Total.finish()
	return report
}

// lastDisposition returns the disposition of the bot's latest reply that
// records one. Replies by anyone else decide nothing, marker or not. A
// rejected reply after a disposition clears it (found is false).
func lastDisposition(replies []PRReviewComment) (disposition, bool) {
	bot := make([]PRReviewComment, 0, len(replies))
	for _, r := range replies {
		if isBotAuthor(r.User.Login) {
			bot = append(bot, r)
		}
	}
	sort.SliceStable(bot, func(i, j int) bool { return bot[i].CreatedAt < bot[j].CreatedAt })
	var (
		last  disposition
		found bool
	)
	for _, r := range bot {
		if d, ok := replyDisposition(r.Body); ok {
			last, found = d, true
		}
	}
	if last == dispReopened {
		return 0, false
	}
	return last, found
}

// replyDisposition reads the first CodeCanary marker in body.
func replyDisposition(body string) (disposition, bool) {
	idx := strings.Index(body, markerPrefix)
	if idx < 0 {
		return 0, false
	}
	for _, m := range precisionDispositions {
		if strings.HasPrefix(body[idx:], m.marker) {
			return m.disp, true
		}
	}
	return 0, false
}

func threadState(s ThreadState) disposition {
	switch {
	case !s.Resolved:
		return dispOpen
	case isBotAuthor(s.ResolvedBy):
		return dispResolvedByBot
	default:
		return dispResolvedByPerson
	}
}

func withinWindow(createdAt string, since, until time.Time) bool {
	t, err := time.Parse(time.RFC3339, createdAt)
	if err != nil {
		return false
	}
	return (since.IsZero() || !t.Before(since)) && (until.IsZero() || t.Before(until))
}

// Markdown renders the report as a table followed by how to read it.
func (p PrecisionReport) Markdown() string {
	var b strings.Builder
	b.WriteString("| Rule | Findings | True positives | False positives | Precision | Acknowledged | " +
		"Resolved by the bot, no marker | Resolved by a person, no marker | Open |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, r := range append(append([]PrecisionRow{}, p.Rows...), p.Total) {
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %s | %d | %d | %d | %d |\n",
			r.Rule, r.Findings, r.TruePositive, r.FalsePositive, precisionCell(r),
			r.Acknowledged, r.ResolvedByBot, r.ResolvedByPerson, r.Open)
	}
	b.WriteString("\nPrecision counts only the threads with a true- or false-positive marker, which are not a random sample: " +
		"a thread the bot resolves without a marker counts as neither.\n")
	fmt.Fprintf(&b, "† fewer than %d decided findings: reported, not a basis for a gate.\n", precisionMinimumCases)
	return b.String()
}

// JSON renders the report as indented JSON.
func (p PrecisionReport) JSON() (string, error) {
	out, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

func precisionCell(r PrecisionRow) string {
	d := r.Decided()
	if d == 0 {
		return "—"
	}
	cell := fmt.Sprintf("%d%%", roundRatio(r.TruePositive, d, 100))
	if r.FewCases {
		cell += " †"
	}
	return cell
}
