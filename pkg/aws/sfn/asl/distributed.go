package asl

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"time"
)

// MapRunSpec is everything a distributed Map state asks the service to run:
// where the items come from, how to shape them, and what to do with the child
// workflows' results. The interpreter has already evaluated every expression
// except the per-item ItemSelector, which Select applies.
type MapRunSpec struct {
	State         string
	Label         string
	ExecutionType string
	// Processor is the child workflow: StartAt, States and the query language.
	Processor Object
	Reader    *ReaderSpec
	// Items are the state's own items, used when there is no Reader.
	Items            []any
	Select           func(index int, item any, source string) (any, error)
	Batcher          *BatcherSpec
	MaxConcurrency   int
	ToleratedCount   float64
	ToleratedPercent float64
	HasTolerance     bool
	Writer           *WriterSpec
}

type ReaderSpec struct {
	Resource       string
	Arguments      Object
	InputType      string
	ManifestType   string
	Transformation string
	HeaderLocation string
	Headers        []string
	Delimiter      string
	ItemsPointer   string
	MaxItems       int
}

type BatcherSpec struct {
	MaxItems   int
	MaxBytes   int
	BatchInput any
}

// WriterSpec describes ResultWriter. Without a Resource the results are
// formatted into the state output instead of written to S3.
type WriterSpec struct {
	Resource       string
	Arguments      Object
	Transformation string
	OutputType     string
}

// DefaultBatchBytes is the largest batch input AWS allows.
const DefaultBatchBytes = 262144

func isDistributed(state Object) bool {
	processor, _ := Processor(state)
	config, _ := processor["ProcessorConfig"].(Object)
	return config["Mode"] == "DISTRIBUTED"
}

// mapItems resolves the items of a Map state that reads its own data.
func (r *Run) mapItems(state Object) ([]any, error) {
	items, exists := state["Items"]
	switch {
	case r.language(state) == JSONata:
		// Without Items, a JSONata Map iterates over its input.
		items = r.input
		if exists {
			var err error
			if items, err = r.query(r.input).Template(state["Items"]); err != nil {
				return nil, err
			}
		}
	case exists:
		if expression, ok := items.(string); ok {
			var err error
			if items, err = r.env(r.effective).Eval(expression); err != nil {
				return nil, err
			}
		}
	default:
		var err error
		items, err = r.env(r.effective).Filter(Object{"ItemsPath": valueOr(state, "ItemsPath", "$")}, "ItemsPath")
		if err != nil {
			return nil, err
		}
	}
	list, ok := items.([]any)
	if !ok {
		return nil, fmt.Errorf("Map items must be an array")
	}
	return list, nil
}

func (r *Run) evaluateDistributed(state Object, now time.Time) (Result, bool, error) {
	if r.task == nil {
		if r.hooks.StartMapRun == nil {
			return Result{}, true, errors.New("distributed Map states are not available here")
		}
		spec, err := r.mapRunSpec(state)
		if err != nil {
			return Result{}, true, err
		}
		r.event("MapStateStarted", Object{})
		r.task = r.hooks.StartMapRun(*spec, now, r.event)
	}
	result, ready := r.task.Poll(now)
	if ready {
		if result.Failure != nil {
			r.event("MapStateFailed", Object{})
		} else {
			r.event("MapStateSucceeded", Object{})
		}
	}
	return result, ready, nil
}

