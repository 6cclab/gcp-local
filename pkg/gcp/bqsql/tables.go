// Package bqsql finds direct table reads in GoogleSQL.
package bqsql

import (
	"fmt"
	"regexp"
	"strings"
)

type Table struct {
	Project, Dataset, Name string
}

type Reference struct {
	Table
	Start, End int
	Aliased    bool
}

// Tokenize strings and comments as units so they cannot become table names.
var tokens = regexp.MustCompile("(?s)/\\*.*?\\*/|(?:--|#)[^\\n]*|\x60[^\x60]*\x60|'''(?:\\\\.|.)*?'''|\"\"\"(?:\\\\.|.)*?\"\"\"|'(?:\\\\.|[^'\\\\])*'|\"(?:\\\\.|[^\"\\\\])*\"|[a-zA-Z0-9_$*-]+|[^\\s]")

// References locates direct FROM and JOIN operands, including comma joins.
// It does not resolve views, table functions, dynamic SQL or wildcard tables.
func References(sql, project, defaultProject, dataset string) []Reference {
	var indexes [][]int
	for _, span := range tokens.FindAllStringIndex(sql, -1) {
		value := sql[span[0]:span[1]]
		if strings.HasPrefix(value, "--") || strings.HasPrefix(value, "#") || strings.HasPrefix(value, "/*") {
			continue
		}
		indexes = append(indexes, span)
	}
	at := func(i int) string {
		if i >= len(indexes) {
			return ""
		}
		return sql[indexes[i][0]:indexes[i][1]]
	}

	// A CTE name shadows the default dataset only inside its query scope.
	closes := map[int]int{}
	scope := make([]int, len(indexes))
	var groups []int
	for i := range indexes {
		scope[i] = -1
		if len(groups) > 0 {
			scope[i] = groups[len(groups)-1]
		}
		switch at(i) {
		case "(":
			groups = append(groups, i)
		case ")":
			if len(groups) > 0 {
				closes[groups[len(groups)-1]] = i
				groups = groups[:len(groups)-1]
			}
		}
	}
	type visibility struct{ start, end int }
	ctes := map[string][]visibility{}
	recursive := map[int]bool{}
	for i := range indexes {
		if strings.EqualFold(at(i), "with") {
			recursive[scope[i]] = strings.EqualFold(at(i+1), "recursive")
		}
		if !identifier(at(i)) || !strings.EqualFold(at(i+1), "as") || at(i+2) != "(" {
			continue
		}
		start := closes[i+2] + 1
		if recursive[scope[i]] {
			start = i + 3
		}
		end := len(indexes)
		if close, ok := closes[scope[i]]; ok {
			end = close
		}
		name := strings.ToLower(strings.Trim(at(i), "`"))
		ctes[name] = append(ctes[name], visibility{start, end})
	}
	isCTE := func(i int, name string) bool {
		for _, v := range ctes[strings.ToLower(name)] {
			if i >= v.start && i < v.end {
				return true
			}
		}
		return false
	}
	if defaultProject == "" {
		defaultProject = project
	}
	var refs []Reference

	type clause struct{ inFrom, expectFrom bool }
	clauses := []clause{{}}
	for i := range indexes {
		tok := strings.ToUpper(at(i))
		depth := len(clauses) - 1
		current := &clauses[depth]
		switch tok {
		case "(":
			clauses = append(clauses, clause{})
		case ")":
			if depth > 0 {
				clauses = clauses[:depth]
			}
		case "SELECT", "DELETE":
			current.expectFrom = true
			current.inFrom = false
		case "EXCEPT":
			// SELECT * EXCEPT (column) still expects its FROM clause.
			if !current.expectFrom || at(i+1) != "(" {
				*current = clause{}
			}
		case "WHERE", "GROUP", "ORDER", "HAVING", "QUALIFY", "LIMIT", "WINDOW", "UNION", "INTERSECT", ";":
			*current = clause{}
		}
		if tok == "FROM" {
			if !current.expectFrom || i > 0 && strings.EqualFold(at(i-1), "DISTINCT") {
				continue
			}
			current.expectFrom = false
			current.inFrom = true
		} else if (tok != "JOIN" && tok != ",") || !current.inFrom {
			continue
		}
		j := i + 1
		if !identifier(at(j)) {
			continue
		}
		name := strings.Trim(at(j), "`")
		for (at(j+1) == "." || at(j+1) == ":") && identifier(at(j+2)) {
			name += "." + strings.Trim(at(j+2), "`")
			j += 2
		}
		if at(j+1) == "(" || strings.Contains(strings.ToUpper(name), "INFORMATION_SCHEMA") {
			continue
		}
		var table Table
		switch parts := strings.Split(strings.Replace(name, ":", ".", 1), "."); len(parts) {
		case 1:
			if dataset == "" || isCTE(i, name) {
				continue
			}
			table = Table{defaultProject, dataset, name}
		case 2:
			table = Table{project, parts[0], parts[1]}
		case 3:
			table = Table{parts[0], parts[1], parts[2]}
		default:
			continue
		}
		next := strings.ToUpper(at(j + 1))
		aliased := identifier(next)
		switch next {
		case "WHERE", "GROUP", "ORDER", "HAVING", "QUALIFY", "LIMIT", "WINDOW", "UNION", "EXCEPT", "INTERSECT",
			"JOIN", "ON", "USING", "LEFT", "RIGHT", "INNER", "OUTER", "FULL", "CROSS", "NATURAL", "FOR", "TABLESAMPLE", "PIVOT", "UNPIVOT":
			aliased = false
		}
		refs = append(refs, Reference{table, indexes[i+1][0], indexes[j][1], aliased})
	}
	return refs
}

func identifier(s string) bool {
	if s == "" {
		return false
	}
	c := s[0]
	return c == '`' || c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

func Quote(name string) string {
	return "`" + strings.ReplaceAll(strings.ReplaceAll(name, "\\", "\\\\"), "`", "\\`") + "`"
}

func (t Table) SQL() string { return Quote(t.Project + "." + t.Dataset + "." + t.Name) }

// Rewrite applies replacements and preserves each source's implicit alias.
func Rewrite(sql string, refs []Reference, replace func(Table) (string, error)) (string, error) {
	var out strings.Builder
	last := 0
	for _, ref := range refs {
		if ref.Start < last {
			continue
		}
		value, err := replace(ref.Table)
		if err != nil {
			return "", err
		}
		if value == "" {
			continue
		}
		out.WriteString(sql[last:ref.Start])
		out.WriteString(value)
		if !ref.Aliased {
			out.WriteString(" AS " + Quote(ref.Name))
		}
		last = ref.End
	}
	out.WriteString(sql[last:])
	return out.String(), nil
}

// ValidatePredicate checks that an expression can be safely parenthesized in
// a generated WHERE clause. The SQL engine validates types and operators.
func ValidatePredicate(expression string) error {
	var stack []string
	for _, token := range tokens.FindAllString(expression, -1) {
		switch strings.ToUpper(token) {
		case "(":
			stack = append(stack, ")")
		case "[":
			stack = append(stack, "]")
		case ")", "]":
			if len(stack) == 0 || token != stack[len(stack)-1] {
				return fmt.Errorf("unbalanced predicate")
			}
			stack = stack[:len(stack)-1]
		case ";", "SELECT", "EXECUTE":
			return fmt.Errorf("expected a single predicate expression without subqueries")
		}
	}
	if len(stack) != 0 {
		return fmt.Errorf("unbalanced predicate")
	}
	return nil
}
