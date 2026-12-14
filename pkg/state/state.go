// Package state persists a sidecar record of prior fo runs and classifies
// the current run's findings against that history. The on-disk file is
// .fo/last-run.json by default, keyed by the stable fingerprint defined
// in pkg/fingerprint. History slots (≥2 prior runs) live in the schema
// from day one so that flake detection — which needs a resolved-then-new
// transition across two boundaries — does not force a later schema
// rewrite.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/dkoosis/fo/internal/boundread"
	"github.com/dkoosis/fo/pkg/report"
)

// SchemaVersion is the on-disk envelope version. Bumped only on a
// breaking shape change; readers reject unknown versions.
//
// Version 2 added Run.Tool: history is kept and compared per tool, and a
// version-1 file (whose runs carry no tool) is read as a fresh start.
const SchemaVersion = 2

// sidecarMaxBytes caps the size of any single sidecar file we read.
// 16 MiB is well above any plausible run history; the cap is here to
// prevent a planted .fo/last-run.json (or metrics-history.json) from
// OOM'ing fo.
const sidecarMaxBytes = 16 << 20

// MaxHistory bounds the number of prior runs kept for each tool. Two is
// the minimum needed for flake detection (resolved at t-1, new at t,
// requires t-2 to confirm the prior occurrence). Three gives one slot
// of slack so a single transient run between two real states does not
// blow away the signal.
const MaxHistory = 3

// maxRuns bounds the whole file across tools, so a stream of distinct
// tool names cannot grow the sidecar without limit. Sixteen tools at
// MaxHistory each is well past any real make qa.
const maxRuns = MaxHistory * 16

// DefaultPath is the relative sidecar location used when --state-file
// is not supplied. Kept for compatibility with callers that record the
// resolved path; new code should prefer Path() so FO_STATE_DIR is honored.
const DefaultPath = ".fo/last-run.json"

// Dir returns the directory holding fo's sidecar files. Honors
// FO_STATE_DIR so test runs (and users with non-standard layouts) can
// redirect every sidecar — last-run.json, metrics-history.json, and
// any future addition — through one knob.
func Dir() string {
	if d := os.Getenv("FO_STATE_DIR"); d != "" {
		return d
	}
	return ".fo"
}

// stateStore groups the resolved state directory with the
// parent-directory fsync hook used by durable (atomic) writes. Before
// this type existed, that hook was a package-level var (`syncDir`) that
// tests mutated directly to inject a fake, which forced those tests to
// run serially (a parallel test could observe another test's fake).
// Every path-deriving free function (Path, MetricsHistoryPath,
// RunLogPath, SnapshotPath) and every durable-write free
// function (Save, SaveRunLog, SaveSnapshot, SaveFullLog) is a thin
// wrapper over a stateStore method, so a caller that needs to inject
// behavior — tests, mainly — builds its own stateStore value instead of
// swapping package state.
type stateStore struct {
	dir     string
	syncDir func(dir string) error
}

// newStateStore builds the default stateStore: dir honors FO_STATE_DIR
// exactly like Dir(), and syncDir performs a real parent-directory
// fsync via fsyncDir.
func newStateStore() stateStore {
	return stateStore{dir: Dir(), syncDir: fsyncDir}
}

func (s stateStore) path() string               { return filepath.Join(s.dir, "last-run.json") }
func (s stateStore) metricsHistoryPath() string { return filepath.Join(s.dir, "metrics-history.json") }

// Path returns the resolved last-run sidecar path.
func Path() string { return newStateStore().path() }

// MetricsHistoryPath returns the resolved metrics-history sidecar path.
func MetricsHistoryPath() string { return newStateStore().metricsHistoryPath() }

// File is the top-level on-disk envelope. Versioned so a future
// breaking change can refuse to read old files cleanly rather than
// silently corrupting state.
type File struct {
	Version int   `json:"version"`
	Runs    []Run `json:"runs"`
}

