package bigtable

// The file an instance's rows are saved in: pure, nothing here talks to the
// emulator.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
)

// A rows file is JSON lines. A table starts with a header line; each row
// after it is a line with its key and every cell, with timestamps (in
// microseconds, as Bigtable keeps them). Keys, qualifiers and values are
// bytes, so JSON carries them as base64.
//
//	{"table":"events"}
//	{"k":"dXNlciMx","c":[{"f":"cf1","q":"bmFtZQ==","t":1700000000000000,"v":"c2lnbnVw"}]}
type cell struct {
	Family    string `json:"f"`
	Qualifier []byte `json:"q"`
	Timestamp int64  `json:"t"`
	Value     []byte `json:"v"`
}

type line struct {
	Table string `json:"table,omitempty"`
	Key   []byte `json:"k,omitempty"`
	Cells []cell `json:"c,omitempty"`
}

// rowsWriter writes a rows file.
type rowsWriter struct {
	w   *bufio.Writer
	err error
}

func newRowsWriter(w io.Writer) *rowsWriter { return &rowsWriter{w: bufio.NewWriter(w)} }

func (rw *rowsWriter) line(l line) {
	if rw.err != nil {
		return
	}
	data, err := json.Marshal(l)
	if err != nil {
		rw.err = err
		return
	}
	rw.w.Write(data)
	rw.w.WriteByte('\n')
}

// Table starts a table: the rows that follow are its.
func (rw *rowsWriter) Table(id string) { rw.line(line{Table: id}) }

// Row writes one row of the current table.
func (rw *rowsWriter) Row(key []byte, cells []cell) { rw.line(line{Key: key, Cells: cells}) }

// Close flushes, and returns the first error.
func (rw *rowsWriter) Close() error {
	if rw.err == nil {
		rw.err = rw.w.Flush()
	}
	return rw.err
}

// readRows reads a rows file: table is called at each table's start, and
// row for each of its rows.
func readRows(r io.Reader, table func(id string) error, row func(key []byte, cells []cell) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 256<<20) // a row holds up to 256 MB
	n := 0
	inTable := false
	for sc.Scan() {
		n++
		if len(sc.Bytes()) == 0 {
			continue
		}
		var l line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return fmt.Errorf("line %d: %w", n, err)
		}
		if l.Table != "" {
			inTable = true
			if err := table(l.Table); err != nil {
				return err
			}
			continue
		}
		if !inTable || len(l.Key) == 0 {
			return fmt.Errorf("line %d: a row needs a table before it and a key", n)
		}
		if err := row(l.Key, l.Cells); err != nil {
			return err
		}
	}
	return sc.Err()
}
