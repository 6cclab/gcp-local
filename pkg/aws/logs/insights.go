package logs

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Query is a parsed Logs Insights pipeline.
type Query struct {
	Limit           int
	steps           []queryStep
	lastEventFilter int
	fields          []string
	display         []string
}

type queryStep func([]queryRow) []queryRow

type queryRow struct {
	event  *Record
	values map[string]string
}

func (r queryRow) get(name string) (string, bool) {
	if value, ok := r.values[name]; ok {
		return value, true
	}
	if r.event != nil {
		return fieldValue(*r.event, name)
	}
	return "", false
}

func (r *queryRow) set(name, value string) {
	if r.values == nil {
		r.values = make(map[string]string)
	}
	r.values[name] = value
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
	field     string
	op        string // like, not like, =, !=, >, <, >=, <=
	text      string
	num       float64
	isNum     bool
	re        *regexp.Regexp
	predicate *expression
	negated   bool
}

// defaultQueryLimit is StartQuery's default limit.
const defaultQueryLimit = 10000

// ParseQuery reads a query. A command it doesn't run is an error naming it.
func ParseQuery(s string) (*Query, error) {
	q := &Query{Limit: defaultQueryLimit}
	if strings.TrimSpace(s) == "" {
		return nil, fmt.Errorf("the query is empty")
	}
	var extracted []string
	var hasStats, hasFields, dedup bool
	for _, cmd := range splitPipes(s) {
		name, rest := cutWord(cmd)
		rest = strings.TrimSpace(rest)
		command := strings.ToLower(name)
		if dedup && command != "limit" {
			return nil, fmt.Errorf("only limit can follow dedup, found %q", name)
		}
		switch command {
		case "fields":
			columns, err := parseColumns(rest)
			if err != nil {
				return nil, fmt.Errorf("fields: %w", err)
			}
			hasFields = true
			for _, column := range columns {
				q.fields = addFields(q.fields, column.name)
			}
			q.steps = append(q.steps, func(rows []queryRow) []queryRow {
				for i := range rows {
					for _, column := range columns {
						if column.expr.field == column.name {
							continue
						}
						if value, ok := column.expr.eval(rows[i]); ok {
							rows[i].set(column.name, value)
						}
					}
				}
				return rows
			})
		case "display":
			fields, err := parseProjection(rest)
			if err != nil {
				return nil, fmt.Errorf("display: %w", err)
			}
			q.display = fields
		case "parse":
			rule, err := parseExtraction(rest)
			if err != nil {
				return nil, fmt.Errorf("parse: %w", err)
			}
			extracted = addFields(extracted, rule.names...)
			q.steps = append(q.steps, rule.apply)
		case "stats":
			rule, err := parseStats(rest)
			if err != nil {
				return nil, fmt.Errorf("stats: %w", err)
			}
			hasStats = true
			q.display = nil
			extracted = nil
			q.fields = rule.fields()
			q.steps = append(q.steps, rule.apply)
		case "dedup":
			fields, err := parseFieldList(rest)
			if err != nil {
				return nil, fmt.Errorf("dedup: %w", err)
			}
			dedup = true
			q.steps = append(q.steps, deduplicate(fields))
		case "filter":
			f, err := parseFilter(rest)
			if err != nil {
				return nil, err
			}
			q.steps = append(q.steps, func(rows []queryRow) []queryRow {
				return slices.DeleteFunc(rows, func(r queryRow) bool { return !f.keep(r) })
			})
			if !hasStats {
				q.lastEventFilter = len(q.steps)
			}
		case "sort":
			field, descending := parseSort(rest)
			if field == "" {
				return nil, fmt.Errorf("sort needs a field and optionally asc or desc")
			}
			q.steps = append(q.steps, sortRows(field, descending))
		case "limit":
			n, err := strconv.Atoi(rest)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("limit needs a positive number, found %q", rest)
			}
			q.Limit = n
		default:
			return nil, fmt.Errorf("aws-local doesn't run the Logs Insights command %q", name)
		}
	}
	if !hasFields && !hasStats {
		q.fields = append([]string{"@timestamp", "@message"}, extracted...)
	}
	return q, nil
}

func cutWord(s string) (string, string) {
	s = strings.TrimSpace(s)
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		return s[:i], strings.TrimSpace(s[i:])
	}
	return s, ""
}

func parseSort(s string) (field string, descending bool) {
	if i := strings.LastIndexFunc(s, unicode.IsSpace); i >= 0 {
		order := strings.ToLower(s[i+1:])
		if order == "asc" || order == "desc" {
			s, descending = strings.TrimSpace(s[:i]), order == "desc"
		}
	}
	if validProjection(s) {
		return strings.Trim(s, "`"), descending
	}
	return "", false
}

