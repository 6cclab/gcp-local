package cloudwatch

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	alarmState   = "ALARM"
	okState      = "OK"
	missingState = "INSUFFICIENT_DATA"
)

type alarmPoint struct {
	present, breaching bool
}

type comparison func(float64, float64) bool

var comparisons = map[string]comparison{
	"GreaterThanThreshold":          func(v, t float64) bool { return v > t },
	"GreaterThanOrEqualToThreshold": func(v, t float64) bool { return v >= t },
	"LessThanThreshold":             func(v, t float64) bool { return v < t },
	"LessThanOrEqualToThreshold":    func(v, t float64) bool { return v <= t },
}

func anomalyComparison(operator string) bool {
	return slices.Contains([]string{"LessThanLowerOrGreaterThanUpperThreshold", "LessThanLowerThreshold", "GreaterThanUpperThreshold"}, operator)
}

// evaluateAlarm receives the evaluation range ordered newest first. Real
// datapoints in the extra lookback replace missing datapoints in the window.
func evaluateAlarm(points []alarmPoint, n, m int, mode, previous string) string {
	present, breaching, oldestBreach := 0, 0, -1
	for i, p := range points {
		if !p.present {
			continue
		}
		present++
		if p.breaching {
			oldestBreach = i
			breaching++
		}
		if present == n {
			break
		}
	}
	missing := n - present
	if missing == 0 || mode == "notBreaching" {
		if breaching >= m {
			return alarmState
		}
		return okState
	}
	if mode == "breaching" {
		if breaching+missing >= m {
			return alarmState
		}
		return okState
	}
	if breaching+missing < m {
		return okState
	}
	if breaching >= m {
		return alarmState
	}
	if mode == "ignore" {
		if present > breaching {
			return okState
		}
		return previous
	}
	if oldestBreach >= m-1 && present == breaching {
		return alarmState
	}
	if present > breaching {
		return okState
	}
	return missingState
}

type rule struct {
	op, name    string
	left, right *rule
}

var ruleToken = regexp.MustCompile(`^\s*("(?:[^"\\]|\\.)*"|[()]|[^()"\s]+)`)

type ruleParser struct{ input, token string }

func (p *ruleParser) next() {
	if m := ruleToken.FindStringSubmatch(p.input); m != nil {
		p.token = m[1]
		p.input = p.input[len(m[0]):]
	} else {
		p.token = strings.TrimSpace(p.input)
		p.input = ""
	}
}
func (p *ruleParser) take(token string) bool {
	if p.token != token {
		return false
	}
	p.next()
	return true
}

func parseRule(text string) (*rule, error) {
	if len(text) > 10240 {
		return nil, fmt.Errorf("AlarmRule is too long")
	}
	p := ruleParser{input: text}
	p.next()
	r, err := p.parse(0, 0)
	if err != nil {
		return nil, err
	}
	if p.token != "" {
		return nil, fmt.Errorf("unexpected token %q", p.token)
	}
	return r, nil
}

func (p *ruleParser) parse(precedence, depth int) (*rule, error) {
	if depth > 100 {
		return nil, fmt.Errorf("AlarmRule nesting exceeds 100")
	}
	var left *rule
	var err error
	switch {
	case p.take("NOT"):
		left, err = p.parse(3, depth+1)
		left = &rule{op: "NOT", left: left}
	case p.take("("):
		left, err = p.parse(0, depth+1)
		if err == nil && !p.take(")") {
			err = fmt.Errorf("expected closing parenthesis")
		}
	default:
		op := p.token
		p.next()
		left = &rule{op: op}
		switch op {
		case "TRUE", "FALSE":
		case alarmState, okState, missingState:
			if !p.take("(") {
				return nil, fmt.Errorf("expected opening parenthesis after %s", op)
			}
			name := p.token
			if strings.HasPrefix(name, `"`) {
				name, err = strconv.Unquote(name)
			}
			if err != nil || name == "" || name == ")" || name == "(" {
				return nil, fmt.Errorf("expected an alarm name")
			}
			left.name = name
			p.next()
			if !p.take(")") {
				return nil, fmt.Errorf("expected closing parenthesis after alarm name")
			}
		default:
			return nil, fmt.Errorf("unexpected token %q", op)
		}
	}
	if err != nil {
		return nil, err
	}
	for {
		op := p.token
		strength := 0
		switch op {
		case "AND":
			strength = 2
		case "OR":
			strength = 1
		}
		if strength <= precedence {
			return left, nil
		}
		p.next()
		right, err := p.parse(strength, depth+1)
		if err != nil {
			return nil, err
		}
		left = &rule{op: op, left: left, right: right}
	}
}

func alarmName(name string) string {
	if _, tail, ok := strings.Cut(name, ":alarm:"); ok && strings.HasPrefix(name, "arn:") {
		return tail
	}
	return name
}

func (r *rule) eval(state func(string) string) bool {
	switch r.op {
	case "TRUE":
		return true
	case "FALSE":
		return false
	case "AND":
		return r.left.eval(state) && r.right.eval(state)
	case "OR":
		return r.left.eval(state) || r.right.eval(state)
	case "NOT":
		return !r.left.eval(state)
	default:
		return state(alarmName(r.name)) == r.op
	}
}
func (r *rule) references(name string) bool {
	return r != nil && (r.name != "" && alarmName(r.name) == name || r.left.references(name) || r.right.references(name))
}
