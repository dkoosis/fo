package testjson

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/dkoosis/fo/internal/lineread"
	"github.com/dkoosis/fo/pkg/report"
)

// ParseStream parses go test -json NDJSON from a reader, line by line.
// Returns the parsed results, the number of malformed lines skipped, and any error.
//
// Oversize lines (>maxLineLen) are counted as malformed and skipped instead
// of aborting the parse — fo-gn0.
func ParseStream(r io.Reader) ([]TestPackageResult, int, error) {
	agg := newAggregator()
	br := bufio.NewReaderSize(r, 64*1024)

	var malformed int
	for {
		line, oversize, err := lineread.Read(br)
		if oversize {
			malformed++
		} else if len(line) > 0 {
			malformed += processEventLine(line, agg.processEvent)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return agg.results(), malformed, nil
			}
			return agg.results(), malformed, fmt.Errorf("reading test output: %w", err)
		}
	}
}

// processEventLine parses one JSON event line and dispatches to fn. Returns
// 1 when the line is non-empty but invalid JSON, 0 otherwise.
func processEventLine(line []byte, fn func(TestEvent)) int {
	if len(line) == 0 {
		return 0
	}
	var event TestEvent
	if err := json.Unmarshal(line, &event); err != nil {
		return 1
	}
	fn(event)
	return 0
}

// ParseBytes is a convenience for parsing from a byte slice.
func ParseBytes(data []byte) ([]TestPackageResult, int, error) {
	return ParseStream(bytes.NewReader(data))
}

// scanResult carries a scanned line or terminal error from the scanner
// goroutine. oversize is set when the line exceeded maxLineLen and was
// discarded; consumers count it as malformed but do not abort.
type scanResult struct {
	line     []byte
	oversize bool
	err      error
}

// Stream parses go test -json events line by line and calls fn for each one.
// Stops on EOF or when ctx is cancelled. Returns the number of malformed lines
// skipped and any error.
//
// Cancellation: the scanner runs in a background goroutine. On context cancel,
// Stream calls r.Close() to unblock the scanner. r MUST be an io.ReadCloser
// whose Close actually interrupts in-flight Read calls — *bufio.Reader wrapped
// in io.NopCloser will leak the scanner goroutine on cancel (fo-u2w).
func Stream(ctx context.Context, r io.ReadCloser, fn func(TestEvent)) (int, error) {
	lines := scanAsync(ctx, r)
	return drainLines(ctx, r, lines, fn)
}

// scanAsync runs the line reader in a background goroutine and sends each
// line (or terminal error) on the returned channel. The channel is closed
// on EOF. Oversize lines are signaled via scanResult.oversize so the
// consumer can count them as malformed without aborting the stream
// (fo-gn0).
func scanAsync(ctx context.Context, r io.ReadCloser) <-chan scanResult {
	br := bufio.NewReaderSize(r, 64*1024)
	lines := make(chan scanResult)
	go scanLoop(ctx, br, lines)
	return lines
}

func scanLoop(ctx context.Context, br *bufio.Reader, lines chan<- scanResult) {
	defer close(lines)
	for {
		line, oversize, err := lineread.Read(br)
		if (oversize || len(line) > 0) && !sendResult(ctx, lines, scanResult{line: copyBytes(line), oversize: oversize}) {
			return
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) {
			_ = sendResult(ctx, lines, scanResult{err: err})
		}
		return
	}
}

func sendResult(ctx context.Context, lines chan<- scanResult, res scanResult) bool {
	select {
	case lines <- res:
		return true
	case <-ctx.Done():
		return false
	}
}

func copyBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return slices.Clone(b)
}

