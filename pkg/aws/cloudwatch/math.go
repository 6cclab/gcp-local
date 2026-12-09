package cloudwatch

import (
	"context"
	"database/sql"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type series map[int64]float64

type operand struct {
	scalar     *float64
	line       series
	lines      []series
	text       *string
	bandSource string
}

type mathContext struct {
	resolve    func(string) (operand, error)
	metrics    map[string]series
	band       func(string, series, float64) (operand, error)
	insight    func(string, string) (series, error)
	search     func(string, string, int32) ([]series, error)
	start, end int64
	period     int32
}

var quoted = regexp.MustCompile(`"([^"\\]|\\.)*"|'([^'\\]|\\.)*'`)
var queryID = regexp.MustCompile(`^[a-z][a-zA-Z0-9_]{0,254}$`)

func parseMath(expr string) (ast.Expr, error) {
	expr = quoted.ReplaceAllStringFunc(expr, func(s string) string {
		if s[0] == '\'' {
			return strconv.Quote(strings.ReplaceAll(s[1:len(s)-1], `\'`, "'"))
		}
		return s
	})
	if len(expr) > 4096 {
		return nil, protocol.Invalid("Metric expression is too long.")
	}
	node, err := parseExpression(expr)
	if err != nil {
		return nil, protocol.Invalid("Invalid metric expression: %v", err)
	}
	var unsupported error
	ast.Inspect(node, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name, ok := call.Fun.(*ast.Ident)
		if !ok {
			unsupported = protocol.Invalid("Invalid metric math function.")
			return false
		}
		switch name.Name {
		case "SUM", "AVG", "MIN", "MAX", "FILL", "METRICS", "RATE", "IF", "SEARCH", "ANOMALY_DETECTION_BAND", "INSIGHT_RULE_METRIC":
		default:
			unsupported = protocol.Invalid("Unsupported metric math function %s.", name.Name)
		}
		return unsupported == nil
	})
	return node, unsupported
}

// CloudWatch uses brackets for arrays and gives exponentiation higher
// precedence than multiplication. The Go scanner supplies numeric and
// quoted tokens, and the parser applies the metric math grammar.
type expressionParser struct {
	scanner scanner.Scanner
	token   token.Token
	literal string
	err     error
}

func parseExpression(text string) (ast.Expr, error) {
	p := &expressionParser{}
	file := token.NewFileSet().AddFile("expression", -1, len(text))
	p.scanner.Init(file, []byte(text), func(_ token.Position, msg string) {
		if p.err == nil {
			p.err = fmt.Errorf("%s", msg)
		}
	}, 0)
	p.next()
	node, err := p.expression(1, 0)
	if p.err != nil {
		return nil, p.err
	}
	if err != nil {
		return nil, err
	}
	if p.token != token.EOF {
		return nil, fmt.Errorf("unexpected token %q", p.tokenText())
	}
	return node, nil
}

func (p *expressionParser) next() {
	for {
		_, p.token, p.literal = p.scanner.Scan()
		if p.token != token.SEMICOLON || p.literal != "\n" {
			break
		}
	}
	if p.token == token.IDENT {
		switch p.literal {
		case "AND":
			p.token = token.LAND
		case "OR":
			p.token = token.LOR
		case "NOT":
			p.token = token.NOT
		}
	}
}

func (p *expressionParser) tokenText() string {
	if p.literal != "" {
		return p.literal
	}
	return p.token.String()
}

func (p *expressionParser) expression(minPrecedence, depth int) (ast.Expr, error) {
	if depth > 100 {
		return nil, fmt.Errorf("expression nesting exceeds 100")
	}
	left, err := p.atom(depth)
	if err != nil {
		return nil, err
	}
	for {
		op := p.token
		precedence := op.Precedence()
		rightPrecedence := precedence + 1
		if op == token.XOR {
			precedence, rightPrecedence = 7, 7
		}
		if precedence < minPrecedence {
			return left, nil
		}
		p.next()
		right, err := p.expression(rightPrecedence, depth+1)
		if err != nil {
			return nil, err
		}
		left = &ast.BinaryExpr{X: left, Op: op, Y: right}
	}
}

