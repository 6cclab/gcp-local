package authorization

import (
	"regexp"
	"strings"
)

type Check struct {
	Action string
	Fields map[string]any
}

// DynamoDBChecks resolves the IAM operations behind a transaction or a PartiQL request.
func DynamoDBChecks(operation string, fields map[string]any) ([]Check, bool) {
	switch operation {
	case "TransactGetItems", "TransactWriteItems":
		var checks []Check
		items, _ := fields["TransactItems"].([]any)
		for _, raw := range items {
			operations, _ := raw.(map[string]any)
			for key, value := range operations {
				item, _ := value.(map[string]any)
				action := map[string]string{"Get": "GetItem", "Put": "PutItem", "Update": "UpdateItem", "Delete": "DeleteItem", "ConditionCheck": "ConditionCheckItem"}[key]
				if action != "" && item != nil {
					checks = append(checks, Check{Action: "dynamodb:" + action, Fields: item})
				}
			}
		}
		return checks, true
	case "ExecuteStatement":
		return partiQLChecks([]any{fields}), true
	case "BatchExecuteStatement":
		statements, _ := fields["Statements"].([]any)
		return partiQLChecks(statements), true
	case "ExecuteTransaction":
		statements, _ := fields["TransactStatements"].([]any)
		return partiQLChecks(statements), true
	default:
		return nil, false
	}
}

var partiQLToken = regexp.MustCompile(`^(?:"(?:[^"]|"")*"|'(?:[^']|'')*'|[a-zA-Z0-9_-]+|[^\s"'])`)
var partiQLIdentifier = regexp.MustCompile(`^(?:"(?:[^"]|"")*"|[a-zA-Z0-9_-]+)$`)

func partiQLChecks(statements []any) []Check {
	checks := make([]Check, 0, len(statements))
	for _, value := range statements {
		input, _ := value.(map[string]any)
		text, _ := input["Statement"].(string)
		check, ok := partiQLCheck(text)
		if !ok {
			return nil
		}
		checks = append(checks, check)
	}
	return checks
}

func partiQLCheck(text string) (Check, bool) {
	var tokens []string
	for text = strings.TrimSpace(text); text != ""; text = strings.TrimSpace(text) {
		if strings.HasPrefix(text, "--") || strings.HasPrefix(text, "/*") {
			return Check{}, false
		}
		token := partiQLToken.FindString(text)
		if token == "" {
			return Check{}, false
		}
		tokens = append(tokens, token)
		text = text[len(token):]
	}
	if len(tokens) < 3 {
		return Check{}, false
	}
	keyword := func(i int) string { return strings.ToUpper(tokens[i]) }
	var action string
	table := 2
	switch keyword(0) {
	case "SELECT":
		action = "PartiQLSelect"
		for table = 1; table < len(tokens) && keyword(table) != "FROM"; table++ {
		}
		table++
	case "INSERT":
		if keyword(1) != "INTO" {
			return Check{}, false
		}
		action = "PartiQLInsert"
	case "UPDATE":
		action, table = "PartiQLUpdate", 1
	case "DELETE":
		if keyword(1) != "FROM" {
			return Check{}, false
		}
		action = "PartiQLDelete"
	default:
		return Check{}, false
	}
	if table >= len(tokens) || !partiQLIdentifier.MatchString(tokens[table]) {
		return Check{}, false
	}
	fields := map[string]any{"TableName": unquoteIdentifier(tokens[table])}
	if table+2 < len(tokens) && tokens[table+1] == "." {
		if action != "PartiQLSelect" || !partiQLIdentifier.MatchString(tokens[table+2]) {
			return Check{}, false
		}
		table += 2
		fields["IndexName"] = unquoteIdentifier(tokens[table])
	}
	for i, token := range tokens[1:] {
		switch strings.ToUpper(token) {
		case "SELECT", "JOIN", "UNION", "INTERSECT", "EXCEPT":
			return Check{}, false
		case "FROM":
			if action == "PartiQLSelect" && i+2 <= table || action == "PartiQLDelete" && i == 0 {
				continue
			}
			return Check{}, false
		case ";":
			if i+2 != len(tokens) {
				return Check{}, false
			}
		}
	}
	return Check{Action: "dynamodb:" + action, Fields: fields}, true
}

func unquoteIdentifier(text string) string {
	if strings.HasPrefix(text, `"`) {
		return strings.ReplaceAll(text[1:len(text)-1], `""`, `"`)
	}
	return text
}
