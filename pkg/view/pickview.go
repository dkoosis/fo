package view

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/dkoosis/fo/pkg/report"
)

// Thresholds locked at fo-7f5 design pass; tuning happens against real
// fixtures, not by editing renderers.
const (
	leaderboardMinTotal = 6
	// leaderboardHeadShare: post-aggregation distributions concentrate;
	// threshold tuned 2026-04-27 against fo-abv invariants.
	leaderboardHeadShare   = 0.70
	smallMultiplesMinGroup = 3
	smallMultiplesMinItems = 2
	groupedMinCount        = 10
	alertErrorThreshold    = 1
)

// Mode hints the audience for the picked view. ModeHuman (default) may
// pick visual aggregates (Leaderboard, SmallMultiples) that condense
// many findings into a chart. ModeLLM skips those — an LLM consumer
// needs file:line per finding, not a bar chart — and falls through to
// Grouped or Bullet, which carry the full data.
type Mode int

const (
	ModeHuman Mode = iota
	ModeLLM
)

// Bucket labels used in summary chrome (delta buckets, severity counters).
const (
	labelErr  = "err"
	labelWarn = "warn"
	labelNote = "note"
	labelFail = "fail"
)

// PickViewMode selects a ViewSpec from a Report for the audience mode.
// Pure and deterministic: branches are evaluated in fixed priority order
// so the same Report always yields the same shape. Delta wraps the inner
// pick when Diff is present and at least one severity bucket moved.
func PickViewMode(r report.Report, mode Mode) ViewSpec {
	return PickViewModeWithExpand(r, mode, expandSet{})
}

// PickViewModeWithExpand is PickViewMode plus an --expand set that controls
// cluster collapse/expand in human mode. LLM mode always shows full members.
func PickViewModeWithExpand(r report.Report, mode Mode, expand expandSet) ViewSpec {
	inner := pickInner(r, mode, expand)
	if r.Diff != nil {
		buckets := deltaBuckets(r, r.Diff)
		if hasNonZero(buckets) {
			return Delta{Inner: inner, Buckets: buckets, Headline: r.Diff.Headline}
		}
	}
	return inner
}

func pickInner(r report.Report, mode Mode, expand expandSet) ViewSpec {
	if IsClean(r) {
		return Clean{Message: "no findings"}
	}
	if h, ok := pickHeadline(r); ok {
		return h
	}
	if a, ok := pickAlert(r); ok {
		return a
	}
	if mode != ModeLLM {
		if lb, ok := pickLeaderboard(r); ok {
			return lb
		}
		if sm, ok := pickSmallMultiples(r); ok {
			return sm
		}
	}
	if g, ok := pickGrouped(r); ok {
		return g
	}
	return pickBullet(r, mode, expand)
}

// IsClean reports whether r has no findings and no test outside pass or
// skip — the report the renderer shows as "no findings".
func IsClean(r report.Report) bool {
	if len(r.Findings) > 0 {
		return false
	}
	for i := range r.Tests {
		t := &r.Tests[i]
		if t.Outcome != report.OutcomePass && t.Outcome != report.OutcomeSkip {
			return false
		}
	}
	return true
}

func pickHeadline(r report.Report) (Headline, bool) {
	for i := range r.Tests {
		t := &r.Tests[i]
		if t.Outcome == report.OutcomePanic {
			return Headline{
				Title:  "PANIC",
				Detail: panicDetail(*t),
				Body:   panicBody(t.Output),
			}, true
		}
	}
	if buildErrorOnly(r) {
		t := r.Tests[0]
		return Headline{
			Title:  "BUILD FAILED",
			Detail: t.Package,
			Body:   buildErrorBody(t.Output),
		}, true
	}
	return Headline{}, false
}

func panicDetail(t report.TestResult) string {
	if t.Test != "" {
		return fmt.Sprintf("%s.%s", t.Package, t.Test)
	}
	return t.Package
}