func (p *expressionParser) atom(depth int) (ast.Expr, error) {
	tok, literal := p.token, p.literal
	p.next()
	switch tok {
	case token.IDENT:
		id := ast.NewIdent(literal)
		if p.token != token.LPAREN {
			return id, nil
		}
		p.next()
		args, err := p.arguments(token.RPAREN, depth)
		return &ast.CallExpr{Fun: id, Args: args}, err
	case token.INT, token.FLOAT, token.STRING:
		return &ast.BasicLit{Kind: tok, Value: literal}, nil
	case token.LPAREN:
		node, err := p.expression(1, depth+1)
		if err != nil {
			return nil, err
		}
		if p.token != token.RPAREN {
			return nil, fmt.Errorf("expected closing parenthesis")
		}
		p.next()
		return &ast.ParenExpr{X: node}, nil
	case token.LBRACK:
		args, err := p.arguments(token.RBRACK, depth)
		return &ast.CompositeLit{Elts: args}, err
	case token.ADD, token.SUB, token.NOT:
		node, err := p.expression(6, depth+1)
		return &ast.UnaryExpr{Op: tok, X: node}, err
	default:
		if literal == "" {
			literal = tok.String()
		}
		return nil, fmt.Errorf("unexpected token %q", literal)
	}
}

func (p *expressionParser) arguments(close token.Token, depth int) ([]ast.Expr, error) {
	var args []ast.Expr
	if p.token != close {
		for {
			arg, err := p.expression(1, depth+1)
			if err != nil {
				return nil, err
			}
			args = append(args, arg)
			if p.token != token.COMMA {
				break
			}
			p.next()
		}
	}
	if p.token != close {
		return nil, fmt.Errorf("expected %q, found %q", close, p.tokenText())
	}
	p.next()
	return args, nil
}

func (c mathContext) eval(n ast.Expr) (operand, error) {
	switch x := n.(type) {
	case *ast.ParenExpr:
		return c.eval(x.X)
	case *ast.Ident:
		return c.resolve(x.Name)
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			v, err := strconv.Unquote(x.Value)
			return operand{text: &v}, err
		}
		v, err := strconv.ParseFloat(x.Value, 64)
		return operand{scalar: &v}, err
	case *ast.UnaryExpr:
		a, err := c.eval(x.X)
		if err != nil {
			return operand{}, err
		}
		switch x.Op {
		case token.ADD:
			return a, nil
		case token.SUB:
			return combine(operand{scalar: ptr(0.0)}, a, token.SUB)
		case token.NOT:
			return combine(a, operand{scalar: ptr(0.0)}, token.EQL)
		}
	case *ast.BinaryExpr:
		a, err := c.eval(x.X)
		if err != nil {
			return operand{}, err
		}
		b, err := c.eval(x.Y)
		if err != nil {
			return operand{}, err
		}
		return combine(a, b, x.Op)
	case *ast.CallExpr:
		return c.call(x)
	case *ast.CompositeLit:
		lines := []series{}
		for _, item := range x.Elts {
			v, err := c.eval(item)
			if err != nil {
				return operand{}, err
			}
			if v.line == nil {
				return operand{}, protocol.Invalid("Metric math arrays must contain time series.")
			}
			lines = append(lines, v.line)
		}
		return operand{lines: lines}, nil
	}
	return operand{}, protocol.Invalid("Unsupported metric math expression.")
}

func numberOp(a, b float64, op token.Token) float64 {
	switch op {
	case token.ADD:
		return a + b
	case token.SUB:
		return a - b
	case token.MUL:
		return a * b
	case token.QUO:
		return a / b
	case token.REM:
		return math.Mod(a, b)
	case token.XOR:
		return math.Pow(a, b)
	case token.EQL:
		if a == b {
			return 1
		}
	case token.NEQ:
		if a != b {
			return 1
		}
	case token.LSS:
		if a < b {
			return 1
		}
	case token.LEQ:
		if a <= b {
			return 1
		}
	case token.GTR:
		if a > b {
			return 1
		}
	case token.GEQ:
		if a >= b {
			return 1
		}
	case token.LAND:
		if a != 0 && b != 0 {
			return 1
		}
	case token.LOR:
		if a != 0 || b != 0 {
			return 1
		}
	}
	return 0
}

