package review

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"
)

// Cases ported from bedrock's lib/codecanary_precision_test.rb, which
// trimmed the bodies from the bot's comments on that repository's PRs.

var precisionTestRules = []string{
	"migration-safety", "intent-delivered", "adr-conformance", "vanilla-rails-philosophy", "money-column-types",
	"api-conventions", "structured-logging-only", "pii-masking-cpf", "feature-flag-default-off",
}

type precisionFixture struct {
	id       int64
	comments []PRReviewComment
	states   map[int64]ThreadState
}

func newPrecisionFixture() *precisionFixture {
	return &precisionFixture{states: map[int64]ThreadState{}}
}

func (f *precisionFixture) comment(body, user string, inReplyTo int64, at string) PRReviewComment {
	f.id++
	c := PRReviewComment{ID: f.id, Body: body, CreatedAt: at, InReplyToID: inReplyTo}
	c.User.Login = user
	f.comments = append(f.comments, c)
	return c
}

func findingBody(rule string) string {
	return fmt.Sprintf("%s{\"id\":%q,\"file\":\"a.rb\",\"line\":1,\"severity\":\"bug\",\"title\":\"t\"}%s\n**t**",
		findingMarkerPrefix, rule, reviewMarkerSuffix)
}

func (f *precisionFixture) finding(rule string) PRReviewComment {
	return f.findingAt(rule, "2026-11-10T12:00:00Z")
}

func (f *precisionFixture) findingAt(rule, at string) PRReviewComment {
	return f.comment(findingBody(rule), BotLogin, 0, at)
}

func (f *precisionFixture) reply(root PRReviewComment, body string) PRReviewComment {
	return f.replyAs(root, body, BotLogin)
}

func (f *precisionFixture) replyAs(root PRReviewComment, body, user string) PRReviewComment {
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC).Add(time.Duration(f.id) * time.Second).Format(time.RFC3339)
	return f.comment(body, user, root.ID, at)
}

func (f *precisionFixture) resolve(rootID int64, by string) {
	f.states[rootID] = ThreadState{Resolved: true, ResolvedBy: by}
}

func (f *precisionFixture) report() PrecisionReport {
	return ComputePrecision(f.comments, precisionTestRules, f.states, time.Time{}, time.Time{})
}

func (f *precisionFixture) row(t *testing.T, rule string) PrecisionRow {
	t.Helper()
	for _, r := range f.report().Rows {
		if r.Rule == rule {
			return r
		}
	}
	t.Fatalf("no row for %q", rule)
	return PrecisionRow{}
}

// Bodies the bot writes, built from the markers it writes them with.
var (
	fixedReply        = fixedMarker + "\nFixed by a code change — resolving."
	rebuttedReply     = acknowledgmentMessage("rebutted")
	acknowledgedReply = acknowledgmentMessage("acknowledged")
	leftOpenReply     = fixLeftOpenReplyBody("needs a product decision", "abc")
	notAppliedReply   = fixReplyBody("`apply` never receives it.")
)

func TestPrecisionFixedFindingIsTruePositive(t *testing.T) {
	f := newPrecisionFixture()
	f.reply(f.finding("migration-safety"), fixedReply)

	r := f.row(t, "migration-safety")
	if got := []int{r.Findings, r.TruePositive, r.FalsePositive}; !reflect.DeepEqual(got, []int{1, 1, 0}) {
		t.Errorf("findings, TP, FP = %v, want [1 1 0]", got)
	}
}

func TestPrecisionRebuttedOrRefutedByFixIsFalsePositive(t *testing.T) {
	f := newPrecisionFixture()
	f.reply(f.finding("intent-delivered"), rebuttedReply)
	f.reply(f.finding("intent-delivered"), notAppliedReply)

	r := f.row(t, "intent-delivered")
	if got := []int{r.Findings, r.TruePositive, r.FalsePositive}; !reflect.DeepEqual(got, []int{2, 0, 2}) {
		t.Errorf("findings, TP, FP = %v, want [2 0 2]", got)
	}
}

func TestPrecisionAcknowledgedStaysOutOfPrecision(t *testing.T) {
	f := newPrecisionFixture()
	f.reply(f.finding("adr-conformance"), acknowledgedReply)
	f.reply(f.finding("adr-conformance"), fixedReply)

	r := f.row(t, "adr-conformance")
	if r.Acknowledged != 1 || r.Decided() != 1 || r.Precision == nil || *r.Precision != 1.0 {
		t.Errorf("acknowledged, decided, precision = %d, %d, %v, want 1, 1, 1.0", r.Acknowledged, r.Decided(), r.Precision)
	}
}

