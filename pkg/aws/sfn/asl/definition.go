package asl

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
)

type Definition struct {
	Start   string
	States  map[string]Object
	Timeout float64
	// Language is the query language the states use unless they set their own.
	Language string
}

type Diagnostic struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Location string `json:"location,omitempty"`
}

func Parse(raw string) (*Definition, []Diagnostic) {
	diagnostics := []Diagnostic{}
	var object Object
	if err := json.Unmarshal([]byte(raw), &object); err != nil || object == nil {
		return nil, []Diagnostic{{Severity: "ERROR", Code: "INVALID_JSON_DESCRIPTION", Message: "Invalid JSON"}}
	}
	definition := validate(object, "", nil, JSONPath, &diagnostics)
	return definition, diagnostics
}

func validate(object Object, location string, outer Object, inherited string, diagnostics *[]Diagnostic) *Definition {
	add := func(code, path, message string) {
		*diagnostics = append(*diagnostics, Diagnostic{"ERROR", code, message, location + path})
	}
	language := func(fields Object, path, inherited string) string {
		value, ok := fields["QueryLanguage"]
		if !ok {
			return inherited
		}
		if value != JSONPath && value != JSONata {
			add("SCHEMA_VALIDATION_FAILED", path+"/QueryLanguage", "QueryLanguage must be JSONPath or JSONata.")
			return inherited
		}
		return value.(string)
	}
	machineLanguage := language(object, "", inherited)
	if timeout, ok := object["TimeoutSeconds"]; ok && !integerField(timeout, 1, math.MaxInt32) {
		add("SCHEMA_VALIDATION_FAILED", "/TimeoutSeconds", "TimeoutSeconds must be a positive integer.")
	}
	definition := &Definition{Start: String(object, "StartAt"), States: map[string]Object{}, Timeout: Number(object["TimeoutSeconds"]), Language: machineLanguage}
	states, _ := object["States"].(Object)
	for name, value := range states {
		definition.States[name], _ = value.(Object)
	}
	if definition.Start == "" {
		add("SCHEMA_VALIDATION_FAILED", "", "These fields are required: [StartAt]")
	}
	checkTarget := func(target, path, field string) {
		if target == "" {
			add("MISSING_TRANSITION_TARGET", path, "Missing required field '"+field+"'")
			return
		}
		if _, ok := states[target]; !ok {
			add("MISSING_TRANSITION_TARGET", path, fmt.Sprintf("Missing 'Next' target: %s", target))
		}
	}
	if definition.Start != "" {
		checkTarget(definition.Start, "/StartAt", "StartAt")
	}
	if len(states) == 0 {
		add("SCHEMA_VALIDATION_FAILED", "/States", "Value cannot be empty")
	}
	targets := map[string][]string{}
	locals := maps.Clone(outer)
	if locals == nil {
		locals = Object{}
	}
	for _, state := range definition.States {
		blocks := append([]Object{state}, Objects(state["Catch"])...)
		blocks = append(blocks, Objects(state["Choices"])...)
		for _, block := range blocks {
			if assigns, ok := block["Assign"].(Object); ok {
				for name := range assigns {
					locals[name] = true
				}
			}
		}
	}
	var terminal bool
	for _, name := range slices.Sorted(maps.Keys(states)) {
		state := definition.States[name]
		path := "/States/" + strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1")
		stateLanguage := language(state, path, machineLanguage)
		if len([]rune(name)) > 80 || name == "" {
			add("INVALID_STATE_NAME", path, "State name must contain between 1 and 80 characters.")
		}
		link := func(fields Object, field, suffix string) {
			next := String(fields, field)
			checkTarget(next, path+suffix+"/"+field, field)
			targets[name] = append(targets[name], next)
		}
		kind := String(state, "Type")
		end, endValid := state["End"].(bool)
		if _, exists := state["End"]; exists && !endValid {
			add("SCHEMA_VALIDATION_FAILED", path+"/End", "End must be a boolean.")
		}
		if kind == "Succeed" || kind == "Fail" || kind == "Choice" {
			for _, field := range []string{"End", "Next"} {
				if _, ok := state[field]; ok {
					add("SCHEMA_VALIDATION_FAILED", path+"/"+field, kind+" states do not support "+field+".")
				}
			}
		}
		validateFields(state, path, stateLanguage, add)
		validateQuery(state, kind, path, stateLanguage, add)
		switch kind {
		case "Succeed", "Fail":
			terminal = true
		case "Choice":
			choices := Objects(state["Choices"])
			if len(choices) == 0 {
				add("SCHEMA_VALIDATION_FAILED", path+"/Choices", "Choices must contain at least one rule.")
			}
			for i, choice := range choices {
				suffix := fmt.Sprintf("/Choices/%d", i)
				link(choice, "Next", suffix)
				if stateLanguage == JSONata {
					if !validCondition(choice) {
						add("SCHEMA_VALIDATION_FAILED", path+suffix, "A Choice rule needs a Condition that is a JSONata expression or a boolean.")
					}
				} else if !validChoice(choice) {
					add("SCHEMA_VALIDATION_FAILED", path+suffix, "Invalid Choice rule.")
				}

			}
			if _, ok := state["Default"]; ok {
				link(state, "Default", "")
			}
		case "Pass", "Task", "Wait", "Parallel", "Map":
			if end {
				terminal = true
				if _, ok := state["Next"]; ok {
					add("SCHEMA_VALIDATION_FAILED", path, "A state can have either 'Next' or 'End'.")
				}
			} else {
				link(state, "Next", "")
			}
		default:
			add("SCHEMA_VALIDATION_FAILED", path+"/Type", fmt.Sprintf("Invalid state type %q", kind))
		}
		for i, catcher := range Objects(state["Catch"]) {
			link(catcher, "Next", fmt.Sprintf("/Catch/%d", i))
		}
		switch kind {
		case "Task":
			if String(state, "Resource") == "" {
				add("SCHEMA_VALIDATION_FAILED", path+"/Resource", "Missing required field 'Resource'")
			}
		case "Wait":
			count := 0
			for _, key := range []string{"Seconds", "SecondsPath", "Timestamp", "TimestampPath"} {
				if _, ok := state[key]; ok {
					count++
				}
			}
			if count != 1 {
				add("SCHEMA_VALIDATION_FAILED", path, "Wait states must specify exactly one of Seconds, SecondsPath, Timestamp, or TimestampPath.")
			}
		case "Parallel":
			branches := Objects(state["Branches"])
			if len(branches) == 0 {
				add("SCHEMA_VALIDATION_FAILED", path+"/Branches", "Branches must contain at least one state machine.")
			}
			for i, branch := range branches {
				validate(branch, location+fmt.Sprintf("%s/Branches/%d", path, i), locals, machineLanguage, diagnostics)
			}
		case "Map":
			processor, key := Processor(state)
			validateMap(state, processor, path, stateLanguage, add)
			validate(processor, location+path+"/"+key, locals, machineLanguage, diagnostics)
		}
		blocks := append([]Object{state}, Objects(state["Catch"])...)
		blocks = append(blocks, Objects(state["Choices"])...)
		for _, block := range blocks {
			if raw, exists := block["Assign"]; exists {
				values, ok := raw.(Object)
				if !ok {
					add("SCHEMA_VALIDATION_FAILED", path+"/Assign", "Assign must be an object.")
					continue
				}
				for _, variable := range slices.Sorted(maps.Keys(values)) {
					if !validVariable(variable) || variable == "states" {
						add("SCHEMA_VALIDATION_FAILED", path+"/Assign", fmt.Sprintf("Invalid variable name %q", variable))
					}
					if _, shadowed := outer[variable]; shadowed {
						add("SCHEMA_VALIDATION_FAILED", path+"/Assign", fmt.Sprintf("Variable %q is already defined in an outer scope", variable))
					}
				}
			}
		}
	}
	if !terminal {
		add("MISSING_END_STATE", "", "Workflow has no terminal state")
	}
	visited := map[string]bool{}
	pending := []string{definition.Start}
	for len(pending) > 0 {
		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if visited[next] {
			continue
		}
		visited[next] = true
		pending = append(pending, targets[next]...)
	}
	if _, ok := states[definition.Start]; ok {
		for _, name := range slices.Sorted(maps.Keys(states)) {
			if !visited[name] {
				add("MISSING_TRANSITION_TARGET", "/States/"+name, fmt.Sprintf("State %q is not reachable.", name))
			}
		}
	}
	return definition
}

