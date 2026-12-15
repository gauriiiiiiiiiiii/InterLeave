// Package trace stores the events of a proxy run and rebuilds from them what
// each API request did.
package trace

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
)

// Record is an event together with its connection, stored as one line of JSON.
type Record struct {
	Conn uint64 `json:"conn"`
	protocol.Event
}

// Writer appends records to a file. It is safe for concurrent use.
type Writer struct {
	mu  sync.Mutex
	enc *json.Encoder
	err error
}

func NewWriter(w io.Writer) *Writer {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return &Writer{enc: enc}
}

func (w *Writer) Write(conn uint64, e protocol.Event) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.enc.Encode(Record{Conn: conn, Event: e}); err != nil && w.err == nil {
		w.err = err
	}
}

// Err returns the first error that occurred while writing.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Read loads records. An incomplete last line is ignored, because the proxy
// may still be running or may have been killed.
func Read(r io.Reader) ([]Record, error) {
	var records []Record
	in := bufio.NewReader(r)
	for line := 1; ; line++ {
		data, err := in.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return records, nil
		}
		if err != nil {
			return nil, err
		}
		var rec Record
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		records = append(records, rec)
	}
}