// panicBody extracts the panic message and the first user-code stack
// frame from raw test output. Frames in /testing/, /runtime/, or
// belonging to the testing/runtime packages are skipped so the LLM
// reader sees the user's call site instead of harness scaffolding.
func panicBody(output string) []string {
	if output == "" {
		return nil
	}
	lines := strings.Split(output, "\n")
	var msg, frame string
	for i, ln := range lines {
		trim := strings.TrimSpace(ln)
		if msg == "" && strings.HasPrefix(trim, "panic:") {
			msg = trim
			continue
		}
		if frame == "" && msg != "" && isUserFrame(trim) && i+1 < len(lines) {
			loc := strings.TrimSpace(lines[i+1])
			loc = stripFramePC(loc)
			if loc != "" {
				frame = loc
			}
		}
	}
	out := make([]string, 0, 2)
	if msg != "" {
		out = append(out, msg)
	}
	if frame != "" {
		out = append(out, "at "+frame)
	}
	return out
}

func isUserFrame(funcLine string) bool {
	if funcLine == "" || !strings.Contains(funcLine, "(") {
		return false
	}
	switch {
	case strings.HasPrefix(funcLine, "testing."),
		strings.HasPrefix(funcLine, "runtime."),
		strings.HasPrefix(funcLine, "panic("),
		strings.HasPrefix(funcLine, "created by testing"):
		return false
	}
	return true
}

// stripFramePC removes the trailing " +0x..." program counter from a
// stack-frame source line so the LLM-facing output stays stable across
// builds. "src/foo.go:12 +0x2c" → "src/foo.go:12".
func stripFramePC(s string) string {
	if i := strings.LastIndex(s, " +0x"); i > 0 {
		return s[:i]
	}
	return s
}

// buildErrorBody returns the first non-empty line of build output —
// typically "file:line:col: msg", which is what the user needs to fix.
func buildErrorBody(output string) []string {
	for ln := range strings.SplitSeq(output, "\n") {
		trim := strings.TrimSpace(ln)
		if trim == "" || strings.HasPrefix(trim, "# ") {
			continue
		}
		return []string{trim}
	}
	return nil
}

// buildErrorOnly: at least one build_error and no other failure modes.
func buildErrorOnly(r report.Report) bool {
	if len(r.Findings) > 0 || len(r.Tests) == 0 {
		return false
	}
	sawBuild := false
	for i := range r.Tests {
		switch r.Tests[i].Outcome {
		case report.OutcomeBuildError:
			sawBuild = true
		case report.OutcomeFail, report.OutcomePanic:
			return false
		case report.OutcomePass, report.OutcomeSkip:
			// not a build-error-only condition
		}
	}
	return sawBuild
}

func pickAlert(r report.Report) (Alert, bool) {
	// Single-error breach — one finding deserves a one-line alert
	// rather than a list. Uses count==1 to avoid stealing from Bullet.
	if len(r.Findings) == alertErrorThreshold && len(r.Tests) == 0 {
		f := r.Findings[0]
		return Alert{
			Severity: f.Severity,
			Prefix:   alertPrefix(f.Severity),
			Value:    f.Message,
			Detail:   fmt.Sprintf("%s:%d", f.File, f.Line),
		}, true
	}
	return Alert{}, false
}

func alertPrefix(s report.Severity) string {
	switch s {
	case report.SeverityError:
		return "ERROR"
	case report.SeverityWarning:
		return "WARNING"
	case report.SeverityNote:
		return "NOTE"
	default:
		return "NOTE"
	}
}

