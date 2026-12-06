package asl

import (
	"fmt"
	"strings"
)

// JSONata 2.0 adds two operators that blues/jsonata-go (a 1.x port) cannot
// parse: the Elvis operator `a ?: b` (b when a is falsy) and the coalescing
// operator `a ?? b` (b when a is undefined). rewriteOperators turns each into
// plain 1.x syntax, which evaluates the left operand once:
//
//	a ?: b   ->  ($v := a; $v ? $v : (b))
//	a ?? b   ->  ($v := a; $exists($v) ? $v : (b))
//
// As in JSONata 2.0's parser, both operators bind at 40 on the left: tighter
// than `and`, `or` and `?`, as tight as `=` and `<`, looser than `&` and
// arithmetic. Their right operand is parsed at the lowest precedence, so
// `a ?? b ?? c` is `a ?? (b ?? c)`. The left operand therefore starts after
// the closest `,` `;` `:=` `?` `:` `?:` `??` `and` `or` or opening bracket
// before the operator. The right operand runs to the
// closest `,` `;` closing bracket or unpaired `:` after it (a `?` inside the
// operand takes the next `:` for its own else branch).

type opToken struct {
	kind       byte // 's' string or name, 'n' number or word, 'v' variable, 'r' regex, 'o' operator, '(' open, ')' close
	start, end int
	text       string
}

// scanOps splits JSONata source into tokens, skipping comments and white
// space. Strings, backtick names and regular expressions stay whole, so the
// operators are never found inside them.
func scanOps(src string) []opToken {
	var tokens []opToken
	operandEnd := false // the previous token ends an operand, so `/` divides
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				i = len(src)
			} else {
				i += end + 4
			}
		case c == '"' || c == '\'' || c == '`':
			j := i + 1
			for j < len(src) && src[j] != c {
				if src[j] == '\\' && c != '`' {
					j++
				}
				j++
			}
			j = min(j+1, len(src))
			tokens = append(tokens, opToken{'s', i, j, src[i:j]})
			operandEnd, i = true, j
		case c == '/' && !operandEnd:
			j := i + 1
			for j < len(src) && src[j] != '/' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			j = min(j+1, len(src))
			for j < len(src) && (src[j] == 'i' || src[j] == 'm') {
				j++
			}
			tokens = append(tokens, opToken{'r', i, j, src[i:j]})
			operandEnd, i = true, j
		case c == '(' || c == '[' || c == '{':
			tokens = append(tokens, opToken{'(', i, i + 1, string(c)})
			operandEnd, i = false, i+1
		case c == ')' || c == ']' || c == '}':
			tokens = append(tokens, opToken{')', i, i + 1, string(c)})
			operandEnd, i = true, i+1
		case c >= '0' && c <= '9':
			j := i
			for j < len(src) {
				d := src[j]
				switch {
				case d >= '0' && d <= '9':
					j++
				case d == '.' && j+1 < len(src) && src[j+1] >= '0' && src[j+1] <= '9':
					j++
				case (d == 'e' || d == 'E') && j+1 < len(src) && (src[j+1] >= '0' && src[j+1] <= '9' || src[j+1] == '+' || src[j+1] == '-'):
					j += 2
				default:
					goto number
				}
			}
		number:
			tokens = append(tokens, opToken{'n', i, j, src[i:j]})
			operandEnd, i = true, j
		case c == '$':
			j := i + 1
			for j < len(src) && isNameByte(src[j]) {
				j++
			}
			if j == i+1 && j < len(src) && src[j] == '$' {
				j++
			}
			tokens = append(tokens, opToken{'v', i, j, src[i:j]})
			operandEnd, i = true, j
		case isNameByte(c):
			j := i
			for j < len(src) && isNameByte(src[j]) {
				j++
			}
			word := src[i:j]
			tokens = append(tokens, opToken{'n', i, j, word})
			operandEnd = word != "and" && word != "or" && word != "in"
			i = j
		default:
			width := 1
			for _, op := range []string{"?:", "??", ":=", "!=", "<=", ">=", "~>", "..", "**"} {
				if strings.HasPrefix(src[i:], op) {
					width = 2
					break
				}
			}
			tokens = append(tokens, opToken{'o', i, i + width, src[i : i+width]})
			operandEnd, i = false, i+width
		}
	}
	return tokens
}

func isNameByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// rewriteOperators replaces every `?:` and `??` in source. Source without
// either operator, or with one that lacks an operand, comes back unchanged
// (the parser then reports it).
func rewriteOperators(source string) string {
	if !strings.Contains(source, "?:") && !strings.Contains(source, "??") {
		return source
	}
	for counter := 1; ; counter++ {
		tokens := scanOps(source)
		at := -1
		for i := len(tokens) - 1; i >= 0; i-- {
			if tokens[i].kind == 'o' && (tokens[i].text == "?:" || tokens[i].text == "??") {
				at = i
				break
			}
		}
		if at < 0 {
			return source
		}
		first, last := operandBounds(tokens, at)
		if first == at || last == at {
			return source
		}
		left := source[tokens[first].start:tokens[at].start]
		right := source[tokens[at].end:tokens[last].end]
		variable := fmt.Sprintf("$_op%d", counter)
		test := variable
		if tokens[at].text == "??" {
			test = "$exists(" + variable + ")"
		}
		replacement := fmt.Sprintf("(%s := %s; %s ? %s : (%s))", variable, strings.TrimSpace(left), test, variable, strings.TrimSpace(right))
		source = source[:tokens[first].start] + replacement + source[tokens[last].end:]
	}
}

// operandBounds returns the first token of the left operand and the last
// token of the right operand of the operator at index at. A bound equal to at
// means that operand is missing.
func operandBounds(tokens []opToken, at int) (first, last int) {
	first = at
	depth := 0
scanBack:
	for i := at - 1; i >= 0; i-- {
		t := tokens[i]
		switch {
		case t.kind == ')':
			depth++
		case t.kind == '(':
			if depth == 0 {
				break scanBack
			}
			depth--
		case depth == 0 && t.kind == 'o' && (t.text == "," || t.text == ";" || t.text == ":=" || t.text == "?" || t.text == ":" || t.text == "?:" || t.text == "??"):
			break scanBack
		case depth == 0 && t.kind == 'n' && (t.text == "and" || t.text == "or"):
			// and (30) and or (25) bind looser than ?: and ?? (40).
			break scanBack
		}
		first = i
	}
	last = at
	depth = 0
	ternaries := 0
scanForward:
	for i := at + 1; i < len(tokens); i++ {
		t := tokens[i]
		switch {
		case t.kind == '(':
			depth++
		case t.kind == ')':
			if depth == 0 {
				break scanForward
			}
			depth--
		case depth == 0 && t.kind == 'o':
			switch t.text {
			case ",", ";":
				break scanForward
			case "?":
				ternaries++
			case ":":
				if ternaries == 0 {
					break scanForward
				}
				ternaries--
			}
		}
		last = i
	}
	return first, last
}