// drainLines reads from lines, dispatching parsed events to fn. Returns when
// the channel closes, the context is cancelled, or a scan error occurs.
func drainLines(ctx context.Context, r io.ReadCloser, lines <-chan scanResult, fn func(TestEvent)) (int, error) {
	var malformed int
	for {
		// select picks at random when both cases are ready, so check the
		// context first: a cancelled run must never report a clean EOF.
		if err := ctx.Err(); err != nil {
			_ = r.Close()
			return malformed, err //nolint:wrapcheck // callers compare against context.Canceled and DeadlineExceeded
		}
		select {
		case <-ctx.Done():
			_ = r.Close()
			return malformed, ctx.Err() //nolint:wrapcheck // callers compare against context.Canceled and DeadlineExceeded
		case res, ok := <-lines:
			if !ok {
				return malformed, nil
			}
			if res.err != nil {
				return malformed, res.err
			}
			if res.oversize {
				malformed++
				continue
			}
			malformed += processLine(res.line, fn)
		}
	}
}

// processLine parses one raw line and dispatches to fn.
// Returns 1 if the line is malformed (non-empty but invalid JSON), 0 otherwise.
func processLine(line []byte, fn func(TestEvent)) int {
	if len(line) == 0 {
		return 0
	}
	var event TestEvent
	if err := json.Unmarshal(line, &event); err != nil {
		return 1
	}
	fn(event)
	return 0
}

// Aggregator accumulates TestEvents into per-package results. Exposed so
// streaming consumers can build incremental snapshots between events.
// Not safe for concurrent use; callers serialize event delivery.
type Aggregator = aggregator

// NewAggregator returns an empty Aggregator ready to consume events.
func NewAggregator() *Aggregator { return newAggregator() }

// ProcessEvent feeds one event into the aggregator. Mirrors the behavior
// used internally by ParseStream.
func (a *aggregator) ProcessEvent(e TestEvent) { a.processEvent(e) }

// Results returns the current accumulated package results in arrival
// order, skipping packages with no observed activity. Safe to call
// repeatedly between events to produce snapshots.
func (a *aggregator) Results() []TestPackageResult { return a.results() }

type aggregator struct {
	packages map[string]*pkgState
	order    []string
}

// Per-test/per-package output buffering caps. A panicking or runaway test
// can emit hundreds of MB on a single stream; lineread bounds individual
// lines but cumulative buffering was unbounded (#257). Cap at 1 MiB per
// bucket and append a single sentinel when exceeded.
const (
	maxPerTestOutputBytes = 1 << 20 // 1 MiB
	truncationSentinel    = "fo: output truncated (per-test cap exceeded)"
)

type pkgState struct {
	name        string
	passed      int
	failed      int
	skipped     int
	duration    time.Duration
	coverage    float64
	failedOrder []string // failed test names in run order
	// failedOutput holds each failed test's captured output, same index as
	// failedOrder. handleFail moves the buffered output out of
	// outputBuf/outputBufBytes into this slice at the terminal event —
	// mirroring handlePass/actionSkip's eviction — so those maps don't
	// retain one entry per failed test name for the life of the aggregator
	// (fo-n25.7).
	failedOutput [][]string
	// failedStructDiff holds each failed test's detected structural diff
	// (same index as failedOrder/failedOutput), computed once in
	// handleFail at the test's terminal fail event. results() copies the
	// cached pointer into each snapshot's FailedTests instead of
	// recomputing it — detection involves several linear scans plus a
	// parse pass, and results() is called once per package-finish tick
	// during streaming, so without this cache every already-processed
	// failure would get it redone on every later tick.
	failedStructDiff []*report.StructuralDiff
	buildError       string
	buildOutput      []string
	panicked         bool
	panicOutput      []string
	// Track output per in-flight test (empty test name = package-level
	// output). Entries are removed on every terminal action (pass/fail/skip)
	// — see handlePass, handleFail, actionSkip.
	outputBuf        map[string][]string
	outputBufBytes   map[string]int // bytes accumulated per test name
	panicOutputBytes int
	buildOutputBytes int
}

// appendCapped appends line to buf if cumulative bytes stay under the cap.
// Once the cap would be exceeded, appends truncationSentinel exactly once
// and drops further lines. Returns the updated slice and bytes used; when
// truncated, bytes used is set to the cap so subsequent calls short-circuit.
func appendCapped(buf []string, used int, line string) ([]string, int) {
	// Once truncated, used is bumped past cap so subsequent calls short-circuit.
	if used > maxPerTestOutputBytes {
		return buf, used
	}
	add := len(line) + 1 // account for newline separator
	if used+add > maxPerTestOutputBytes {
		return append(buf, truncationSentinel), maxPerTestOutputBytes + 1
	}
	return append(buf, line), used + add
}