// Run is one persisted prior run. Findings is a fingerprint-keyed map
// from fingerprint to severity — the only fields the diff classifier
// needs. Tool is the producing tool (Report.Tool); the classifier
// compares a run only against earlier runs of the same tool. Tests tracks failing test outcomes (key = testKey, value =
// "fail"|"panic"|"build_error"); passing and skipped tests are absent.
type Run struct {
	GeneratedAt time.Time           `json:"generated_at"`
	Tool        string              `json:"tool,omitempty"`
	DataHash    string              `json:"data_hash,omitempty"`
	Findings    map[string]Severity `json:"findings"`
	Tests       map[string]string   `json:"tests,omitempty"`
}

// Severity is the persisted severity, copied from report.Severity. We
// keep our own alias so the sidecar shape does not move when the
// substrate adds severity levels.
type Severity string

const (
	SevError   Severity = "error"
	SevWarning Severity = "warning"
	SevNote    Severity = "note"
)

// errVersionSkew is returned by Load when the file's version does not
// match SchemaVersion. Callers treat this like a missing file and start
// fresh — there is no migration code by design. Unexported: no caller
// branches on it via errors.Is (unlike the sibling ErrDurabilityDegraded,
// which callers do check); it exists to distinguish "start fresh" logging
// from a parse failure inside this package's own tests.
var errVersionSkew = errors.New("state: schema version skew")

// Load reads the sidecar at path. Missing file returns (nil, nil) so
// the first run produces no diff. Malformed JSON or version skew
// returns a non-nil error so the caller can decide whether to overwrite
// or refuse; the CLI treats both as "start fresh".
func Load(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil //nolint:nilnil // missing file is not an error; callers treat (nil, nil) as "no prior state"
		}
		return nil, fmt.Errorf("state: open %s: %w", path, err)
	}
	defer f.Close()
	// Cap sidecar reads: a planted .fo/last-run.json must not OOM fo.
	// 16 MiB covers any plausible run history; beyond that, refuse.
	b, err := boundread.All(f, sidecarMaxBytes)
	if err != nil {
		return nil, fmt.Errorf("state: read %s: %w", path, err)
	}
	var file File
	if err := json.Unmarshal(b, &file); err != nil {
		return nil, fmt.Errorf("state: parse %s: %w", path, err)
	}
	if file.Version != SchemaVersion {
		return nil, errVersionSkew
	}
	return &file, nil
}

// ErrDurabilityDegraded is returned (wrapped) by Save when the atomic
// rename succeeded but the parent-directory fsync did not. The new
// state IS on disk, but a crash before the next directory flush could
// revert the rename and resurrect previously-resolved findings as new.
// Callers detect via errors.Is to distinguish from a true save failure
// (fo-1x0).
var ErrDurabilityDegraded = errors.New("state: durability degraded (parent dir not fsynced)")

// Save writes a File atomically: write to a tmp file in the same
// directory, fsync, then rename. The same-directory tmp keeps the
// rename on the same filesystem (POSIX atomic). fsync before rename
// guards against a power loss between write and rename leaving an
// empty/partial file in place.
//
// On parent-directory fsync failure (e.g. NFS, virtualized FS), Save
// returns an error wrapping ErrDurabilityDegraded — the data IS on
// disk, but durability is reduced. Callers should treat this as a
// warning rather than a hard failure (fo-1x0).
func Save(path string, f *File) error {
	return newStateStore().save(path, f)
}

// save encodes f as indented JSON via writeAtomic, using s's stateStore
// (dir is unused here since path is caller-supplied; syncDir is what a
// test overrides).
func (s stateStore) save(path string, f *File) error {
	return s.writeAtomic(path, ".last-run.*.tmp", f)
}

// writeAtomic encodes v as indented JSON via writeAtomicTo.
func (s stateStore) writeAtomic(path, tmpPattern string, v any) error {
	return s.writeAtomicTo(path, tmpPattern, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	})
}

