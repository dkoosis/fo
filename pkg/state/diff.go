package state

import (
	"cmp"
	"slices"

	"github.com/dkoosis/fo/pkg/report"
)

// Class is the diff classification of a single finding versus prior runs.
type Class string

const (
	ClassNew        Class = "new"
	ClassPersistent Class = "persistent"
	ClassResolved   Class = "resolved"
	ClassRegressed  Class = "regressed"
	ClassFlaky      Class = "flaky"
)

// Item is one classified entry in the diff envelope. Resolved entries
// carry the prior fingerprint+severity; new/regressed/persistent carry
// the current snapshot. Flaky entries reference the current finding
// (since a flaky finding is, by definition, present in the current run
// after having been resolved).
type Item struct {
	Fingerprint   string   `json:"fingerprint"`
	RuleID        string   `json:"rule_id,omitempty"`
	File          string   `json:"file,omitempty"`
	Severity      Severity `json:"severity"`
	PriorSeverity Severity `json:"prior_severity,omitempty"`
	Class         Class    `json:"class"`
}

// Diff is the classifier output, both the headline summary inputs and
// the structured envelope payload.
type Diff struct {
	New             []Item `json:"new"`
	Resolved        []Item `json:"resolved"`
	Regressed       []Item `json:"regressed"`
	Flaky           []Item `json:"flaky"`
	PersistentCount int    `json:"persistent_count"`

	// Persistent is the full persistent slice, omitted from JSON to keep
	// the envelope compact. Available for renderers that want the rows.
	Persistent []Item `json:"-"`

	// Test-outcome deltas. NewFailures are tests that transitioned from
	// passing to failing; FixedFailures transitioned from failing to passing;
	// FlakyTests match the resolved-then-new pattern across ≥2 prior runs.
	NewFailures   []Item `json:"new_failures"`
	FixedFailures []Item `json:"fixed_failures"`
	FlakyTests    []Item `json:"flaky_tests"`
}

// Classify compares a current report against the prior runs of the same
// tool (Report.Tool); runs of other tools in prev are ignored, so a make
// qa that alternates tools still sees each tool's findings persist. prev may be
// nil (no sidecar yet) — in that case every current finding is "new"
// and nothing is resolved or flaky.
//
// Flake detection requires at least two prior runs in history:
// the finding must be present at t-2, absent at t-1, and present at t.
// With fewer history slots flake is unreachable and the classifier
// degrades gracefully to new/persistent/resolved/regressed only.
func Classify(prev *File, current *report.Report) Diff {
	cur := RunFromReport(current)
	prior, older := priorRuns(prev, cur.Tool)
	byFP := indexFindings(current.Findings)

	var d Diff
	for fp, sev := range cur.Findings {
		classifyFinding(&d, fp, sev, byFP[fp], prior, older)
	}
	for fp, sev := range prior.Findings {
		if _, stillThere := cur.Findings[fp]; !stillThere {
			d.Resolved = append(d.Resolved, makeItem(fp, "", sev, ClassResolved, nil))
		}
	}

	d.PersistentCount = len(d.Persistent)
	sortItems(d.New)
	sortItems(d.Resolved)
	sortItems(d.Regressed)
	sortItems(d.Flaky)
	sortItems(d.Persistent)

	classifyTests(&d, prev, current)
	sortItems(d.NewFailures)
	sortItems(d.FixedFailures)
	sortItems(d.FlakyTests)
	return d
}

// classifyTests compares current test outcomes against prior history and
// populates d.NewFailures, d.FixedFailures, and d.FlakyTests.
func classifyTests(d *Diff, prev *File, current *report.Report) {
	curRun := RunFromReport(current)
	prior, older := priorRuns(prev, curRun.Tool)

	// New and flaky failures: tests failing now.
	for key, outcome := range curRun.Tests {
		_, wasFailing := prior.Tests[key]
		if wasFailing {
			continue // persistent failure — not new
		}
		if isTestFlaky(key, older) {
			d.FlakyTests = append(d.FlakyTests, makeTestItem(key, outcome, ClassFlaky))
		} else {
			d.NewFailures = append(d.NewFailures, makeTestItem(key, outcome, ClassNew))
		}
	}

	// Fixed failures: tests that were failing but are no longer.
	for key, outcome := range prior.Tests {
		if _, stillFailing := curRun.Tests[key]; !stillFailing {
			d.FixedFailures = append(d.FixedFailures, makeTestItem(key, outcome, ClassResolved))
		}
	}
}

