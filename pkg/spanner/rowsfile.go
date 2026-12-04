package spanner

// The file a database's rows are saved in, and the order its tables go in.
// Both are pure: nothing here talks to the emulator.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// A rows file is JSON lines. A table starts with a header line naming its
// columns and their types; each row after it is a JSON array of Spanner
// values (the wire form, so every type, INT64 and NUMERIC included, comes
// back exactly):
//
//	{"table":"orders","columns":["id","status"],"types":[{"code":"INT64"},{"code":"STRING"}]}
//	["1","new"]
//	["2","paid"]
type tableHeader struct {
	Table   string            `json:"table"`
	Columns []string          `json:"columns"`
	Types   []json.RawMessage `json:"types"`
}

// rowsWriter writes a rows file.
type rowsWriter struct {
	w   *bufio.Writer
	err error
}

func newRowsWriter(w io.Writer) *rowsWriter { return &rowsWriter{w: bufio.NewWriter(w)} }

func (rw *rowsWriter) line(v any) {
	if rw.err != nil {
		return
	}
	data, err := json.Marshal(v)
	if err != nil {
		rw.err = err
		return
	}
	rw.w.Write(data)
	rw.w.WriteByte('\n')
}

// Table starts a table: the rows that follow are its.
func (rw *rowsWriter) Table(name string, columns []string, types []*sppb.Type) {
	h := tableHeader{Table: name, Columns: columns}
	for _, t := range types {
		data, err := protojson.Marshal(t)
		if err != nil {
			rw.err = err
			return
		}
		h.Types = append(h.Types, data)
	}
	rw.line(h)
}

// Row writes one row of the current table.
func (rw *rowsWriter) Row(values []*structpb.Value) { rw.line(values) }

// Close flushes, and returns the first error.
func (rw *rowsWriter) Close() error {
	if rw.err == nil {
		rw.err = rw.w.Flush()
	}
	return rw.err
}

// readRows reads a rows file: table is called at each table's start, and
// row for each of its rows.
func readRows(r io.Reader, table func(name string, columns []string, types []*sppb.Type) error, row func(values []*structpb.Value) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 256<<20) // a row holds up to 10 MB per column
	n := 0
	inTable := false
	for sc.Scan() {
		n++
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		if line[0] == '{' {
			var h tableHeader
			if err := json.Unmarshal(line, &h); err != nil {
				return fmt.Errorf("line %d: %w", n, err)
			}
			var types []*sppb.Type
			for _, raw := range h.Types {
				t := &sppb.Type{}
				if err := protojson.Unmarshal(raw, t); err != nil {
					return fmt.Errorf("line %d: %w", n, err)
				}
				types = append(types, t)
			}
			if len(types) != len(h.Columns) {
				return fmt.Errorf("line %d: table %s has %d columns and %d types", n, h.Table, len(h.Columns), len(types))
			}
			inTable = true
			if err := table(h.Table, h.Columns, types); err != nil {
				return err
			}
			continue
		}
		if !inTable {
			return fmt.Errorf("line %d: a row comes before any table", n)
		}
		var values []*structpb.Value
		if err := json.Unmarshal(line, &values); err != nil {
			return fmt.Errorf("line %d: %w", n, err)
		}
		for i, v := range values {
			if v == nil { // JSON null: a NULL column
				values[i] = structpb.NewNullValue()
			}
		}
		if err := row(values); err != nil {
			return err
		}
	}
	return sc.Err()
}

// ---- Table order ----

const identPattern = "((?:\\w+\\.)?(?:`[^`]+`|\"[^\"]+\"|\\w+))"

var (
	createTableRE = regexp.MustCompile(`(?is)^\s*CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + identPattern)
	alterTableRE  = regexp.MustCompile(`(?is)^\s*ALTER\s+TABLE\s+(?:ONLY\s+)?` + identPattern + `\s+ADD\s+(?:CONSTRAINT\s+\S+\s+)?FOREIGN\s+KEY`)
	parentRE      = regexp.MustCompile(`(?is)\bINTERLEAVE\s+IN\s+PARENT\s+` + identPattern)
	referencesRE  = regexp.MustCompile(`(?is)\bREFERENCES\s+` + identPattern)
)

// ident turns an identifier as the DDL spells it into a table name. In
// PostgreSQL an unquoted name is lower case, and "public." is the default
// schema.
func ident(s string, postgres bool) string {
	if postgres && len(s) > 7 && strings.EqualFold(s[:7], "public.") {
		s = s[7:]
	}
	if len(s) >= 2 && (s[0] == '`' || s[0] == '"') {
		return s[1 : len(s)-1]
	}
	if postgres {
		s = strings.ToLower(s)
	}
	return s
}

// tableOrder lists the tables a DDL creates so that each comes after the
// tables it needs when rows are loaded: its interleave parent, and the
// tables its foreign keys point to. Otherwise tables keep the order they're
// created in. Tables that need each other in a cycle come last, in that
// order. Names are as the DDL spells them (lower case in PostgreSQL when
// unquoted).
func tableOrder(ddl []string, postgres bool) []string {
	var tables []string
	canonical := map[string]string{} // lower case -> as created: SQL names don't care about case
	needs := map[string][]string{}
	for _, stmt := range ddl {
		if m := createTableRE.FindStringSubmatch(stmt); m != nil {
			name := ident(m[1], postgres)
			if _, dup := canonical[strings.ToLower(name)]; !dup {
				tables = append(tables, name)
				canonical[strings.ToLower(name)] = name
			}
			rest := stmt[len(m[0]):]
			for _, re := range []*regexp.Regexp{parentRE, referencesRE} {
				for _, d := range re.FindAllStringSubmatch(rest, -1) {
					needs[name] = append(needs[name], ident(d[1], postgres))
				}
			}
		} else if m := alterTableRE.FindStringSubmatch(stmt); m != nil {
			name := ident(m[1], postgres)
			for _, d := range referencesRE.FindAllStringSubmatch(stmt[len(m[0]):], -1) {
				needs[name] = append(needs[name], ident(d[1], postgres))
			}
		}
	}
	placed := map[string]bool{}
	var out []string
	for len(out) < len(tables) {
		progressed := false
		for _, t := range tables {
			if placed[t] {
				continue
			}
			ready := true
			for _, dep := range needs[t] {
				dep = canonical[strings.ToLower(dep)]
				if dep != "" && dep != t && !placed[dep] {
					ready = false
					break
				}
			}
			if ready {
				placed[t] = true
				out = append(out, t)
				progressed = true
			}
		}
		if !progressed { // a cycle: the rest in creation order
			for _, t := range tables {
				if !placed[t] {
					placed[t] = true
					out = append(out, t)
				}
			}
		}
	}
	return out
}