// writeAtomicTo writes content to a temp file in path's directory via
// write, fsyncs it, then renames over path. tmpPattern is passed to
// os.CreateTemp. On parent-directory fsync failure it returns an error
// wrapping ErrDurabilityDegraded (data is on disk; durability reduced).
func (s stateStore) writeAtomicTo(path, tmpPattern string, write func(io.Writer) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("state: mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return fmt.Errorf("state: tempfile: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }

	if err := write(tmp); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("state: write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("state: fsync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("state: close tmp: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("state: rename: %w", err)
	}
	if err := s.syncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("%w: %w", ErrDurabilityDegraded, err)
	}
	return nil
}

// fsyncDir opens dir and calls Sync so the parent directory's metadata
// (including the rename above) is flushed to disk. This is the real
// implementation stateStore.syncDir points to outside tests; a test
// builds its own stateStore with a fake syncDir instead of swapping this
// out, so tests asserting fsync behavior stay parallel-safe.
func fsyncDir(dir string) error {
	d, err := os.Open(dir) // dir is the parent of a caller-provided sidecar path
	if err != nil {
		return fmt.Errorf("open state dir: %w", err)
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return fmt.Errorf("sync state dir: %w", err)
	}
	if err := d.Close(); err != nil {
		return fmt.Errorf("close state dir: %w", err)
	}
	return nil
}

// Reset removes the sidecar file. Missing file is not an error —
// `fo state reset` is idempotent.
func Reset(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("state: reset %s: %w", path, err)
	}
	return nil
}

// Append produces a new File with current pushed onto the front of
// Runs, keeping at most MaxHistory runs per tool and maxRuns overall.
// The newest run is at index 0; the oldest at index len-1. This ordering
// is load-bearing for the flake classifier, which inspects a tool's runs
// in temporal order.
func Append(prev *File, current Run) *File {
	out := &File{Version: SchemaVersion}
	all := []Run{current}
	if prev != nil {
		all = append(all, prev.Runs...)
	}
	perTool := make(map[string]int)
	for i := range all {
		if len(out.Runs) == maxRuns {
			break
		}
		if perTool[all[i].Tool] == MaxHistory {
			continue
		}
		perTool[all[i].Tool]++
		out.Runs = append(out.Runs, all[i])
	}
	return out
}

// testKey returns the canonical key for a test result: "pkg/TestName"
// when the test name is non-empty, or just "pkg" for package-level results.
func testKey(pkg, test string) string {
	if test == "" {
		return pkg
	}
	return pkg + "/" + test
}

// RunFromReport projects a report.Report onto the persisted Run shape.
// Only failing/panicking/build-error tests are stored in Tests; passing
// and skipped tests are absent (absence means pass-or-skip for diff purposes).
func RunFromReport(r *report.Report) Run {
	findings := make(map[string]Severity, len(r.Findings))
	for i := range r.Findings {
		f := &r.Findings[i]
		if f.Fingerprint == "" {
			continue
		}
		findings[f.Fingerprint] = severityFromReport(f.Severity)
	}
	var tests map[string]string
	for i := range r.Tests {
		tr := &r.Tests[i]
		switch tr.Outcome {
		case report.OutcomeFail, report.OutcomePanic, report.OutcomeBuildError:
			if tests == nil {
				tests = make(map[string]string)
			}
			tests[testKey(tr.Package, tr.Test)] = string(tr.Outcome)
		case report.OutcomePass, report.OutcomeSkip:
			// passing and skipped tests are not stored; absence means pass-or-skip
		}
	}
	ts := r.GeneratedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return Run{
		GeneratedAt: ts,
		Tool:        r.Tool,
		DataHash:    r.DataHash,
		Findings:    findings,
		Tests:       tests,
	}
}

func severityFromReport(s report.Severity) Severity {
	switch s {
	case report.SeverityError:
		return SevError
	case report.SeverityWarning:
		return SevWarning
	case report.SeverityNote:
		return SevNote
	default:
		return SevNote
	}
}

// severityRank orders severities so we can detect "increased" without
// hard-coding pair tables. Higher == worse.
func severityRank(s Severity) int {
	switch s {
	case SevError:
		return 3
	case SevWarning:
		return 2
	case SevNote:
		return 1
	default:
		return 0
	}
}
