package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var errSimulatedSyncFail = errors.New("simulated NFS dir-sync failure")

func TestLoad_MissingFile(t *testing.T) {
	t.Parallel()
	f, err := Load(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("missing file should not error: %v", err)
	}
	if f != nil {
		t.Fatalf("missing file should return nil File, got %+v", f)
	}
}

func TestLoad_Malformed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "last.json")
	if err := os.WriteFile(p, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestLoad_VersionSkew(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "last.json")
	if err := os.WriteFile(p, []byte(`{"version":99,"runs":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(p)
	if !errors.Is(err, errVersionSkew) {
		t.Fatalf("want errVersionSkew, got %v", err)
	}
}

func TestSaveLoad_Roundtrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "last.json")
	in := &File{
		Version: SchemaVersion,
		Runs: []Run{
			{
				GeneratedAt: time.Date(2026, 4, 27, 12, 0, 0, 0, time.UTC),
				DataHash:    "abc123",
				Findings:    map[string]Severity{"fp1": SevError, "fp2": SevWarning},
			},
		},
	}
	if err := Save(p, in); err != nil {
		t.Fatalf("save: %v", err)
	}
	out, err := Load(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if out.Version != in.Version || len(out.Runs) != 1 {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
	if out.Runs[0].Findings["fp1"] != SevError {
		t.Fatalf("severity mismatch: %v", out.Runs[0].Findings)
	}
}

func TestSave_NoTmpLeak(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "last.json")
	if err := Save(p, &File{Version: SchemaVersion}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var sawTarget bool
	for _, e := range entries {
		if e.Name() == "last.json" {
			sawTarget = true
			continue
		}
		t.Fatalf("unexpected leftover file: %s", e.Name())
	}
	// Guard against false-green: an empty dir (Save wrote nothing) would
	// satisfy the no-leak loop above without ever persisting the target.
	if !sawTarget {
		t.Fatal("last.json was not written")
	}
}

func TestSave_FsyncsParentDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "last.json")
	wantDir := filepath.Join(dir, "sub")

	var gotDir string
	var called int
	store := stateStore{syncDir: func(d string) error {
		called++
		gotDir = d
		return nil
	}}

	if err := store.save(p, &File{Version: SchemaVersion}); err != nil {
		t.Fatalf("save: %v", err)
	}
	if called != 1 {
		t.Fatalf("syncDir call count: want 1, got %d", called)
	}
	if gotDir != wantDir {
		t.Fatalf("syncDir path: want %q, got %q", wantDir, gotDir)
	}
}

// TestSave_SyncDirFailure_SurfacesDurabilityWarning verifies that a
// failing parent-directory fsync surfaces ErrDurabilityDegraded so
// callers can distinguish "data on disk but durability reduced" from
// a true save failure. Regression for fo-1x0.
func TestSave_SyncDirFailure_SurfacesDurabilityWarning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "last.json")

	store := stateStore{syncDir: func(string) error { return errSimulatedSyncFail }}

	err := store.save(p, &File{Version: SchemaVersion})
	if err == nil {
		t.Fatal("expected ErrDurabilityDegraded, got nil")
	}
	if !errors.Is(err, ErrDurabilityDegraded) {
		t.Fatalf("err should wrap ErrDurabilityDegraded; got: %v", err)
	}
	// Data must still be on disk — the rename happened before syncDir.
	if _, statErr := os.Stat(p); statErr != nil {
		t.Fatalf("sidecar should exist on disk despite dir-sync failure: %v", statErr)
	}
}

func TestReset(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "last.json")
	if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Reset(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected file gone")
	}
	// idempotent
	if err := Reset(p); err != nil {
		t.Fatalf("reset of missing file should not error: %v", err)
	}
}

func TestAppend_TrimsToMaxHistory(t *testing.T) {
	t.Parallel()
	prev := &File{Version: SchemaVersion}
	for range MaxHistory + 5 {
		prev = Append(prev, Run{Tool: "lint", Findings: map[string]Severity{}})
		prev = Append(prev, Run{Tool: "go test", Findings: map[string]Severity{}})
	}
	perTool := map[string]int{}
	for _, r := range prev.Runs {
		perTool[r.Tool]++
	}
	if perTool["lint"] != MaxHistory || perTool["go test"] != MaxHistory || len(prev.Runs) != 2*MaxHistory {
		t.Fatalf("want %d runs per tool, got %v", MaxHistory, perTool)
	}
}

func TestAppend_NewestFirst(t *testing.T) {
	t.Parallel()
	t1 := Run{GeneratedAt: time.Unix(1, 0), Findings: map[string]Severity{"a": SevError}}
	t2 := Run{GeneratedAt: time.Unix(2, 0), Findings: map[string]Severity{"b": SevError}}
	f := Append(nil, t1)
	f = Append(f, t2)
	if f.Runs[0].GeneratedAt != t2.GeneratedAt {
		t.Fatalf("newest should be at index 0")
	}
}