func addFields(fields []string, names ...string) []string {
	for _, name := range names {
		if name != "" && !slices.Contains(fields, name) {
			fields = append(fields, name)
		}
	}
	return fields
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
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '/' && startsRegex(s[start:i]):
			quote = '/'
		case c == '|':
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

func startsRegex(prefix string) bool {
	parts := strings.Fields(strings.ToLower(prefix))
	return len(parts) > 0 && ((parts[0] == "parse" && len(parts) <= 2) ||
		(parts[0] == "filter" && parts[len(parts)-1] == "like"))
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
		f := queryFilter{field: strings.Trim(strings.TrimSpace(s[:idx]), "`"), op: op}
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
	predicate := strings.TrimSpace(s)
	negated := strings.HasPrefix(strings.ToLower(predicate), "not ")
	if negated {
		predicate = strings.TrimSpace(predicate[4:])
	}
	if strings.Contains(predicate, "(") {
		expr, err := parseExpression(predicate)
		if err != nil {
			return queryFilter{}, fmt.Errorf("filter: %w", err)
		}
		return queryFilter{predicate: expr, negated: negated}, nil
	}
	return queryFilter{}, fmt.Errorf("filter %q needs an operator: like, not like, =, !=, >, <, >= or <=", s)
}

// fieldValue reads an Insights field: the @ system fields, or a property of a
// JSON message (a.b for nested ones).
func fieldValue(r Record, name string) (string, bool) {
	switch name {
	case "@timestamp":
		return formatTimestamp(r.Timestamp), true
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

func (f queryFilter) keep(r queryRow) bool {
	if f.predicate != nil {
		v, ok := f.predicate.eval(r)
		return ok && v == strconv.FormatBool(!f.negated)
	}
	v, ok := r.get(f.field)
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
		n, ok := numericValue(v)
		return ok && compareNum(n, f.op, f.num)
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

// Run evaluates the pipeline and returns the projected result rows.
func (q *Query) Run(recs []Record) [][]ResultField {
	rows, _ := q.run(recs)
	return rows
}

func (q *Query) run(recs []Record) ([][]ResultField, int) {
	rows := make([]queryRow, len(recs))
	for i := range recs {
		rows[i].event = &recs[i]
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].event.Timestamp > rows[j].event.Timestamp
	})
	matched := len(rows)
	for i, step := range q.steps {
		rows = step(rows)
		if i+1 == q.lastEventFilter {
			matched = len(rows)
		}
	}
	fields := q.fields
	if q.display != nil {
		fields = q.display
	}
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
	}
	results := make([][]ResultField, len(rows))
	for i, row := range rows {
		results[i] = make([]ResultField, 0, len(fields)+1)
		for _, field := range fields {
			if value, ok := row.get(field); ok {
				results[i] = append(results[i], ResultField{field, value})
			}
		}
		if r := row.event; r != nil {
			results[i] = append(results[i], ResultField{"@ptr", fmt.Sprintf("%s/%s/%d", r.Account, r.Stream, r.Timestamp)})
		}
	}
	return results, matched
}

func sortRows(field string, descending bool) queryStep {
	return func(rows []queryRow) []queryRow {
		sort.SliceStable(rows, func(i, j int) bool {
			if field == "@timestamp" && rows[i].event != nil && rows[j].event != nil {
				_, leftAlias := rows[i].values[field]
				_, rightAlias := rows[j].values[field]
				if !leftAlias && !rightAlias {
					order := cmp.Compare(rows[i].event.Timestamp, rows[j].event.Timestamp)
					return (descending && order > 0) || (!descending && order < 0)
				}
			}
			a, _ := rows[i].get(field)
			b, _ := rows[j].get(field)
			if descending {
				a, b = b, a
			}
			return compareValues(a, b) < 0
		})
		return rows
	}
}

func deduplicate(fields []string) queryStep {
	return func(rows []queryRow) []queryRow {
		seen := make(map[string]bool)
		return slices.DeleteFunc(rows, func(row queryRow) bool {
			key, complete := groupKey(row, fields)
			if !complete {
				return false
			}
			duplicate := seen[key]
			seen[key] = true
			return duplicate
		})
	}
}

const timestampFormat = "2006-01-02 15:04:05.000"

func formatTimestamp(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(timestampFormat)
}

func numericValue(s string) (float64, bool) {
	if n, ok := number(s); ok {
		return n, true
	}
	ts, err := time.Parse(timestampFormat, s)
	return float64(ts.UnixMilli()), err == nil
}