type reportDiagnostic func(code, path, message string)

func integerField(value any, minimum, maximum float64) bool {
	number, ok := value.(float64)
	return ok && number >= minimum && number <= maximum && number == math.Trunc(number)
}

func validateFields(state Object, path, language string, add reportDiagnostic) {
	invalid := func(field, message string) { add("SCHEMA_VALIDATION_FAILED", path+"/"+field, message) }
	for _, field := range []string{"InputPath", "OutputPath", "ResultPath", "ItemsPath", "SecondsPath", "TimestampPath", "TimeoutSecondsPath", "HeartbeatSecondsPath", "MaxConcurrencyPath", "ToleratedFailureCountPath", "ToleratedFailurePercentagePath"} {
		value, present := state[field]
		// validateQuery reports path fields in a JSONata state.
		if !present || language == JSONata || value == nil && (field == "InputPath" || field == "OutputPath" || field == "ResultPath") {
			continue
		}
		expression, text := value.(string)
		root, segments, err := splitPath(expression)
		valid := text && err == nil
		if field == "ResultPath" {
			valid = valid && root == "$" && segments.Normal()
		}
		if !valid {
			invalid(field, "Invalid JSONPath for "+field+".")
		}
	}
	for _, field := range []string{"Parameters", "ResultSelector", "ItemSelector"} {
		if value, exists := state[field]; exists {
			if _, ok := value.(Object); !ok && !(language == JSONata && field == "ItemSelector" && isExpressionValue(value)) {
				invalid(field, field+" must be an object.")
			}
		}
	}
	for _, field := range []string{"Seconds", "TimeoutSeconds", "HeartbeatSeconds", "MaxConcurrency", "ToleratedFailureCount", "ToleratedFailurePercentage"} {
		if value, ok := state[field]; ok && !(language == JSONata && isExpressionValue(value)) {
			floor := float64(0)
			if field == "TimeoutSeconds" || field == "HeartbeatSeconds" {
				floor = 1
			}
			valid := integerField(value, floor, math.MaxInt32)
			if field == "ToleratedFailurePercentage" {
				number, ok := value.(float64)
				valid = ok && number >= 0 && number <= 100
			}
			if !valid {
				invalid(field, "Invalid value for "+field+".")
			}
			if _, ok := state[field+"Path"]; ok {
				invalid(field, "Specify either "+field+" or "+field+"Path.")
			}
		}
	}
	if value, ok := state["Timestamp"]; ok && !(language == JSONata && isExpressionValue(value)) {
		text, _ := value.(string)
		if _, err := time.Parse(time.RFC3339Nano, text); err != nil {
			invalid("Timestamp", "Timestamp must be an RFC 3339 timestamp.")
		}
	}
	for _, field := range []string{"Retry", "Catch"} {
		if value, ok := state[field]; ok {
			if _, ok := value.([]any); !ok {
				invalid(field, field+" must be an array.")
			}
		}
		rules := Objects(state[field])
		for i, rule := range rules {
			key := fmt.Sprintf("%s/%d", field, i)
			names, ok := rule["ErrorEquals"].([]any)
			if !ok || len(names) == 0 {
				invalid(key+"/ErrorEquals", "ErrorEquals must be a non-empty array of strings.")
			}
			for _, name := range names {
				if text, ok := name.(string); !ok || text == "" {
					invalid(key+"/ErrorEquals", "ErrorEquals must contain strings.")
				}
				if name == "States.ALL" && (len(names) != 1 || i != len(rules)-1) {
					invalid(key+"/ErrorEquals", "States.ALL must appear alone in the last rule.")
				}
			}
			if field == "Catch" {
				if value, exists := rule["ResultPath"]; exists && value != nil && language != JSONata {
					root, parts, err := splitPath(String(rule, "ResultPath"))
					valid := err == nil && root == "$" && parts.Normal()
					if !valid {
						invalid(key+"/ResultPath", "Invalid JSONPath for ResultPath.")
					}
				}
				continue
			}
			for _, option := range []string{"MaxAttempts", "IntervalSeconds", "MaxDelaySeconds"} {
				if value, ok := rule[option]; ok {
					minimum := float64(1)
					if option == "MaxAttempts" {
						minimum = 0
					}
					if !integerField(value, minimum, 99999999) {
						invalid(key+"/"+option, "Invalid value for "+option+".")
					}
				}
			}
			if value, ok := rule["BackoffRate"]; ok && Number(value) < 1 {
				invalid(key+"/BackoffRate", "BackoffRate must be at least 1.")
			}
			if value, ok := rule["JitterStrategy"]; ok && value != "FULL" && value != "NONE" {
				invalid(key+"/JitterStrategy", "JitterStrategy must be FULL or NONE.")
			}
		}
	}
}

