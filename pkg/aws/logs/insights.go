package logs

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Query is the part of the Logs Insights language aws-local runs: fields,
// filter, sort and limit, joined by pipes.
//
//	fields @timestamp, @message | filter @message like /error/ | sort @timestamp desc | limit 20
type Query struct {
	Fields   []string
	Filters  []queryFilter
	SortBy   string
	SortDesc bool
	Limit    int
}

// Record is a log event as a query sees it.
type Record struct {
	Timestamp int64 // epoch milliseconds
	Ingestion int64
	Message   string
	Stream    string
	Group     string
	Account   string
}

type queryFilter struct {
	field string
	op    string // like, not like, =, !=, >, <, >=, <=
	text  string
	num   float64
	isNum bool
	re    *regexp.Regexp
}

// defaultQueryLimit is StartQuery's default limit.
const defaultQueryLimit = 10000

// ParseQuery reads a query. A command it doesn't run is an error naming it.
func ParseQuery(s string) (*Query, error) {
	q := &Query{Limit: defaultQueryLimit, SortBy: "@timestamp", SortDesc: true}
	if strings.TrimSpace(s) == "" {
		return nil, fmt.Errorf("the query is empty")
	}
	for _, cmd := range splitPipes(s) {
		cmd = strings.TrimSpace(cmd)
		name, rest, _ := strings.Cut(cmd, " ")
		rest = strings.TrimSpace(rest)
		switch strings.ToLower(name) {
		case "fields", "display":
			for _, f := range strings.Split(rest, ",") {
				if f = strings.TrimSpace(f); f != "" {
					q.Fields = append(q.Fields, f)
				}
			}
			if len(q.Fields) == 0 {
				return nil, fmt.Errorf("fields needs at least one field name")
			}
		case "filter":
			f, err := parseFilter(rest)
			if err != nil {
				return nil, err
			}
			q.Filters = append(q.Filters, f)
		case "sort":
			parts := strings.Fields(rest)
			if len(parts) == 0 || len(parts) > 2 {
				return nil, fmt.Errorf("sort needs a field and optionally asc or desc")
			}
			q.SortBy, q.SortDesc = parts[0], false
			if len(parts) == 2 {
				switch strings.ToLower(parts[1]) {
				case "asc":
				case "desc":
					q.SortDesc = true
				default:
					return nil, fmt.Errorf("sort order %q isn't asc or desc", parts[1])
				}
			}
		case "limit":
			n, err := strconv.Atoi(rest)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("limit needs a positive number, found %q", rest)
			}
			q.Limit = n
		default:
			return nil, fmt.Errorf("aws-local doesn't run the Logs Insights command %q; it supports fields, filter, sort and limit", name)
		}
	}
	return q, nil
}

// splitPipes cuts on | outside quotes and /regex/ literals.
func splitPipes(s string) []string {
	var out []string
	start := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '/' && i > 0 && strings.HasSuffix(strings.TrimRight(s[:i], " "), "like"):
			quote = '/'
		case c == '|':
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

var filterOps = []string{"not like", "like", "!=", ">=", "<=", "=", ">", "<"}

func parseFilter(s string) (queryFilter, error) {
	low := strings.ToLower(s)
	// The operator that starts first wins, so an = inside a quoted value
	// isn't taken for the operator.
	idx, op := -1, ""
	for _, o := range filterOps {
		i := strings.Index(s, o)
		if o == "like" || o == "not like" {
			i = strings.Index(low, " "+o+" ")
			if i >= 0 {
				i++
			}
		}
		if i >= 0 && (idx < 0 || i < idx) {
			idx, op = i, o
		}
	}
	if idx >= 0 {
		f := queryFilter{field: strings.TrimSpace(s[:idx]), op: op}
		val := strings.TrimSpace(s[idx+len(op):])
		if f.field == "" || val == "" {
			return f, fmt.Errorf("filter %q needs a field, an operator and a value", s)
		}
		switch {
		case len(val) >= 2 && val[0] == '/':
			end := strings.LastIndexByte(val, '/')
			if end == 0 {
				return f, fmt.Errorf("the regular expression in %q isn't closed with /", s)
			}
			pat := val[1:end]
			if flags := val[end+1:]; flags == "i" {
				pat = "(?i)" + pat
			} else if flags != "" {
				return f, fmt.Errorf("the flag %q after the regular expression isn't supported; only i is", flags)
			}
			re, err := regexp.Compile(pat)
			if err != nil {
				return f, fmt.Errorf("the regular expression in %q isn't valid: %v", s, err)
			}
			f.re = re
		case len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0]:
			f.text = val[1 : len(val)-1]
		default:
			n, err := strconv.ParseFloat(val, 64)
			if err != nil {
				return f, fmt.Errorf("the value %q in filter %q must be a number, a quoted string or a /regex/", val, s)
			}
			f.num, f.isNum = n, true
		}
		if (op == "like" || op == "not like") && f.isNum {
			return f, fmt.Errorf("like needs a quoted string or a /regex/ on the right in %q", s)
		}
		return f, nil
	}
	return queryFilter{}, fmt.Errorf("filter %q needs an operator: like, not like, =, !=, >, <, >= or <=", s)
}

