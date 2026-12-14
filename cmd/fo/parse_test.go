package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// TestParseToReport_TolerantTestJSONPrelude verifies that go test -json input
// preceded by a non-JSON banner/prelude is still parsed (rather than rejected
// as unrecognized). Regression test for fo-fnw.
func TestParseToReport_TolerantTestJSONPrelude(t *testing.T) {
	prelude := "Running tests in CI...\n"
	events := strings.Join([]string{
		`{"Time":"2026-04-27T12:00:00Z","Action":"run","Package":"foo","Test":"TestA"}`,
		`{"Time":"2026-04-27T12:00:01Z","Action":"pass","Package":"foo","Test":"TestA","Elapsed":0.01}`,
		`{"Time":"2026-04-27T12:00:01Z","Action":"pass","Package":"foo","Elapsed":0.01}`,
	}, "\n") + "\n"
	input := []byte(prelude + events)

	var stderr bytes.Buffer
	r, err := parseToReport(input, &stderr)
	if err != nil {
		t.Fatalf("parseToReport: %v", err)
	}
	if r == nil {
		t.Fatal("parseToReport returned nil report")
	}
	if want := "fo: warning"; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr should warn about malformed prelude lines; got: %q", stderr.String())
	}
}

// TestParseToReport_MalformedLinesSurfacedInNotices verifies that when go
// test -json input mixes valid events with malformed/truncated lines, the
// drop is visible on the Report itself (Notices), not just in a stderr
// warning a JSON consumer never sees. Regression class for #222/#239
// (fo-s38): a machine reading --format json output must not see a
// falsely-clean report when lines were silently skipped.
func TestParseToReport_MalformedLinesSurfacedInNotices(t *testing.T) {
	events := strings.Join([]string{
		`{"Time":"2026-04-27T12:00:00Z","Action":"run","Package":"foo","Test":"TestA"}`,
		`{"Time":"2026-04-27T12:00:01Z","Action":"pass","Package":"foo","Test":"TestA","Elapsed":0.01}`,
		`not-json-garbage`,
		`{"Time":"2026-04-27T12:00:01Z","Action":"pass","Package":"foo","Elapsed":0.01}`,
	}, "\n") + "\n"
	input := []byte(events)

	var stderr bytes.Buffer
	r, err := parseToReport(input, &stderr)
	if err != nil {
		t.Fatalf("parseToReport: %v", err)
	}
	if len(r.Notices) == 0 {
		t.Fatal("expected Report.Notices to record the malformed-line drop, got none")
	}
	found := false
	for _, n := range r.Notices {
		if strings.Contains(n, "malformed") {
			found = true
		}
	}
	if !found {
		t.Errorf("Notices %v should mention the malformed line drop", r.Notices)
	}
}

// TestParseToReport_GarbageStillRejected verifies that input which is neither
// SARIF, multiplex, nor go test -json (even tolerantly) still returns an error.
func TestParseToReport_GarbageStillRejected(t *testing.T) {
	input := []byte("just some random text\nwith no JSON at all\n")
	var stderr bytes.Buffer
	if _, err := parseToReport(input, &stderr); err == nil {
		t.Fatal("expected error for unrecognized input, got nil")
	}
}

// TestParseToReport_GarbageIncludesPreview verifies that the unrecognized
// input error includes a Go-quoted preview of the offending bytes so callers
// can self-diagnose without rerunning the producer (fo-g3y).
func TestParseToReport_GarbageIncludesPreview(t *testing.T) {
	input := []byte("just some random text\nwith no JSON at all\n")
	var stderr bytes.Buffer
	_, err := parseToReport(input, &stderr)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"first bytes:", `"just some random text`} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q should contain %q", msg, want)
		}
	}
}

// TestParseToReport_PreviewTruncated verifies that long inputs are truncated
// to ~80 bytes in the preview and labelled as such.
func TestParseToReport_PreviewTruncated(t *testing.T) {
	input := []byte(strings.Repeat("x", 500))
	var stderr bytes.Buffer
	_, err := parseToReport(input, &stderr)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "(truncated)") {
		t.Errorf("error should mark long input as truncated; got: %q", err.Error())
	}
}

// TestParseToReport_TruncatedTestJSONDiagnosed verifies that input which
// looks like go test -json but has only malformed/truncated JSON lines (so
// no events parse) returns a precise diagnostic mentioning the malformed
// count, rather than the generic 'unrecognized input'. Regression test for
// fo-6w5.
func TestParseToReport_TruncatedTestJSONDiagnosed(t *testing.T) {
	// Two truncated JSON lines — both fail to unmarshal, zero results aggregate.
	input := []byte(
		`{"Time":"2026-04-29T12:00:00Z","Action":"run","Package":"foo"` + "\n" +
			`{"Time":"2026-04-29T12:00:01Z","Action":"output` + "\n",
	)
	var stderr bytes.Buffer
	_, err := parseToReport(input, &stderr)
	if err == nil {
		t.Fatal("expected error for truncated JSON, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"go test -json", "failed to parse", "truncated"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q should contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "unrecognized input") {
		t.Errorf("truncated-stream input should not collapse to 'unrecognized input'; got: %q", msg)
	}
}

// TestParseToReport_LineDiagnosticsHint verifies that raw compiler-style
// line-diagnostic input (path:line:col: msg) gets a hint pointing at
// 'fo wrap diag' rather than the bare 'unrecognized input' error.
// Regression test for fo-tl4.
func TestParseToReport_LineDiagnosticsHint(t *testing.T) {
	input := []byte(
		"main.go:42:13: undefined: foo\n" +
			"pkg/x.go:7:2: missing return\n",
	)
	var stderr bytes.Buffer
	_, err := parseToReport(input, &stderr)
	if err == nil {
		t.Fatal("expected error for raw line-diag input, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"unrecognized input", "fo wrap diag", "line diagnostics"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q should contain %q", msg, want)
		}
	}
}

