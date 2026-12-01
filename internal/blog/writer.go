package blog

import (
	"encoding/json"
	"os"
	"sync"

	"github.com/leonp92/golem/internal/evidence"
)

// Decision: all agent processes append through this single writer, never to
// the file directly, so concurrent appends never interleave.
type Writer struct {
	mu   sync.Mutex
	file *os.File
}

func NewWriter(path string) (*Writer, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &Writer{file: f}, nil
}

func (w *Writer) Append(e Entry) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	e.Message = evidence.Clean(e.Message)
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	_, err = w.file.Write(line)
	return err
}

func (w *Writer) Close() error {
	return w.file.Close()
}

// Decision: a missing file is an empty log: a not-yet-created ticket log is a
// normal state.
func ReadAll(path string) ([]Entry, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // Decision: read-only: a close error cannot affect what was read

	var entries []Entry
	err = ForEach(f, func(e *Entry, err error, _ bool) error {
		if e != nil {
			entries = append(entries, *e)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}
