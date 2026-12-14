package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dkoosis/fo/pkg/report"
)

const (
	errcheckName = "errcheck"
	fp1Name      = "fp1"
	fp2Name      = "fp2"
	aDotGo       = "a.go"
)

func TestStateReset_RemovesFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "last-run.json")
	if err := os.WriteFile(p, []byte(`{"version":1,"runs":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"state", "reset", flagStateFile, p}, bytes.NewReader(nil), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d, stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file should be gone, err=%v", err)
	}
}

func TestStateReset_MissingFileIsOK(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "absent.json")

	var stdout, stderr bytes.Buffer
	code := run([]string{"state", "reset", flagStateFile, p}, bytes.NewReader(nil), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d, stderr=%q", code, stderr.String())
	}
}

func TestState_RequiresSubcommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"state"}, bytes.NewReader(nil), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("want exit 2, got %d", code)
	}
}

func TestWriteDiffDetail_NilReport(t *testing.T) {
	var buf bytes.Buffer
	writeDiffDetail(&buf, nil)
	if buf.Len() != 0 {
		t.Fatalf("expected no output for nil report, got %q", buf.String())
	}
}

func TestWriteDiffDetail_NilDiff(t *testing.T) {
	var buf bytes.Buffer
	writeDiffDetail(&buf, &report.Report{})
	if buf.Len() != 0 {
		t.Fatalf("expected no output for nil diff, got %q", buf.String())
	}
}

func TestWriteDiffDetail_EmptyDiff(t *testing.T) {
	var buf bytes.Buffer
	writeDiffDetail(&buf, &report.Report{
		Diff: &report.DiffSummary{},
	})
	if buf.Len() != 0 {
		t.Fatalf("expected no output for empty diff, got %q", buf.String())
	}
}

func TestWriteDiffDetail_NewItems(t *testing.T) {
	r := &report.Report{
		Findings: []report.Finding{
			{Fingerprint: fp1Name, RuleID: errcheckName, File: "pkg/foo.go", Line: 42, Message: "error return ignored"},
		},
		Diff: &report.DiffSummary{
			New: []report.DiffItem{{Fingerprint: fp1Name, RuleID: errcheckName, File: "pkg/foo.go"}},
		},
	}
	var buf bytes.Buffer
	writeDiffDetail(&buf, r)
	out := buf.String()
	if !strings.Contains(out, "NEW (1)") {
		t.Errorf("missing NEW header: %q", out)
	}
	if !strings.Contains(out, "pkg/foo.go:42") {
		t.Errorf("missing file:line: %q", out)
	}
	if !strings.Contains(out, errcheckName) {
		t.Errorf("missing rule ID: %q", out)
	}
	if !strings.Contains(out, "error return ignored") {
		t.Errorf("missing message: %q", out)
	}
	if strings.Contains(out, "REGRESSED") {
		t.Errorf("unexpected REGRESSED section: %q", out)
	}
}

func TestWriteDiffDetail_RegressedItems(t *testing.T) {
	r := &report.Report{
		Findings: []report.Finding{
			{Fingerprint: fp2Name, RuleID: "gosec", File: "cmd/main.go", Line: 7, Message: "G304: file inclusion"},
		},
		Diff: &report.DiffSummary{
			Regressed: []report.DiffItem{{Fingerprint: fp2Name, RuleID: "gosec", File: "cmd/main.go"}},
		},
	}
	var buf bytes.Buffer
	writeDiffDetail(&buf, r)
	out := buf.String()
	if !strings.Contains(out, "REGRESSED (1)") {
		t.Errorf("missing REGRESSED header: %q", out)
	}
	if !strings.Contains(out, "cmd/main.go:7") {
		t.Errorf("missing file:line: %q", out)
	}
	if strings.Contains(out, "NEW") {
		t.Errorf("unexpected NEW section: %q", out)
	}
}

func TestWriteDiffDetail_BothNewAndRegressed(t *testing.T) {
	r := &report.Report{
		Findings: []report.Finding{
			{Fingerprint: fp1Name, RuleID: errcheckName, File: aDotGo, Line: 1, Message: "msg1"},
			{Fingerprint: fp2Name, RuleID: "gosec", File: "b.go", Line: 2, Message: "msg2"},
		},
		Diff: &report.DiffSummary{
			New:       []report.DiffItem{{Fingerprint: fp1Name}},
			Regressed: []report.DiffItem{{Fingerprint: fp2Name}},
		},
	}
	var buf bytes.Buffer
	writeDiffDetail(&buf, r)
	out := buf.String()
	if !strings.Contains(out, "NEW (1)") {
		t.Errorf("missing NEW header: %q", out)
	}
	if !strings.Contains(out, "REGRESSED (1)") {
		t.Errorf("missing REGRESSED header: %q", out)
	}
	newIdx := strings.Index(out, "NEW")
	regIdx := strings.Index(out, "REGRESSED")
	if newIdx > regIdx {
		t.Errorf("expected NEW before REGRESSED in output")
	}
}

func TestWriteDiffDetail_FingerprintMiss_Fallback(t *testing.T) {
	// DiffItem fingerprint not present in Findings → fallback to item.File + item.RuleID only.
	r := &report.Report{
		Findings: []report.Finding{},
		Diff: &report.DiffSummary{
			New: []report.DiffItem{{Fingerprint: "missing-fp", RuleID: "unused", File: "pkg/x.go"}},
		},
	}
	var buf bytes.Buffer
	writeDiffDetail(&buf, r)
	out := buf.String()
	if !strings.Contains(out, "pkg/x.go") {
		t.Errorf("missing fallback file: %q", out)
	}
	if !strings.Contains(out, "unused") {
		t.Errorf("missing fallback rule ID: %q", out)
	}
}

func TestRecordFullLog_CleanRunWritesLogWithoutNotice(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FO_STATE_DIR", dir)

	r := &report.Report{}
	var stderr bytes.Buffer
	recordFullLog(r, []byte("clean output"), stateOn, &stderr)

	if len(r.Notices) != 0 {
		t.Errorf("clean run should carry no notice, got %v", r.Notices)
	}
	got, err := os.ReadFile(filepath.Join(dir, "full.log"))
	if err != nil {
		t.Fatalf("ReadFile(full.log): %v", err)
	}
	if string(got) != "clean output" {
		t.Errorf("full.log = %q, want the input even on a clean run", got)
	}
}

func TestRecordFullLog_AppendsFullNotice(t *testing.T) {
	t.Setenv("FO_STATE_DIR", t.TempDir())

	r := &report.Report{Findings: []report.Finding{{RuleID: "unused", Message: "x"}}}
	var stderr bytes.Buffer
	recordFullLog(r, []byte("the complete original output"), stateOn, &stderr)

	if len(r.Notices) != 1 {
		t.Fatalf("expected one notice, got %v", r.Notices)
	}
	if !strings.HasPrefix(r.Notices[0], "full: ") {
		t.Errorf("notice should start with %q, got %q", "full: ", r.Notices[0])
	}
	path := strings.TrimPrefix(r.Notices[0], "full: ")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	if string(got) != "the complete original output" {
		t.Errorf("logged content = %q, want the full unfiltered input", got)
	}
}

func TestRecordFullLog_StateOffSkips(t *testing.T) {
	t.Setenv("FO_STATE_DIR", t.TempDir())

	r := &report.Report{}
	var stderr bytes.Buffer
	recordFullLog(r, []byte("data"), stateOff, &stderr)

	if len(r.Notices) != 0 {
		t.Fatalf("expected no notice with state off, got %v", r.Notices)
	}
}

func TestRun_AsFlag_FullLogPreservesRawInput(t *testing.T) {
	// --as coerces input for parsing (e.g. tally auto-wraps plain text),
	// but the full-log sidecar must still capture what was actually piped
	// in, not the coerced form fed to the parser (fo-w1f review).
	dir := t.TempDir()
	t.Setenv("FO_STATE_DIR", dir)

	raw := "main.go:10:2: unused variable x\n"
	var stdout, stderr bytes.Buffer
	code := run([]string{flagFormat, "json", "--as", "diag"}, strings.NewReader(raw), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d, stderr=%q", code, stderr.String())
	}

	got, err := os.ReadFile(filepath.Join(dir, "full.log"))
	if err != nil {
		t.Fatalf("ReadFile(full.log): %v", err)
	}
	if string(got) != raw {
		t.Errorf("full.log = %q, want raw pre-coercion input %q", got, raw)
	}
}

func TestRecordFullLog_WriteFailureRecordsNotice(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FO_STATE_DIR", filepath.Join(blocker, "sub"))

	r := &report.Report{}
	var stderr bytes.Buffer
	recordFullLog(r, []byte("data"), stateOn, &stderr)

	if len(r.Notices) != 1 {
		t.Fatalf("expected one notice, got %v", r.Notices)
	}
	if !strings.Contains(r.Notices[0], "save failed") {
		t.Errorf("notice should describe the save failure, got %q", r.Notices[0])
	}
}

func TestAttachDiff_SaveFailureRecordsNoticeAndReturnsErr(t *testing.T) {
	// Point state-file at a path whose parent cannot be created
	// (mkdir under a regular file → ENOTDIR). attachDiff must
	// classify, surface a Notice on the report, AND return the err
	// so --state-strict can escalate it.
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(blocker, "sub", "last-run.json")

	r := &report.Report{
		Findings: []report.Finding{
			{Fingerprint: fp1Name, RuleID: errcheckName, File: aDotGo, Line: 1, Severity: report.SeverityError, Message: "m"},
		},
	}
	var stderr bytes.Buffer
	err := attachDiff(r, statePath, stateOn, &stderr)
	if err == nil {
		t.Fatalf("expected save error, got nil")
	}
	if r.Diff == nil {
		t.Fatalf("expected diff still classified despite save failure")
	}
	if len(r.Notices) == 0 {
		t.Fatalf("expected at least one notice on report, got none")
	}
	if !strings.Contains(r.Notices[0], "stale") {
		t.Errorf("notice should warn about staleness, got %q", r.Notices[0])
	}
	if !strings.Contains(stderr.String(), "fo: state: save:") {
		t.Errorf("expected stderr warning, got %q", stderr.String())
	}
}

func TestWriteDiffDetail_EmitsNoticesEvenWithoutDiffItems(t *testing.T) {
	r := &report.Report{
		Diff:    &report.DiffSummary{},
		Notices: []string{"state: save failed (perm denied) — next run's diff classification may be stale"},
	}
	var buf bytes.Buffer
	writeDiffDetail(&buf, r)
	out := buf.String()
	if !strings.Contains(out, "NOTICES (1)") {
		t.Errorf("expected NOTICES header, got %q", out)
	}
	if !strings.Contains(out, "stale") {
		t.Errorf("expected notice text, got %q", out)
	}
}

func TestWriteDiffDetail_NilDiffStillEmitsNotices(t *testing.T) {
	r := &report.Report{Notices: []string{"state: save failed (x) — next run's diff classification may be stale"}}
	var buf bytes.Buffer
	writeDiffDetail(&buf, r)
	if !strings.Contains(buf.String(), "NOTICES (1)") {
		t.Errorf("expected NOTICES even when Diff nil, got %q", buf.String())
	}
}

func TestRun_StateStrictExitsTwoOnSaveFailure(t *testing.T) {
	// SARIF input + unwriteable state path → exit 2 under --state-strict.
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(blocker, "sub", "last-run.json")

	sarif := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"}},"results":[]}]}`
	var stdout, stderr bytes.Buffer
	code := run([]string{flagFormat, "json", flagStateFile, statePath, "--state-strict"},
		strings.NewReader(sarif), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("want exit 2, got %d (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "notices") {
		t.Errorf("expected JSON notices field in stdout, got %q", stdout.String())
	}
}

func TestWriteDiffDetail_LineZero_NoColon(t *testing.T) {
	// Line=0 means no line info — loc should be just the file path, no ":0" suffix.
	r := &report.Report{
		Findings: []report.Finding{
			{Fingerprint: fp1Name, RuleID: "revive", File: "pkg/foo.go", Line: 0, Message: "missing comment"},
		},
		Diff: &report.DiffSummary{
			New: []report.DiffItem{{Fingerprint: fp1Name}},
		},
	}
	var buf bytes.Buffer
	writeDiffDetail(&buf, r)
	out := buf.String()
	if strings.Contains(out, "pkg/foo.go:0") {
		t.Errorf("line=0 should not produce ':0' suffix: %q", out)
	}
	if !strings.Contains(out, "pkg/foo.go") {
		t.Errorf("missing file in output: %q", out)
	}
}

// TestRun_DiffComparesAgainstSameToolsLastRun runs lint SARIF, then go
// test JSON, then the same SARIF through one state file. The third run
// must compare against the first, not the go test run between them: its
// unchanged findings are persistent, never flaky, and the go test run
// resolves no lint findings.
func TestRun_DiffComparesAgainstSameToolsLastRun(t *testing.T) {
	sarifIn, err := os.ReadFile(fixturesRoot + "/golangci/issues.input.sarif")
	if err != nil {
		t.Fatal(err)
	}
	testIn, err := os.ReadFile("testdata/demo/gotest-clean.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("FO_STATE_DIR", dir)
	stateFile := filepath.Join(dir, "last-run.json")

	diffOf := func(in []byte) report.DiffSummary {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run([]string{flagFormat, formatJSON, flagStateFile, stateFile}, bytes.NewReader(in), &stdout, &stderr)
		if code != 0 && code != 1 {
			t.Fatalf("exit %d, stderr=%q", code, stderr.String())
		}
		var r report.Report
		if err := json.Unmarshal(stdout.Bytes(), &r); err != nil {
			t.Fatalf("decode json: %v\n%s", err, stdout.String())
		}
		if r.Diff == nil {
			t.Fatalf("no diff in output:\n%s", stdout.String())
		}
		return *r.Diff
	}

	first := diffOf(sarifIn)
	if len(first.New) == 0 {
		t.Fatalf("fixture yields no findings; want some new on the first run")
	}
	if between := diffOf(testIn); len(between.Resolved) != 0 {
		t.Errorf("go test run resolved %d lint findings; want 0", len(between.Resolved))
	}
	third := diffOf(sarifIn)
	if third.PersistentCount != len(first.New) || len(third.Flaky) != 0 || len(third.New) != 0 || len(third.Resolved) != 0 {
		t.Errorf("third run: persistent=%d flaky=%d new=%d resolved=%d; want persistent=%d and the rest 0",
			third.PersistentCount, len(third.Flaky), len(third.New), len(third.Resolved), len(first.New))
	}
}