func (r *Run) mapRunSpec(state Object) (*MapRunSpec, error) {
	jsonata := r.language(state) == JSONata
	processor, _ := Processor(state)
	config, _ := processor["ProcessorConfig"].(Object)
	child := maps.Clone(processor)
	delete(child, "ProcessorConfig")
	if _, ok := child["QueryLanguage"]; !ok {
		child["QueryLanguage"] = r.definition.Language
		if r.definition.Language == "" {
			child["QueryLanguage"] = JSONPath
		}
	}
	spec := &MapRunSpec{State: r.current, Label: String(state, "Label"), ExecutionType: String(config, "ExecutionType"), Processor: child}

	// payload evaluates a template with the state's query language.
	payload := func(template any, context Object) (any, error) {
		if jsonata {
			q := r.query(r.input)
			if context != nil {
				q.Context = context
			}
			return q.Template(template)
		}
		env := r.env(r.effective)
		if context != nil {
			env.Context = context
		}
		return env.Template(template)
	}
	// number reads an optional numeric option: a literal, an expression or,
	// in a JSONPath state, a reference path.
	number := func(options Object, field string) (float64, bool, error) {
		value, ok := options[field]
		if path, hasPath := options[field+"Path"].(string); hasPath {
			var found bool
			if value, found = r.env(r.effective).Lookup(path); !found {
				return 0, false, fmt.Errorf("%s %q could not be found", field+"Path", path)
			}
			ok = true
		}
		if !ok {
			return 0, false, nil
		}
		if jsonata {
			resolved, err := r.query(r.input).Number(value)
			return resolved, true, err
		}
		resolved, isNumber := value.(float64)
		if !isNumber {
			return 0, true, fmt.Errorf("%s must be a number", field)
		}
		return resolved, true, nil
	}
	integer := func(options Object, field string, minimum, maximum float64) (int, bool, error) {
		value, ok, err := number(options, field)
		if err == nil && ok && (value != math.Trunc(value) || value < minimum || value > maximum) {
			err = fmt.Errorf("%s must be an integer from %v to %v", field, minimum, maximum)
		}
		return int(value), ok, err
	}

	var err error
	if spec.MaxConcurrency, _, err = integer(state, "MaxConcurrency", 0, 10000); err != nil {
		return nil, err
	}
	var hasCount, hasPercent bool
	var count int
	if count, hasCount, err = integer(state, "ToleratedFailureCount", 0, math.MaxInt32); err != nil {
		return nil, err
	}
	spec.ToleratedCount = float64(count)
	if !hasCount {
		spec.ToleratedCount = math.MaxInt32
	}
	spec.ToleratedPercent = 100
	if value, ok, err := number(state, "ToleratedFailurePercentage"); err != nil || ok && (value < 0 || value > 100) {
		return nil, fmt.Errorf("ToleratedFailurePercentage must be a number from 0 to 100")
	} else if ok {
		hasPercent = true
		spec.ToleratedPercent = value
	}
	spec.HasTolerance = hasCount || hasPercent

	arguments := "Parameters"
	if jsonata {
		arguments = "Arguments"
	}
	if reader, ok := state["ItemReader"].(Object); ok {
		options, _ := reader["ReaderConfig"].(Object)
		if jsonata {
			resolved, err := r.query(r.input).Template(options)
			if err != nil {
				return nil, err
			}
			options, _ = resolved.(Object)
		}
		resolved, err := payload(reader[arguments], nil)
		if err != nil {
			return nil, err
		}
		args, _ := resolved.(Object)
		spec.Reader = &ReaderSpec{
			Resource: String(reader, "Resource"), Arguments: args, InputType: String(options, "InputType"), ManifestType: String(options, "ManifestType"),
			Transformation: String(options, "Transformation"), HeaderLocation: String(options, "CSVHeaderLocation"),
			Delimiter: String(options, "CSVDelimiter"), ItemsPointer: String(options, "ItemsPointer"),
		}
		for _, header := range Strings(options["CSVHeaders"]) {
			spec.Reader.Headers = append(spec.Reader.Headers, header)
		}
		if spec.Reader.MaxItems, _, err = integer(options, "MaxItems", 0, 100000000); err != nil {
			return nil, err
		}
	} else if spec.Items, err = r.mapItems(state); err != nil {
		return nil, err
	}

	if batcher, ok := state["ItemBatcher"].(Object); ok {
		spec.Batcher = &BatcherSpec{MaxBytes: DefaultBatchBytes}
		if spec.Batcher.MaxItems, _, err = integer(batcher, "MaxItemsPerBatch", 1, math.MaxInt32); err != nil {
			return nil, err
		}
		if value, set, err := integer(batcher, "MaxInputBytesPerBatch", 1, DefaultBatchBytes); err != nil {
			return nil, err
		} else if set {
			spec.Batcher.MaxBytes = value
		}
		if input, ok := batcher["BatchInput"]; ok {
			if spec.Batcher.BatchInput, err = payload(input, nil); err != nil {
				return nil, err
			}
		}
	}

	if writer, ok := state["ResultWriter"].(Object); ok {
		options, _ := writer["WriterConfig"].(Object)
		spec.Writer = &WriterSpec{Resource: String(writer, "Resource"), Transformation: String(options, "Transformation"), OutputType: String(options, "OutputType")}
		if spec.Writer.Resource != "" {
			resolved, err := payload(writer[arguments], nil)
			if err != nil {
				return nil, err
			}
			spec.Writer.Arguments, _ = resolved.(Object)
		}
		if spec.Writer.OutputType == "" {
			spec.Writer.OutputType = "JSON"
		}
		if spec.Writer.Transformation == "" {
			spec.Writer.Transformation = "COMPACT"
			if spec.Writer.Resource != "" {
				spec.Writer.Transformation = "NONE"
			}
		}
	}

	selector, hasSelector := state["ItemSelector"]
	if !hasSelector && !jsonata {
		selector, hasSelector = state["Parameters"]
	}
	spec.Select = func(index int, item any, source string) (any, error) {
		if !hasSelector {
			return item, nil
		}
		context := maps.Clone(r.context)
		context["Map"] = Object{"Item": Object{"Index": float64(index), "Value": item, "Source": source}}
		return payload(selector, context)
	}
	return spec, nil
}

// Strings reads a JSON array of strings.
func Strings(value any) []string {
	values, _ := value.([]any)
	out := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			out = append(out, text)
		}
	}
	return out
}