func TestPrecisionLastBotDispositionDecidesAndLeftOpenDecidesNothing(t *testing.T) {
	f := newPrecisionFixture()
	root := f.finding("vanilla-rails-philosophy")
	f.reply(root, leftOpenReply)
	f.reply(root, rebuttedReply)
	f.reply(root, fixedReply)
	f.reply(f.finding("vanilla-rails-philosophy"), leftOpenReply)

	r := f.row(t, "vanilla-rails-philosophy")
	if got := []int{r.Findings, r.TruePositive, r.FalsePositive, r.Open}; !reflect.DeepEqual(got, []int{2, 1, 0, 1}) {
		t.Errorf("findings, TP, FP, open = %v, want [2 1 0 1]", got)
	}
}

func TestPrecisionPersonsReplyDecidesNothingEvenWithMarker(t *testing.T) {
	f := newPrecisionFixture()
	root := f.finding("pii-masking-cpf")
	f.replyAs(root, fixedMarker+"\nCopied the bot's marker.", "someone")
	f.replyAs(root, acknowledgmentMessage("rebutted"), "someone")

	r := f.row(t, "pii-masking-cpf")
	if got := []int{r.TruePositive, r.FalsePositive, r.Open}; !reflect.DeepEqual(got, []int{0, 0, 1}) {
		t.Errorf("TP, FP, open = %v, want [0 0 1]", got)
	}
}

func TestPrecisionUnmarkedThreadCountsByWhoResolvedIt(t *testing.T) {
	f := newPrecisionFixture()
	f.resolve(f.finding("money-column-types").ID, BotLogin)
	f.resolve(f.finding("money-column-types").ID, "codecanary-bot") // GraphQL's spelling
	f.resolve(f.finding("money-column-types").ID, "someone")
	f.states[f.finding("money-column-types").ID] = ThreadState{}
	f.finding("money-column-types")
	f.resolve(f.reply(f.finding("money-column-types"), fixedMarker).InReplyToID, BotLogin)

	r := f.row(t, "money-column-types")
	got := []int{r.Findings, r.TruePositive, r.FalsePositive, r.ResolvedByBot, r.ResolvedByPerson, r.Open}
	if want := []int{6, 1, 0, 2, 1, 2}; !reflect.DeepEqual(got, want) {
		t.Errorf("findings, TP, FP, by bot, by person, open = %v, want %v", got, want)
	}
}

func TestPrecisionOnlyBotFindingsInWindowCount(t *testing.T) {
	f := newPrecisionFixture()
	f.comment(findingBody("money-column-types"), "someone", 0, "2026-11-10T12:00:00Z")
	f.findingAt("money-column-types", "2026-10-31T23:59:59Z")
	f.findingAt("money-column-types", "2026-11-01T00:00:00Z")
	f.findingAt("money-column-types", "2026-11-15T00:00:00Z")
	f.findingAt("money-column-types", "2026-11-30T00:00:00Z")
	f.comment(findingMarkerPrefix+"not json"+reviewMarkerSuffix, BotLogin, 0, "2026-11-10T12:00:00Z")

	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	report := ComputePrecision(f.comments, precisionTestRules, f.states, since, until)
	if report.Rows[0].Rule != "money-column-types" || report.Rows[0].Findings != 2 {
		t.Errorf("first row = %s with %d findings, want money-column-types with 2", report.Rows[0].Rule, report.Rows[0].Findings)
	}
	if report.Total.Findings != 2 {
		t.Errorf("total findings = %d, want 2", report.Total.Findings)
	}
}