func (a operand) at(t int64) (float64, bool) {
	if a.scalar != nil {
		return *a.scalar, true
	}
	v, ok := a.line[t]
	return v, ok
}

func combine(a, b operand, op token.Token) (operand, error) {
	switch op {
	case token.ADD, token.SUB, token.MUL, token.QUO, token.REM, token.XOR, token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ, token.LAND, token.LOR:
	default:
		return operand{}, protocol.Invalid("Unsupported metric math operator %s.", op)
	}
	if a.lines != nil || b.lines != nil || a.text != nil || b.text != nil {
		return operand{}, protocol.Invalid("Operator %s requires numbers or time series.", op)
	}
	if a.scalar != nil && b.scalar != nil {
		return operand{scalar: ptr(numberOp(*a.scalar, *b.scalar, op))}, nil
	}
	out := series{}
	for _, line := range []series{a.line, b.line} {
		for t := range line {
			av, _ := a.at(t)
			bv, _ := b.at(t)
			v := numberOp(av, bv, op)
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				out[t] = v
			}
		}
	}
	return operand{line: out}, nil
}

func sortedTimes(s series) []int64 {
	keys := make([]int64, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (c mathContext) call(x *ast.CallExpr) (operand, error) {
	name := x.Fun.(*ast.Ident).Name
	args := make([]operand, 0, len(x.Args))
	for _, n := range x.Args {
		v, err := c.eval(n)
		if err != nil {
			return operand{}, err
		}
		args = append(args, v)
	}
	switch name {
	case "METRICS":
		filter := ""
		if len(args) == 1 && args[0].text != nil {
			filter = *args[0].text
		} else if len(args) != 0 {
			break
		}
		lines := []series{}
		ids := make([]string, 0, len(c.metrics))
		for id := range c.metrics {
			if strings.Contains(id, filter) {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		for _, id := range ids {
			lines = append(lines, c.metrics[id])
		}
		return operand{lines: lines}, nil
	case "INSIGHT_RULE_METRIC":
		if len(args) == 2 && args[0].text != nil && args[1].text != nil && c.insight != nil {
			line, err := c.insight(*args[0].text, *args[1].text)
			return operand{line: line}, err
		}
	case "SEARCH":
		if len(args) == 3 && args[0].text != nil && args[1].text != nil && args[2].scalar != nil && c.search != nil {
			p := *args[2].scalar
			if p > 0 && p <= math.MaxInt32 && p == math.Trunc(p) {
				lines, err := c.search(*args[0].text, *args[1].text, int32(p))
				return operand{lines: lines}, err
			}
		}
	case "SUM", "AVG", "MIN", "MAX":
		if len(args) == 1 && args[0].line != nil {
			var vals []float64
			for _, t := range sortedTimes(args[0].line) {
				vals = append(vals, args[0].line[t])
			}
			return operand{scalar: ptr(reduce(name, vals))}, nil
		}
		lines := []series{}
		for _, a := range args {
			switch {
			case a.lines != nil:
				lines = append(lines, a.lines...)
			case a.line != nil:
				lines = append(lines, a.line)
			default:
				return operand{}, protocol.Invalid("Invalid arguments to %s.", name)
			}
		}
		return operand{line: reduceSeries(name, lines)}, nil
	case "RATE":
		if len(args) != 1 || args[0].line == nil {
			break
		}
		line := args[0].line
		out := series{}
		keys := sortedTimes(line)
		for i := 1; i < len(keys); i++ {
			t, p := keys[i], keys[i-1]
			out[t] = (line[t] - line[p]) / (float64(t-p) / 1000)
		}
		return operand{line: out}, nil
	case "FILL":
		if len(args) != 2 || args[0].line == nil || c.period <= 0 {
			break
		}
		line, fill := args[0].line, args[1]
		method := value(fill.text)
		if fill.scalar == nil && fill.line == nil && method != "REPEAT" && method != "LINEAR" {
			break
		}
		keys := sortedTimes(line)
		out := series{}
		i := 0
		for t := c.start; t < c.end; t += int64(c.period) * 1000 {
			for i < len(keys) && keys[i] < t {
				i++
			}
			if v, ok := line[t]; ok {
				out[t] = v
				continue
			}
			if v, ok := fill.at(t); ok {
				out[t] = v
				continue
			}
			if i > 0 && method == "REPEAT" {
				out[t] = line[keys[i-1]]
			}
			if i > 0 && i < len(keys) && method == "LINEAR" {
				left, right := keys[i-1], keys[i]
				out[t] = line[left] + (line[right]-line[left])*float64(t-left)/float64(right-left)
			}
		}
		return operand{line: out}, nil
	case "IF":
		if len(args) != 2 && len(args) != 3 {
			break
		}
		if len(args) == 2 {
			args = append(args, operand{line: series{}})
		}
		cond := args[0]
		if cond.scalar != nil {
			if *cond.scalar != 0 {
				return args[1], nil
			}
			return args[2], nil
		}
		out := series{}
		for t, v := range cond.line {
			branch := args[2]
			if v != 0 {
				branch = args[1]
			}
			if n, ok := branch.at(t); ok {
				out[t] = n
			}
		}
		return operand{line: out}, nil
	case "ANOMALY_DETECTION_BAND":
		if len(args) >= 1 && len(args) <= 2 && args[0].line != nil && c.band != nil {
			if id, ok := x.Args[0].(*ast.Ident); ok {
				deviations := 2.0
				if len(args) == 2 {
					deviations = value(args[1].scalar)
				}
				if deviations > 0 && validNumber(deviations) {
					return c.band(id.Name, args[0].line, deviations)
				}
			}
		}
	}
	return operand{}, protocol.Invalid("Invalid arguments to %s.", name)
}

// Reduce an array of time series at each timestamp, treating missing
// datapoints within the array as zero.
func reduceSeries(name string, lines []series) series {
	out := series{}
	seen := map[int64]int{}
	for _, line := range lines {
		for ts, v := range line {
			current, ok := out[ts]
			switch {
			case !ok:
				out[ts] = v
			case name == "MIN":
				out[ts] = min(current, v)
			case name == "MAX":
				out[ts] = max(current, v)
			default:
				out[ts] = current + v
			}
			seen[ts]++
		}
	}
	for ts, v := range out {
		switch {
		case name == "AVG":
			out[ts] = v / float64(len(lines))
		case name == "MIN" && seen[ts] < len(lines):
			out[ts] = min(0, v)
		case name == "MAX" && seen[ts] < len(lines):
			out[ts] = max(0, v)
		}
	}
	return out
}

func reduce(name string, values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	switch name {
	case "MIN":
		return slices.Min(values)
	case "MAX":
		return slices.Max(values)
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	if name == "AVG" {
		sum /= float64(len(values))
	}
	return sum
}

type metricQuery struct {
	query     MetricDataQuery
	statement ast.Expr
}

func compileQueries(inputs []MetricDataQuery) (map[string]metricQuery, error) {
	if len(inputs) == 0 || len(inputs) > 500 {
		return nil, protocol.Invalid("Specify 1 to 500 metric data queries.")
	}
	out := map[string]metricQuery{}
	for _, q := range inputs {
		_, dup := out[q.Id]
		if dup || !queryID.MatchString(q.Id) || (q.MetricStat == nil) == (q.Expression == "") {
			return nil, protocol.Invalid("Invalid or duplicate metric query %q.", q.Id)
		}
		item := metricQuery{query: q}
		if m := q.MetricStat; m != nil {
			if m.Metric == nil || m.Metric.Namespace == "" || m.Metric.MetricName == "" || !validDimensions(m.Metric.Dimensions) || !validPeriod(value(m.Period)) || !validStat(m.Stat) || !validUnit(m.Unit) {
				return nil, protocol.Invalid("Invalid MetricStat for %s.", q.Id)
			}
		} else {
			stmt, err := parseMath(q.Expression)
			if err != nil {
				return nil, err
			}
			item.statement = stmt
		}
		out[q.Id] = item
	}
	return out, nil
}

func statLine(ctx context.Context, db *sql.DB, region string, m Metric, unit, stat string, period int32, start, end, cutoff time.Time) (series, map[int64]float64, error) {
	data, err := readMetric(ctx, db, region, m, unit, maxTime(start, cutoff), end, period)
	if err != nil {
		return nil, nil, err
	}
	line, counts := series{}, map[int64]float64{}
	for b, a := range buckets(data, period, start, false) {
		if v, ok := statistic(a, stat); ok {
			line[b.ts] = v
			counts[b.ts] = a.Count
		}
	}
	return line, counts, nil
}

var searchTerm = regexp.MustCompile(`(?i)^\s*(?:\{([^}]*)\})?\s*(.*)$`)
var searchFilter = regexp.MustCompile(`(?i)(MetricName|Namespace|[a-z0-9_/-]+)\s*=\s*"([^"]*)"`)

func (s *Service) search(ctx context.Context, db *sql.DB, region, expr, stat string, p int32, start, end time.Time) ([]series, error) {
	if !validStat(stat) || !validPeriod(p) {
		return nil, protocol.Invalid("Invalid SEARCH statistic or period.")
	}
	match := searchTerm.FindStringSubmatch(expr)
	if match == nil {
		return nil, protocol.Invalid("Invalid SEARCH expression.")
	}
	namespace := ""
	var dims []string
	if match[1] != "" {
		dims = strings.Split(match[1], ",")
		namespace = strings.Trim(strings.TrimSpace(dims[0]), `"`)
		dims = dims[1:]
	}
	all, err := metricsList(ctx, db, region, namespace, "", s.now().Add(-retention))
	if err != nil {
		return nil, err
	}
	filters := searchFilter.FindAllStringSubmatch(match[2], -1)
	text := strings.TrimSpace(searchFilter.ReplaceAllString(match[2], ""))
	out := []series{}
	for _, m := range all {
		if !searchMatches(m, dims, filters, text) {
			continue
		}
		line, _, err := statLine(ctx, db, region, m, "", stat, p, roundedStart(start, p), end, s.metricCutoff(p))
		if err != nil {
			return nil, err
		}
		out = append(out, line)
	}
	return out, nil
}

func searchMatches(m Metric, dims []string, filters [][]string, text string) bool {
	fields := map[string]string{"MetricName": m.MetricName, "Namespace": m.Namespace}
	all := m.Namespace + " " + m.MetricName
	for _, d := range m.Dimensions {
		fields[d.Name] = d.Value
		all += " " + d.Name + " " + d.Value
	}
	for _, name := range dims {
		if _, ok := fields[strings.Trim(strings.TrimSpace(name), `"`)]; !ok {
			return false
		}
	}
	for _, f := range filters {
		if fields[f[1]] != f[2] {
			return false
		}
	}
	if text != "" && !strings.Contains(strings.ToLower(all), strings.ToLower(strings.Trim(text, `"`))) {
		return false
	}
	return true
}

func (s *Service) runQueries(ctx context.Context, db *sql.DB, region string, in []MetricDataQuery, start, end time.Time) (map[string]operand, error) {
	return s.runMetricQueries(ctx, db, region, in, start, end, true)
}

func (s *Service) runMetricQueries(ctx context.Context, db *sql.DB, region string, in []MetricDataQuery, start, end time.Time, allowBand bool) (map[string]operand, error) {
	queries, err := compileQueries(in)
	if err != nil {
		return nil, err
	}
	lines := map[string]series{}
	results := map[string]operand{}
	latestStart := s.now().Add(-retention)
	defaultPeriod := int32(60)
	for _, q := range in {
		if m := q.MetricStat; m != nil {
			p := value(m.Period)
			defaultPeriod = p
			line, _, err := statLine(ctx, db, region, *m.Metric, m.Unit, m.Stat, p, roundedStart(start, p), end, s.metricCutoff(p))
			if err != nil {
				return nil, err
			}
			lines[q.Id] = line
			results[q.Id] = operand{line: line}
		}
	}
	visiting := map[string]bool{}
	var resolve func(string) (operand, error)
	resolve = func(id string) (operand, error) {
		if id == "REPEAT" || id == "LINEAR" {
			return operand{text: &id}, nil
		}
		if v, ok := results[id]; ok {
			return v, nil
		}
		q, ok := queries[id]
		if !ok || visiting[id] {
			return operand{}, protocol.Invalid("Invalid or circular metric query reference %s.", id)
		}
		visiting[id] = true
		defer delete(visiting, id)
		p := value(q.query.Period)
		if p == 0 {
			p = defaultPeriod
		}
		if !validPeriod(p) {
			return operand{}, protocol.Invalid("Invalid period for %s.", id)
		}
		from := bucketStart(maxTime(start, latestStart), roundedStart(start, p), p).UnixMilli()
		m := mathContext{resolve: resolve, metrics: lines, period: p, start: from, end: end.UnixMilli(), search: func(expr, stat string, p int32) ([]series, error) {
			return s.search(ctx, db, region, expr, stat, p, start, end)
		}}
		m.insight = func(rule, metric string) (series, error) {
			return s.insightLine(ctx, db, region, rule, metric, p, start, end)
		}
		if allowBand {
			m.band = func(id string, line series, deviations float64) (operand, error) {
				return s.bandQuery(ctx, db, region, queries, id, line, deviations, start, end)
			}
		}
		v, err := m.eval(q.statement)
		if err == nil {
			results[id] = v
		}
		return v, err
	}
	for _, q := range in {
		if _, err := resolve(q.Id); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (s *Service) getMetricData(ctx context.Context, in *GetMetricDataInput) (*GetMetricDataOutput, error) {
	if err := timeRange(in.StartTime, in.EndTime); err != nil {
		return nil, err
	}
	if in.ScanBy != "" && in.ScanBy != "TimestampAscending" && in.ScanBy != "TimestampDescending" {
		return nil, protocol.Invalid("Invalid ScanBy.")
	}
	limit := int(value(in.MaxDatapoints))
	if limit < 0 || in.MaxDatapoints != nil && limit == 0 {
		return nil, protocol.Invalid("MaxDatapoints must be positive.")
	}
	if limit == 0 {
		limit = 100800
	}
	db, region, err := s.database(ctx)
	if err != nil {
		return nil, err
	}
	values, err := s.runQueries(ctx, db, region, in.MetricDataQueries, in.StartTime.Time, in.EndTime.Time)
	if err != nil {
		return nil, err
	}
	type point struct {
		t int64
		i int
		v float64
	}
	var points []point
	out := &GetMetricDataOutput{}
	for _, q := range in.MetricDataQueries {
		if q.ReturnData != nil && !*q.ReturnData {
			continue
		}
		v := values[q.Id]
		streams := v.lines
		if v.line != nil {
			streams = []series{v.line}
		}
		if v.scalar != nil || v.text != nil {
			return nil, protocol.Invalid("Expression %s must return a time series.", q.Id)
		}
		if len(streams) == 0 {
			streams = []series{nil}
		}
		for j, line := range streams {
			label := q.Label
			if label == "" {
				label = q.Id
				if q.MetricStat != nil {
					label = q.MetricStat.Metric.MetricName
				}
			}
			if v.bandSource != "" {
				label += []string{" Lower Band", " Upper Band"}[j]
			} else if len(streams) > 1 {
				label += " " + strconv.Itoa(j+1)
			}
			i := len(out.MetricDataResults)
			out.MetricDataResults = append(out.MetricDataResults, MetricDataResult{Id: q.Id, Label: label, StatusCode: "Complete"})
			for t, v := range line {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					continue
				}
				points = append(points, point{t, i, v})
			}
		}
	}
	slices.SortFunc(points, func(a, b point) int {
		if a.t == b.t {
			return a.i - b.i
		}
		if (a.t < b.t) == (in.ScanBy == "TimestampAscending") {
			return -1
		}
		return 1
	})
	start, end, next, err := page(in.NextToken, limit, len(points))
	if err != nil {
		return nil, err
	}
	out.NextToken = next
	for _, p := range points[end:] {
		out.MetricDataResults[p.i].StatusCode = "PartialData"
	}
	for _, p := range points[start:end] {
		r := &out.MetricDataResults[p.i]
		r.Timestamps = append(r.Timestamps, protocol.At(time.UnixMilli(p.t)))
		r.Values = append(r.Values, p.v)
	}
	return out, nil
}
