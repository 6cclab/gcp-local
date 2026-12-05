package asl

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

var comparisons = []string{"Equals", "LessThan", "LessThanEquals", "GreaterThan", "GreaterThanEquals"}

func (e Env) Choice(rule Object) bool {
	for _, key := range []string{"And", "Or"} {
		if children, ok := rule[key]; ok {
			for _, child := range Objects(children) {
				if match := e.Choice(child); match == (key == "Or") {
					return match
				}
			}
			return key == "And"
		}
	}
	if child, ok := rule["Not"].(Object); ok {
		return !e.Choice(child)
	}
	left, present := e.Lookup(String(rule, "Variable"))
	_, boolean := left.(bool)
	_, numeric := left.(float64)
	str, text := left.(string)
	_, timestamp := time.Parse(time.RFC3339Nano, str)
	for key, actual := range map[string]bool{
		"IsPresent": present, "IsNull": left == nil, "IsBoolean": boolean, "IsNumeric": numeric,
		"IsString": text, "IsTimestamp": timestamp == nil,
	} {
		if expected, ok := rule[key].(bool); ok {
			return (present || key == "IsPresent") && actual == expected
		}
	}
	if !present {
		return false
	}
	if pattern, ok := rule["StringMatches"].(string); ok {
		return text && glob(pattern, str)
	}
	for _, kind := range []string{"String", "Numeric", "Boolean", "Timestamp"} {
		for _, operator := range comparisons {
			key := kind + operator
			right, ok := rule[key]
			if !ok {
				if path, exists := rule[key+"Path"].(string); exists {
					right, ok = e.Lookup(path)
				}
			}
			if ok {
				return compare(kind, operator, left, right)
			}
		}
	}
	return false
}

func glob(pattern, value string) bool {
	var expr strings.Builder
	expr.WriteString("(?s)^")
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '*' {
			expr.WriteString(".*")
			continue
		}
		if pattern[i] == '\\' && i+1 < len(pattern) {
			i++
		}
		expr.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
	}
	expr.WriteByte('$')
	matched, _ := regexp.MatchString(expr.String(), value)
	return matched
}

func compare(kind, operator string, left, right any) bool {
	var order int
	switch kind {
	case "Numeric":
		l, lok := left.(float64)
		r, rok := right.(float64)
		if !lok || !rok {
			return false
		}
		if l < r {
			order = -1
		} else if l > r {
			order = 1
		}
	case "Boolean":
		l, lok := left.(bool)
		r, rok := right.(bool)
		return lok && rok && operator == "Equals" && l == r
	case "String", "Timestamp":
		l, lok := left.(string)
		r, rok := right.(string)
		if !lok || !rok {
			return false
		}
		if kind == "Timestamp" {
			l, le := time.Parse(time.RFC3339Nano, l)
			r, re := time.Parse(time.RFC3339Nano, r)
			if le != nil || re != nil {
				return false
			}
			order = l.Compare(r)
		} else {
			order = strings.Compare(l, r)
		}
	}
	switch operator {
	case "Equals":
		return order == 0
	case "LessThan":
		return order < 0
	case "LessThanEquals":
		return order <= 0
	case "GreaterThan":
		return order > 0
	case "GreaterThanEquals":
		return order >= 0
	}
	return false
}

type Failure struct{ Error, Cause string }

func MatchError(rule Object, code string) bool {
	if code == "States.Runtime" || code == "States.DataLimitExceeded" {
		return false
	}
	names, _ := rule["ErrorEquals"].([]any)
	return slices.Contains(names, any(code)) || slices.Contains(names, any("States.ALL")) ||
		(code != "States.Timeout" && slices.Contains(names, any("States.TaskFailed")))
}

func RetryDelay(rule Object, attempts int, random func() float64) (time.Duration, bool) {
	limit := fieldNumber(rule, "MaxAttempts", 3)
	if float64(attempts) >= limit {
		return 0, false
	}
	delay := fieldNumber(rule, "IntervalSeconds", 1) * math.Pow(fieldNumber(rule, "BackoffRate", 2), float64(attempts))
	delay = min(delay, fieldNumber(rule, "MaxDelaySeconds", float64(math.MaxInt64/int64(time.Second))))
	if rule["JitterStrategy"] == "FULL" && random != nil {
		delay *= random()
	}
	return time.Duration(delay * float64(time.Second)), true
}

func fieldNumber(o Object, key string, fallback float64) float64 {
	if value, ok := o[key].(float64); ok {
		return value
	}
	return fallback
}

func Catch(rule Object, input any, failure *Failure) (any, error) {
	return Merge(input, Object{"Error": failure.Error, "Cause": failure.Cause}, rule)
}

func Duration(e Env, fields Object, field string) (time.Duration, error) {
	value, exists := fields[field]
	if path, ok := fields[field+"Path"].(string); ok {
		value, exists = e.Lookup(path)
		if !exists {
			return 0, fmt.Errorf("%s could not be found", path)
		}
	}
	if !exists {
		return 0, nil
	}
	number, ok := value.(float64)
	if !ok || number < 0 || number != math.Trunc(number) || number > float64(math.MaxInt32) {
		return 0, fmt.Errorf("%s must be a nonnegative integer", field)
	}
	return time.Duration(number) * time.Second, nil
}