func newAggregator() *aggregator {
	return &aggregator{
		packages: make(map[string]*pkgState),
	}
}

func (a *aggregator) getOrCreate(name string) *pkgState {
	if pkg, ok := a.packages[name]; ok {
		return pkg
	}
	pkg := &pkgState{
		name:           name,
		outputBuf:      make(map[string][]string),
		outputBufBytes: make(map[string]int),
	}
	a.packages[name] = pkg
	a.order = append(a.order, name)
	return pkg
}

func (a *aggregator) processEvent(e TestEvent) {
	if e.Action == ActionBuildOutput || e.Action == ActionBuildFail {
		a.handleBuildEvent(e)
		return
	}
	pkg := a.getOrCreate(e.Package)

	switch e.Action {
	case ActionPass:
		a.handlePass(pkg, e)
	case ActionFail:
		a.handleFail(pkg, e)
	case ActionSkip:
		if e.Test != "" {
			pkg.skipped++
			delete(pkg.outputBuf, e.Test)
			delete(pkg.outputBufBytes, e.Test)
		}
	case ActionOutput:
		a.handleOutput(pkg, e)
	case ActionStart, ActionRun, ActionBuildOutput, ActionBuildFail,
		ActionBench, ActionPause, ActionCont:
		// build-output/build-fail are routed to handleBuildEvent above;
		// start/run/bench/pause/cont carry no aggregator-relevant state.
	}
}

// handleBuildEvent routes build-output / build-fail to the underlying
// package. ImportPath looks like "pkg" or "pkg [pkg.test]"; we strip the
// bracketed test-binary suffix so build output lands on the same package
// state as later test events.
func (a *aggregator) handleBuildEvent(e TestEvent) {
	name := e.ImportPath
	if i := strings.Index(name, " ["); i >= 0 {
		name = name[:i]
	}
	if name == "" {
		return
	}
	pkg := a.getOrCreate(name)
	switch e.Action {
	case ActionBuildOutput:
		out := strings.TrimRight(e.Output, "\n")
		if out == "" || strings.HasPrefix(out, "# ") {
			return
		}
		pkg.buildOutput, pkg.buildOutputBytes = appendCapped(pkg.buildOutput, pkg.buildOutputBytes, out)
	case ActionBuildFail:
		if pkg.buildError == "" {
			pkg.buildError = strings.Join(pkg.buildOutput, "\n")
		}
	case ActionStart, ActionRun, ActionPass, ActionFail, ActionSkip, ActionOutput,
		ActionBench, ActionPause, ActionCont:
		// handleBuildEvent is only invoked for build-output/build-fail events;
		// unreachable in practice, listed for exhaustiveness.
	}
}

func (*aggregator) handlePass(pkg *pkgState, e TestEvent) {
	if e.Test != "" {
		pkg.passed++
		delete(pkg.outputBuf, e.Test)
		delete(pkg.outputBufBytes, e.Test)
	} else {
		pkg.duration = time.Duration(e.Elapsed * float64(time.Second))
	}
}

func (*aggregator) handleFail(pkg *pkgState, e TestEvent) {
	if e.Test != "" {
		pkg.failed++
		pkg.failedOrder = append(pkg.failedOrder, e.Test)
		// Move the buffered output into failedOutput and evict it from
		// outputBuf/outputBufBytes — same eviction handlePass/actionSkip do
		// on their terminal events, so a stream with unbounded distinct
		// failing test names doesn't leave unbounded map entries behind
		// (fo-n25.7). The captured content is preserved; only the map
		// bookkeeping is freed.
		out := pkg.outputBuf[e.Test]
		pkg.failedOutput = append(pkg.failedOutput, out)
		// Detect the structural diff once, here, at the test's one
		// terminal fail event — not in ToReport, which streaming mode
		// re-invokes over the whole accumulated result set on every
		// package-finish tick (see results() and fo's stream pipeline).
		pkg.failedStructDiff = append(pkg.failedStructDiff, detectStructuralDiff(strings.Join(out, "\n")))
		delete(pkg.outputBuf, e.Test)
		delete(pkg.outputBufBytes, e.Test)
		return
	}
	pkg.duration = time.Duration(e.Elapsed * float64(time.Second))
	// Check if this is a build error (failed with no tests run).
	// Prefer compiler output collected from build-output events; fall
	// back to package-level output for older streams that don't carry
	// the build-output action.
	if pkg.passed == 0 && pkg.failed == 0 && pkg.skipped == 0 && pkg.buildError == "" {
		if len(pkg.buildOutput) > 0 {
			pkg.buildError = strings.Join(pkg.buildOutput, "\n")
		} else {
			pkg.buildError = strings.Join(pkg.outputBuf[""], "\n")
		}
	}
}