func TestPrecisionRowOrderAndFreeFormRowLast(t *testing.T) {
	f := newPrecisionFixture()
	f.reply(f.finding("advisory-lock-held-across-network-io"), fixedMarker)
	f.reply(f.finding("stale-doc-comment"), acknowledgmentMessage("rebutted"))
	f.finding("migration-safety")
	f.finding("migration-safety")
	f.finding("intent-delivered")
	f.finding("adr-conformance")

	report := f.report()
	var rules []string
	for _, r := range report.Rows {
		rules = append(rules, r.Rule)
	}
	if want := []string{"migration-safety", "adr-conformance", "intent-delivered", "api-conventions"}; !reflect.DeepEqual(rules[:4], want) {
		t.Errorf("first rows = %v, want %v", rules[:4], want)
	}
	sorted := append([]string{}, rules...)
	sort.Strings(sorted)
	wantAll := append(append([]string{}, precisionTestRules...), PrecisionOtherRule)
	sort.Strings(wantAll)
	if !reflect.DeepEqual(sorted, wantAll) {
		t.Errorf("rows = %v, want every configured rule and the free-form row", sorted)
	}
	other := report.Rows[len(report.Rows)-1]
	if got := []any{other.Rule, other.Findings, other.TruePositive, other.FalsePositive}; !reflect.DeepEqual(got, []any{PrecisionOtherRule, 2, 1, 1}) {
		t.Errorf("last row = %v, want the free-form row with 2 findings, 1 TP, 1 FP", got)
	}
	if r := f.row(t, "feature-flag-default-off"); r.Findings != 0 {
		t.Errorf("feature-flag-default-off findings = %d, want 0", r.Findings)
	}
}

func TestPrecisionMarkdownAndFewCases(t *testing.T) {
	f := newPrecisionFixture()
	for range 9 {
		f.reply(f.finding("api-conventions"), fixedMarker)
	}
	for range 3 {
		f.reply(f.finding("api-conventions"), acknowledgmentMessage("rebutted"))
	}
	for range 9 {
		f.reply(f.finding("structured-logging-only"), fixedMarker)
	}
	f.finding("pii-masking-cpf")

	report := ComputePrecision(f.comments, []string{"api-conventions", "structured-logging-only", "pii-masking-cpf"}, f.states, time.Time{}, time.Time{})
	want := "| Rule | Findings | True positives | False positives | Precision | Acknowledged | Resolved by the bot, no marker | Resolved by a person, no marker | Open |\n" +
		"|---|---:|---:|---:|---:|---:|---:|---:|---:|\n" +
		"| api-conventions | 12 | 9 | 3 | 75% | 0 | 0 | 0 | 0 |\n" +
		"| structured-logging-only | 9 | 9 | 0 | 100% † | 0 | 0 | 0 | 0 |\n" +
		"| pii-masking-cpf | 1 | 0 | 0 | — | 0 | 0 | 0 | 1 |\n" +
		"| other findings (no configured rule) | 0 | 0 | 0 | — | 0 | 0 | 0 | 0 |\n" +
		"| all findings | 22 | 18 | 3 | 86% | 0 | 0 | 0 | 1 |\n" +
		"\n" +
		"Precision counts only the threads with a true- or false-positive marker, which are not a random sample: " +
		"a thread the bot resolves without a marker counts as neither.\n" +
		"† fewer than 10 decided findings: reported, not a basis for a gate.\n"
	if got := report.Markdown(); got != want {
		t.Errorf("Markdown() =\n%s\nwant\n%s", got, want)
	}

	out, err := report.JSON()
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Rows []struct {
			Rule      string   `json:"rule"`
			Precision *float64 `json:"precision"`
			FewCases  bool     `json:"few_cases"`
		} `json:"rows"`
		Total struct {
			Findings  int      `json:"findings"`
			Precision *float64 `json:"precision"`
		} `json:"total"`
	}
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Rows[0].FewCases || !decoded.Rows[1].FewCases {
		t.Errorf("few_cases = %v, %v, want false, true", decoded.Rows[0].FewCases, decoded.Rows[1].FewCases)
	}
	if decoded.Rows[0].Precision == nil || *decoded.Rows[0].Precision != 0.75 || decoded.Rows[2].Precision != nil {
		t.Errorf("precision = %v, %v, want 0.75, null", decoded.Rows[0].Precision, decoded.Rows[2].Precision)
	}
	if decoded.Total.Findings != 22 || decoded.Total.Precision == nil || *decoded.Total.Precision != 0.857 {
		t.Errorf("total = %d findings, precision %v, want 22, 0.857", decoded.Total.Findings, decoded.Total.Precision)
	}
}

func TestPrecisionTenDecidedFindingsAreEnough(t *testing.T) {
	f := newPrecisionFixture()
	for range 10 {
		f.reply(f.finding("api-conventions"), rebuttedReply)
	}

	r := f.row(t, "api-conventions")
	if r.Decided() != 10 || r.FewCases {
		t.Errorf("decided, few cases = %d, %v, want 10, false", r.Decided(), r.FewCases)
	}
}

