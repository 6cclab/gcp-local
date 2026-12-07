package workflow

import (
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Template token types, as the runner's TemplateTokenJsonConverter reads
// them (actions/runner src/Sdk/DTObjectTemplating/ObjectTemplating/Tokens/TokenType.cs).
const (
	tokenString     = 0
	tokenSequence   = 1
	tokenMapping    = 2
	tokenExpression = 3
)

// Token converts a YAML node to the runner's template token JSON: scalars
// stay bare JSON values, mappings and sequences become typed objects, and a
// string with ${{ }} in it becomes an expression the runner evaluates. A nil
// node is a nil token.
func Token(n *yaml.Node) any {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil
		}
		return Token(n.Content[0])
	case yaml.AliasNode:
		return Token(n.Alias)
	case yaml.MappingNode:
		pairs := make([]map[string]any, 0, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			pairs = append(pairs, map[string]any{"Key": scalarToken(n.Content[i]), "Value": Token(n.Content[i+1])})
		}
		if len(pairs) == 0 {
			return map[string]any{"type": tokenMapping}
		}
		return map[string]any{"type": tokenMapping, "map": pairs}
	case yaml.SequenceNode:
		items := make([]any, 0, len(n.Content))
		for _, e := range n.Content {
			items = append(items, Token(e))
		}
		if len(items) == 0 {
			return map[string]any{"type": tokenSequence}
		}
		return map[string]any{"type": tokenSequence, "seq": items}
	}
	return scalarToken(n)
}

// scalarToken is a scalar's token: a bool, number or null when YAML typed it
// so, an expression when it holds ${{ }}, and a string otherwise.
func scalarToken(n *yaml.Node) any {
	switch n.ShortTag() {
	case "!!null":
		return nil
	case "!!bool":
		b, err := strconv.ParseBool(n.Value)
		if err == nil {
			return b
		}
	case "!!int", "!!float":
		f, err := strconv.ParseFloat(n.Value, 64)
		if err == nil {
			return f
		}
	}
	return StringToken(n.Value)
}

// StringToken is the token for a string: the string itself, or an
// expression when it holds ${{ }}.
func StringToken(s string) any {
	expr, ok := Expression(s)
	if !ok {
		return s
	}
	return map[string]any{"type": tokenExpression, "expr": expr}
}

// Expression turns a string with ${{ }} into one expression, as GitHub
// does: a lone ${{ x }} is x, and "a ${{ x }} b" is format('a {0} b', x).
// It reports false for a string without any.
func Expression(s string) (string, bool) {
	if !strings.Contains(s, "${{") {
		return "", false
	}
	var format strings.Builder
	var args []string
	rest := s
	for {
		start := strings.Index(rest, "${{")
		if start < 0 {
			format.WriteString(escapeFormat(rest))
			break
		}
		end := strings.Index(rest[start:], "}}")
		if end < 0 {
			// An unclosed ${{ is text, as GitHub's parser would reject it
			// anyway; the runner reports the error when it evaluates.
			format.WriteString(escapeFormat(rest))
			break
		}
		format.WriteString(escapeFormat(rest[:start]))
		expr := strings.TrimSpace(rest[start+3 : start+end])
		fmt.Fprintf(&format, "{%d}", len(args))
		args = append(args, expr)
		rest = rest[start+end+2:]
	}
	if len(args) == 1 && format.String() == "{0}" {
		return args[0], true
	}
	return "format('" + format.String() + "', " + strings.Join(args, ", ") + ")", true
}

// escapeFormat escapes text for a format() string literal: quotes double,
// and braces double so format() doesn't read them as placeholders.
func escapeFormat(s string) string {
	s = strings.ReplaceAll(s, "'", "''")
	s = strings.ReplaceAll(s, "{", "{{")
	return strings.ReplaceAll(s, "}", "}}")
}