func validChoice(rule Object) bool {
	for _, kind := range []string{"And", "Or"} {
		if value, ok := rule[kind]; ok {
			children := Objects(value)
			if len(children) == 0 {
				return false
			}
			for _, child := range children {
				if !validChoice(child) {
					return false
				}
			}
			return true
		}
	}
	if child, exists := rule["Not"]; exists {
		object, ok := child.(Object)
		return ok && validChoice(object)
	}
	if _, _, err := splitPath(String(rule, "Variable")); err != nil {
		return false
	}
	for _, key := range []string{"IsPresent", "IsNull", "IsBoolean", "IsNumeric", "IsString", "IsTimestamp"} {
		if _, ok := rule[key].(bool); ok {
			return true
		}
	}
	if _, ok := rule["StringMatches"].(string); ok {
		return true
	}
	for _, kind := range []string{"String", "Numeric", "Boolean", "Timestamp"} {
		for _, operator := range comparisons {
			if kind == "Boolean" && operator != "Equals" {
				continue
			}
			key := kind + operator
			if value, ok := rule[key]; ok {
				return compare(kind, "Equals", value, value)
			}
			if path, ok := rule[key+"Path"].(string); ok {
				_, _, err := splitPath(path)
				return err == nil
			}
		}
	}
	return false
}

func Processor(state Object) (Object, string) {
	if processor, ok := state["ItemProcessor"].(Object); ok {
		return processor, "ItemProcessor"
	}
	processor, _ := state["Iterator"].(Object)
	return processor, "Iterator"
}

func validVariable(name string) bool {
	letters := []rune(name)
	if len(letters) == 0 || len(letters) > 80 {
		return false
	}
	for i, r := range letters {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}