func TestPrecisionReviewRejectingTheReplyLeavesTheFindingUndecided(t *testing.T) {
	f := newPrecisionFixture()
	refuted := f.finding("intent-delivered")
	f.reply(refuted, notAppliedReply)
	f.reply(refuted, rejectedReplyMessage("the code still drops the value"))
	f.resolve(refuted.ID, "someone")
	rebutted := f.finding("intent-delivered")
	f.reply(rebutted, rebuttedReply)
	f.reply(rebutted, rejectedReplyMessage(""))
	// A rejection settles nothing either way: a later disposition decides.
	fixedLater := f.finding("intent-delivered")
	f.reply(fixedLater, notAppliedReply)
	f.reply(fixedLater, rejectedReplyMessage(""))
	f.reply(fixedLater, fixedReply)

	r := f.row(t, "intent-delivered")
	got := []int{r.Findings, r.TruePositive, r.FalsePositive, r.ResolvedByPerson, r.Open}
	if want := []int{3, 1, 0, 1, 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("findings, TP, FP, by person, open = %v, want %v", got, want)
	}
}

func TestPrecisionOtherMarkersDecideNothing(t *testing.T) {
	for _, body := range []string{
		acknowledgmentMessage("dismissed"),
		acknowledgmentMessage("unknown"),
		legacyAckPrefix + "rebutted" + reviewMarkerSuffix + "\nAuthor provided a technical rebuttal.",
		leftOpenReply,
		rejectedReplyMessage(""),
	} {
		f := newPrecisionFixture()
		f.reply(f.finding("api-conventions"), body)
		r := f.row(t, "api-conventions")
		if r.Open != 1 || r.Findings != 1 {
			t.Errorf("reply %q: findings %d, open %d, want 1 and 1", body, r.Findings, r.Open)
		}
	}
}

func TestPrecisionLatestReplyDecidesWhateverTheListOrder(t *testing.T) {
	f := newPrecisionFixture()
	root := f.finding("api-conventions")
	// Listed newest first: the rebuttal at 12:05 comes after the fix at 12:01.
	rebuttal := f.reply(root, rebuttedReply)
	rebuttal.CreatedAt = "2026-11-10T12:05:00Z"
	fix := f.reply(root, fixedReply)
	fix.CreatedAt = "2026-11-10T12:01:00Z"
	f.comments = []PRReviewComment{root, rebuttal, fix}

	r := f.row(t, "api-conventions")
	if r.TruePositive != 0 || r.FalsePositive != 1 {
		t.Errorf("TP, FP = %d, %d, want 0, 1", r.TruePositive, r.FalsePositive)
	}
}

func TestPrecisionFirstMarkerInAReplyDecides(t *testing.T) {
	f := newPrecisionFixture()
	f.reply(f.finding("api-conventions"), fixedMarker+"\n"+rebuttedReply)
	f.reply(f.finding("api-conventions"), leftOpenReply+"\n"+fixedMarker)

	r := f.row(t, "api-conventions")
	got := []int{r.TruePositive, r.FalsePositive, r.Open}
	if want := []int{1, 0, 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("TP, FP, open = %v, want %v", got, want)
	}
}

func TestPrecisionRoundsHalfUpFromTheCounts(t *testing.T) {
	r := PrecisionRow{TruePositive: 201, FalsePositive: 199} // 0.5025
	r.finish()
	if r.Precision == nil || *r.Precision != 0.503 {
		t.Errorf("precision = %v, want 0.503", r.Precision)
	}
	if got := precisionCell(r); got != "50%" {
		t.Errorf("cell = %q, want 50%%", got)
	}
	r = PrecisionRow{TruePositive: 1, FalsePositive: 7} // 12.5%
	r.finish()
	if got := precisionCell(r); got != "13% †" {
		t.Errorf("cell = %q, want 13%% †", got)
	}
}

func TestPrecisionFindingsByAnotherLoginAreSkippedAndReported(t *testing.T) {
	f := newPrecisionFixture()
	f.comment(findingBody("api-conventions"), "maintainer", 0, "2026-11-10T12:00:00Z")
	f.comment(findingBody("api-conventions"), "maintainer", 0, "2026-11-10T12:00:00Z")
	f.finding("api-conventions")
	f.comment("a plain review comment", "maintainer", 0, "2026-11-10T12:00:00Z")

	report := f.report()
	if report.Total.Findings != 1 {
		t.Errorf("total findings = %d, want 1", report.Total.Findings)
	}
	if want := map[string]int{"maintainer": 2}; !reflect.DeepEqual(report.SkippedAuthors, want) {
		t.Errorf("skipped = %v, want %v", report.SkippedAuthors, want)
	}
}