func pickLeaderboard(r report.Report) (Leaderboard, bool) {
	if len(r.Findings) < leaderboardMinTotal {
		return Leaderboard{}, false
	}

	// Aggregate by label — one row per distinct label, summing scores.
	// Findings with the same RuleID would otherwise emit N visually
	// identical rows (see fo-abv).
	agg := map[string]float64{}
	order := []string{}
	var total float64
	for i := range r.Findings {
		f := &r.Findings[i]
		v := f.Score
		if v <= 0 {
			v = 1
		}
		label := lbLabel(*f)
		if _, seen := agg[label]; !seen {
			order = append(order, label)
		}
		agg[label] += v
		total += v
	}

	// A one-row leaderboard says nothing a bullet can't say better.
	if len(agg) < 2 {
		return Leaderboard{}, false
	}

	rows := make([]LbRow, 0, len(agg))
	for _, label := range order {
		rows = append(rows, LbRow{Label: label, Value: agg[label]})
	}
	slices.SortStableFunc(rows, func(a, b LbRow) int { return cmp.Compare(b.Value, a.Value) })

	head := min(3, len(rows))
	var headSum float64
	for i := range head {
		headSum += rows[i].Value
	}
	if total == 0 || headSum/total < leaderboardHeadShare {
		return Leaderboard{}, false
	}
	return Leaderboard{Rows: rows, Total: total}, true
}

func lbLabel(f report.Finding) string {
	if f.RuleID != "" {
		return f.RuleID
	}
	return f.Message
}

func pickSmallMultiples(r report.Report) (SmallMultiples, bool) {
	groups := groupFindingsByPackage(r.Findings)
	if len(groups) < smallMultiplesMinGroup {
		return SmallMultiples{}, false
	}
	for _, items := range groups {
		if len(items) < smallMultiplesMinItems {
			return SmallMultiples{}, false
		}
	}
	keys := sortedKeys(groups)
	cells := make([]MultipleCell, 0, len(keys))
	for _, k := range keys {
		cells = append(cells, MultipleCell{
			Label:    k,
			Counters: severityCounters(groups[k]),
		})
	}
	return SmallMultiples{Cells: cells}, true
}

func groupFindingsByPackage(fs []report.Finding) map[string][]report.Finding {
	out := make(map[string][]report.Finding)
	for i := range fs {
		key := packageOf(fs[i].File)
		out[key] = append(out[key], fs[i])
	}
	return out
}

// packageOf reduces a file path to its directory, our proxy for
// "package" without parsing Go source.
func packageOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[:i]
		}
	}
	return "."
}

func sortedKeys(m map[string][]report.Finding) []string {
	return slices.Sorted(maps.Keys(m))
}

func severityCounters(fs []report.Finding) []Counter {
	var e, w, n int
	for i := range fs {
		switch fs[i].Severity {
		case report.SeverityError:
			e++
		case report.SeverityWarning:
			w++
		case report.SeverityNote:
			n++
		}
	}
	out := make([]Counter, 0, 3)
	if e > 0 {
		out = append(out, Counter{Severity: report.SeverityError, Label: labelErr, Value: e})
	}
	if w > 0 {
		out = append(out, Counter{Severity: report.SeverityWarning, Label: labelWarn, Value: w})
	}
	if n > 0 {
		out = append(out, Counter{Severity: report.SeverityNote, Label: labelNote, Value: n})
	}
	return out
}

func pickGrouped(r report.Report) (Grouped, bool) {
	if len(r.Findings) <= groupedMinCount {
		return Grouped{}, false
	}
	bySev := map[report.Severity][]BulletItem{}
	for i := range r.Findings {
		f := &r.Findings[i]
		bySev[f.Severity] = append(bySev[f.Severity], findingItem(*f))
	}
	order := []report.Severity{report.SeverityError, report.SeverityWarning, report.SeverityNote}
	sections := make([]GroupedSection, 0, len(order))
	for _, s := range order {
		if items := bySev[s]; len(items) > 0 {
			sections = append(sections, GroupedSection{Label: string(s), Items: items})
		}
	}
	return Grouped{Sections: sections}, true
}