// fieldValue reads an Insights field: the @ system fields, or a property of a
// JSON message (a.b for nested ones).
func fieldValue(r Record, name string) (string, bool) {
	switch name {
	case "@timestamp":
		return time.UnixMilli(r.Timestamp).UTC().Format("2006-01-02 15:04:05.000"), true
	case "@message":
		return r.Message, true
	case "@logStream":
		return r.Stream, true
	case "@log":
		return r.Account + ":" + r.Group, true
	case "@ingestionTime":
		return strconv.FormatInt(r.Ingestion, 10), true
	}
	var root any
	if json.Unmarshal([]byte(r.Message), &root) != nil {
		return "", false
	}
	for _, key := range strings.Split(name, ".") {
		m, ok := root.(map[string]any)
		if !ok {
			return "", false
		}
		if root, ok = m[key]; !ok {
			return "", false
		}
	}
	switch v := root.(type) {
	case string:
		return v, true
	case nil:
		return "", false
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	}
	b, _ := json.Marshal(root)
	return string(b), true
}

func (f queryFilter) keep(r Record) bool {
	if f.field == "@timestamp" && f.isNum {
		return compareNum(float64(r.Timestamp), f.op, f.num)
	}
	v, ok := fieldValue(r, f.field)
	if !ok {
		return false
	}
	switch f.op {
	case "like", "not like":
		var hit bool
		if f.re != nil {
			hit = f.re.MatchString(v)
		} else {
			hit = strings.Contains(v, f.text)
		}
		return hit == (f.op == "like")
	}
	if f.isNum {
		n, err := strconv.ParseFloat(v, 64)
		return err == nil && compareNum(n, f.op, f.num)
	}
	switch f.op {
	case "=":
		return v == f.text
	case "!=":
		return v != f.text
	}
	return false
}

// ResultField is one cell of a result row.
type ResultField struct{ Field, Value string }

// Run filters, sorts and limits the records and returns the result rows.
func (q *Query) Run(recs []Record) [][]ResultField {
	var kept []Record
next:
	for _, r := range recs {
		for _, f := range q.Filters {
			if !f.keep(r) {
				continue next
			}
		}
		kept = append(kept, r)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if q.SortBy == "@timestamp" {
			if q.SortDesc {
				return kept[i].Timestamp > kept[j].Timestamp
			}
			return kept[i].Timestamp < kept[j].Timestamp
		}
		a, _ := fieldValue(kept[i], q.SortBy)
		b, _ := fieldValue(kept[j], q.SortBy)
		x, ex := strconv.ParseFloat(a, 64)
		y, ey := strconv.ParseFloat(b, 64)
		var less, greater bool
		if ex == nil && ey == nil {
			less, greater = x < y, x > y
		} else {
			less, greater = a < b, a > b
		}
		if q.SortDesc {
			return greater
		}
		return less
	})
	if len(kept) > q.Limit {
		kept = kept[:q.Limit]
	}
	fields := q.Fields
	if len(fields) == 0 {
		fields = []string{"@timestamp", "@message"}
	}
	rows := make([][]ResultField, len(kept))
	for i, r := range kept {
		for _, f := range fields {
			if v, ok := fieldValue(r, f); ok {
				rows[i] = append(rows[i], ResultField{f, v})
			}
		}
		rows[i] = append(rows[i], ResultField{"@ptr", fmt.Sprintf("%s/%s/%d", r.Account, r.Stream, r.Timestamp)})
	}
	return rows
}