// isTestFlaky reports whether a test key was failing in any older run,
// mirroring the findings flake pattern: absent at t-1, present at t-2+.
func isTestFlaky(key string, older []Run) bool {
	for _, r := range older {
		if _, ok := r.Tests[key]; ok {
			return true
		}
	}
	return false
}

// makeTestItem builds an Item from a test key ("pkg/TestName" or "pkg").
func makeTestItem(key, outcome string, c Class) Item {
	pkg, test := key, ""
	if i := len(key) - 1; i > 0 {
		for j := len(key) - 1; j >= 0; j-- {
			if key[j] == '/' {
				pkg = key[:j]
				test = key[j+1:]
				break
			}
		}
	}
	return Item{
		Fingerprint: key,
		RuleID:      test,
		File:        pkg,
		Severity:    Severity(outcome),
		Class:       c,
	}
}

// priorRuns extracts tool's immediate prior run and its older history
// from prev, skipping runs that other tools produced.
func priorRuns(prev *File, tool string) (prior Run, older []Run) {
	if prev == nil {
		return prior, nil
	}
	var same []Run
	for i := range prev.Runs {
		if prev.Runs[i].Tool == tool {
			same = append(same, prev.Runs[i])
		}
	}
	if len(same) > 0 {
		prior = same[0]
		older = same[1:]
	}
	return prior, older
}

// indexFindings builds a fingerprint→Finding map for O(1) lookup.
func indexFindings(findings []report.Finding) map[string]*report.Finding {
	m := make(map[string]*report.Finding, len(findings))
	for i := range findings {
		f := &findings[i]
		if f.Fingerprint != "" {
			m[f.Fingerprint] = f
		}
	}
	return m
}

// classifyFinding places a single current finding into the appropriate Diff bucket.
func classifyFinding(d *Diff, fp string, sev Severity, f *report.Finding, prior Run, older []Run) {
	priorSev, hadPrior := prior.Findings[fp]
	switch {
	case !hadPrior:
		if isFlaky(fp, older) {
			d.Flaky = append(d.Flaky, makeItem(fp, sev, "", ClassFlaky, f))
		} else {
			d.New = append(d.New, makeItem(fp, sev, "", ClassNew, f))
		}
	case severityRank(sev) > severityRank(priorSev):
		d.Regressed = append(d.Regressed, makeItem(fp, sev, priorSev, ClassRegressed, f))
	default:
		d.Persistent = append(d.Persistent, makeItem(fp, sev, priorSev, ClassPersistent, f))
	}
}

// isFlaky reports whether a fingerprint absent from the immediate prior
// run was present in any older run. The "resolved-then-new" pattern
// across ≥2 runs is the minimum signal — we don't try to distinguish
// gradations of flakiness here.
func isFlaky(fp string, older []Run) bool {
	for _, r := range older {
		if _, ok := r.Findings[fp]; ok {
			return true
		}
	}
	return false
}

func makeItem(fp string, sev, prior Severity, c Class, f *report.Finding) Item {
	it := Item{
		Fingerprint:   fp,
		Severity:      sev,
		PriorSeverity: prior,
		Class:         c,
	}
	if f != nil {
		it.RuleID = f.RuleID
		it.File = f.File
	}
	return it
}

func sortItems(items []Item) {
	slices.SortStableFunc(items, func(a, b Item) int {
		return cmp.Or(
			cmp.Compare(a.RuleID, b.RuleID),
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.Fingerprint, b.Fingerprint),
		)
	})
}