func pickBullet(r report.Report, mode Mode, expand expandSet) Bullet {
	items := make([]BulletItem, 0, len(r.Findings)+len(r.Tests))
	for i := range r.Findings {
		items = append(items, findingItem(r.Findings[i]))
	}
	clustered, singletons := partitionTests(r.Tests)
	// A test whose ClusterID names no Cluster would otherwise vanish:
	// render it as a singleton instead.
	singletons = append(singletons, orphanedClusterMembers(r.Tests, r.Clusters)...)
	// Iterate Report.Clusters order (set by pkg/cluster: member-count desc, ID asc).
	for _, c := range r.Clusters {
		members := clustered[c.ID]
		if len(members) == 0 {
			continue
		}
		visible := members
		if mode == ModeHuman && !expand.wants(c.ID) {
			visible = members[:1] // collapsed: just the rep
		}
		cr := &ClusterRender{
			ID:      c.ID,
			Header:  clusterHeader(c, len(members), mode),
			Members: visible,
			Total:   len(members),
		}
		if mode == ModeLLM {
			cr.LLMMode = true
			if shared, ok := sharedOutput(members); ok {
				cr.SharedOutput = shared
				cr.UsesSharedRow = true
			}
		}
		items = append(items, BulletItem{Cluster: cr})
	}
	for i := range singletons {
		items = append(items, testItem(singletons[i]))
	}
	return Bullet{Items: items}
}

func findingItem(f report.Finding) BulletItem {
	return BulletItem{
		Severity:   f.Severity,
		ID:         f.ID,
		Label:      f.Message,
		Value:      fmt.Sprintf("%s:%d", f.File, f.Line),
		FixCommand: f.FixCommand,
	}
}

func testItem(t report.TestResult) BulletItem {
	label := t.Test
	if label == "" {
		label = t.Package
	}
	return BulletItem{
		Outcome:    t.Outcome,
		ID:         t.ID,
		Label:      label,
		Value:      t.Package,
		FixCommand: t.FixCommand,
	}
}

// deltaBuckets summarises change vs prior across the standard buckets.
// Direction is derived from Diff classification (New/Resolved/Regressed
// per severity); the fail bucket is always 0-direction because state
// does not persist test outcomes — the bucket stays for layout symmetry.
func deltaBuckets(cur report.Report, d *report.DiffSummary) []DeltaBucket {
	curE, curW, curN := severityCounts(cur.Findings)
	curF := failCount(cur.Tests)
	dE := severityDelta(d, report.SeverityError)
	dW := severityDelta(d, report.SeverityWarning)
	dN := severityDelta(d, report.SeverityNote)
	return []DeltaBucket{
		{Label: labelErr, Count: curE, Direction: sign(dE)},
		{Label: labelWarn, Count: curW, Direction: sign(dW)},
		{Label: labelNote, Count: curN, Direction: sign(dN)},
		{Label: labelFail, Count: curF, Direction: 0},
	}
}

func severityDelta(d *report.DiffSummary, sev report.Severity) int {
	delta := 0
	for _, it := range d.New {
		if it.Severity == sev {
			delta++
		}
	}
	for _, it := range d.Resolved {
		if it.Severity == sev {
			delta--
		}
	}
	for _, it := range d.Regressed {
		if it.Severity == sev {
			delta++
		}
		if it.PriorSeverity == sev {
			delta--
		}
	}
	return delta
}

func severityCounts(fs []report.Finding) (int, int, int) {
	var e, w, n int
	for i := range fs {
		switch fs[i].Severity {
		case report.SeverityError:
			e++
		case report.SeverityWarning:
			w++
		case report.SeverityNote:
			n++
		}
	}
	return e, w, n
}

func failCount(ts []report.TestResult) int {
	var c int
	for i := range ts {
		o := ts[i].Outcome
		if o == report.OutcomeFail || o == report.OutcomePanic || o == report.OutcomeBuildError {
			c++
		}
	}
	return c
}

func sign(n int) int {
	switch {
	case n > 0:
		return 1
	case n < 0:
		return -1
	default:
		return 0
	}
}

func hasNonZero(bs []DeltaBucket) bool {
	for _, b := range bs {
		if b.Direction != 0 {
			return true
		}
	}
	return false
}
