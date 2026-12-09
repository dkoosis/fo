package state

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
)

func (s stateStore) fullLogPath() string { return filepath.Join(s.dir, "full.log") }

// SaveFullLog durably writes data (the complete, unfiltered original
// input) to full.log in the state directory, overwriting any prior log.
// It keeps a single most-recent file, matching last-run.json's "one
// snapshot" shape rather than run-log.json's append history: the log
// exists to make the immediately preceding run's unfiltered output one
// command away, not to build a history. Returns the resolved
// path so the caller can point the reader at it — even under
// ErrDurabilityDegraded, where the rename already landed the data on
// disk and only the parent-dir fsync failed.
func SaveFullLog(data []byte) (string, error) {
	s := newStateStore()
	path := s.fullLogPath()
	err := s.writeAtomicTo(path, ".full.*.tmp", func(w io.Writer) error {
		if _, werr := w.Write(data); werr != nil {
			return fmt.Errorf("write full log: %w", werr)
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrDurabilityDegraded) {
		return "", err
	}
	return path, err
}