// isPanicNoise returns true for test-runner noise that shouldn't be in
// the panic block (RUN/PASS/FAIL banners, package-level FAIL summary).
func isPanicNoise(s string) bool {
	t := strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(t, "=== RUN"),
		strings.HasPrefix(t, "=== PAUSE"),
		strings.HasPrefix(t, "=== CONT"),
		strings.HasPrefix(t, "--- PASS"),
		strings.HasPrefix(t, "--- FAIL"),
		strings.HasPrefix(t, "--- SKIP"),
		strings.HasPrefix(t, "PASS"),
		strings.HasPrefix(t, "FAIL\t"),
		strings.HasPrefix(t, "ok  \t"):
		return true
	}
	return false
}

func (*aggregator) handleOutput(pkg *pkgState, e TestEvent) {
	output := strings.TrimRight(e.Output, "\n")
	if output == "" {
		return
	}
	pkg.outputBuf[e.Test], pkg.outputBufBytes[e.Test] = appendCapped(
		pkg.outputBuf[e.Test], pkg.outputBufBytes[e.Test], output)

	if !pkg.panicked && (strings.Contains(output, "panic:") || strings.HasPrefix(output, "goroutine ")) {
		pkg.panicked = true
	}
	if pkg.panicked && !isPanicNoise(output) {
		pkg.panicOutput, pkg.panicOutputBytes = appendCapped(pkg.panicOutput, pkg.panicOutputBytes, output)
	}

	if strings.Contains(output, "coverage:") && strings.Contains(output, "% of statements") {
		var cov float64
		_, _ = fmt.Sscanf(output, "coverage: %f%% of statements", &cov) //nolint:errcheck // a non-matching line leaves cov at 0, which the next check skips
		if cov > 0 {
			pkg.coverage = cov
		}
	}
}

func (a *aggregator) results() []TestPackageResult {
	results := make([]TestPackageResult, 0, len(a.order))
	for _, name := range a.order {
		pkg, ok := a.packages[name]
		if !ok {
			continue
		}
		// Skip packages with no test activity
		if pkg.passed == 0 && pkg.failed == 0 && pkg.skipped == 0 && pkg.buildError == "" && !pkg.panicked {
			continue
		}

		// Copy slices: appendCapped continues to mutate the backing
		// arrays after this snapshot returns, so streaming consumers
		// who hold a reference must see a stable view.
		panicCopy := slices.Clone(pkg.panicOutput)
		r := TestPackageResult{
			Name:        pkg.name,
			Passed:      pkg.passed,
			Failed:      pkg.failed,
			Skipped:     pkg.skipped,
			Duration:    pkg.duration,
			Coverage:    pkg.coverage,
			BuildError:  pkg.buildError,
			Panicked:    pkg.panicked,
			PanicOutput: panicCopy,
		}

		// Build failed tests list in run order. Output was captured into
		// failedOutput, and its structural diff into failedStructDiff
		// (same index), at fail time — see handleFail.
		for i, testName := range pkg.failedOrder {
			outCopy := slices.Clone(pkg.failedOutput[i])
			r.FailedTests = append(r.FailedTests, FailedTest{
				Name:                  testName,
				Output:                outCopy,
				StructuralDiff:        pkg.failedStructDiff[i],
				StructuralDiffChecked: true,
			})
		}

		results = append(results, r)
	}
	return results
}