// TestParseToReport_NoHintForPureProse ensures the line-diag hint does
// not fire on input that lacks the file:line:col: shape — the heuristic
// should be conservative.
func TestParseToReport_NoHintForPureProse(t *testing.T) {
	input := []byte("just some random text\nwith no diagnostics shape\n")
	var stderr bytes.Buffer
	_, err := parseToReport(input, &stderr)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if strings.Contains(err.Error(), "fo wrap diag") {
		t.Errorf("hint should not fire on pure prose; got: %q", err.Error())
	}
}

// TestParseToReport_UnknownMultiplexFormat verifies that a delimiter with the
// expected shape but an unsupported format value yields a precise error
// (section index, offending line, supported formats, and a hint pointing at
// 'fo wrap diag') rather than the generic 'unrecognized input'. Regression
// test for fo-y2o.
func TestParseToReport_UnknownMultiplexFormat(t *testing.T) {
	input := []byte("--- tool:build format:text ---\nbuild failed: foo.go:1: oops\n")
	var stderr bytes.Buffer
	_, err := parseToReport(input, &stderr)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"section 1", `"text"`, "sarif", "testjson", "fo wrap diag"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q should contain %q", msg, want)
		}
	}
}

// clusterFailEvents returns go test -json events for three failing tests in
// pkg that share one failure message, so the clusterer groups them.
func clusterFailEvents(pkg string) string {
	var b strings.Builder
	for _, name := range []string{"TestA", "TestB", "TestC"} {
		b.WriteString(`{"Action":"run","Package":"` + pkg + `","Test":"` + name + `"}` + "\n")
		b.WriteString(`{"Action":"output","Package":"` + pkg + `","Test":"` + name + `","Output":"    a_test.go:10: connection refused\n"}` + "\n")
		b.WriteString(`{"Action":"fail","Package":"` + pkg + `","Test":"` + name + `","Elapsed":0.01}` + "\n")
	}
	b.WriteString(`{"Action":"fail","Package":"` + pkg + `","Elapsed":0.03}` + "\n")
	return b.String()
}

// TestRun_MultiplexKeepsClustersAndNotices verifies that clustered test
// failures inside a multiplex testjson section render as a cluster in llm
// mode and keep their clusters in json, and that a section's malformed-line
// Notice reaches the merged Report. Regression test for fo-wwe.5: the
// merge dropped sub.Clusters and sub.Notices, so clustered tests vanished.
func TestRun_MultiplexKeepsClustersAndNotices(t *testing.T) {
	input := "--- tool:gotest format:testjson ---\n" + clusterFailEvents("foo") +
		"not-json-garbage\n" +
		"--- tool:gotest2 format:testjson ---\n" + clusterFailEvents("bar")

	var stdout, stderr bytes.Buffer
	if code := run([]string{flagFormat, formatLLM, flagNoState}, strings.NewReader(input), &stdout, &stderr); code != 1 {
		t.Fatalf("llm exit: got %d, want 1; stderr: %s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "cluster ") {
		t.Fatalf("llm output should render the cluster, got:\n%s", out)
	}
	for _, name := range []string{"TestA", "TestB", "TestC"} {
		if !strings.Contains(out, name) {
			t.Errorf("llm output should name %s, got:\n%s", name, out)
		}
	}

	stdout.Reset()
	stderr.Reset()
	_ = run([]string{flagFormat, formatJSON, flagNoState}, strings.NewReader(input), &stdout, &stderr)
	var got struct {
		Tests []struct {
			Test      string `json:"test"`
			ClusterID string `json:"cluster_id"`
		} `json:"tests"`
		Clusters []struct {
			ID string `json:"id"`
		} `json:"clusters"`
		Notices []string `json:"notices"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("json output: %v\n%s", err, stdout.String())
	}
	if len(got.Clusters) == 0 {
		t.Fatalf("json output should keep clusters, got:\n%s", stdout.String())
	}
	ids := map[string]bool{}
	for _, c := range got.Clusters {
		ids[c.ID] = true
	}
	clustered := 0
	for _, tr := range got.Tests {
		if tr.ClusterID == "" {
			continue
		}
		clustered++
		if !ids[tr.ClusterID] {
			t.Errorf("test %s has cluster_id %q with no matching cluster", tr.Test, tr.ClusterID)
		}
	}
	if clustered != 6 {
		t.Errorf("clustered tests: got %d, want 6", clustered)
	}
	found := false
	for _, n := range got.Notices {
		if strings.Contains(n, "malformed") {
			found = true
		}
	}
	if !found {
		t.Errorf("notices %v should record the malformed line", got.Notices)
	}
}
