package asl

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Fields that exist only in the JSONPath query language, and the ones that
// exist only in JSONata.
var (
	jsonPathFields = []string{"InputPath", "OutputPath", "ResultPath", "ResultSelector", "Parameters", "ItemsPath", "SecondsPath", "TimestampPath",
		"TimeoutSecondsPath", "HeartbeatSecondsPath", "MaxConcurrencyPath", "ToleratedFailureCountPath", "ToleratedFailurePercentagePath", "Result", "ErrorPath", "CausePath"}
	jsonataFields = []string{"Arguments", "Output"}
)

func isExpressionValue(value any) bool {
	text, ok := value.(string)
	return ok && IsExpression(text)
}

// validCondition accepts the Choice rule form of a JSONata state.
func validCondition(rule Object) bool {
	for _, field := range []string{"Variable", "And", "Or", "Not"} {
		if _, exists := rule[field]; exists {
			return false
		}
	}
	switch condition := rule["Condition"].(type) {
	case bool:
		return true
	case string:
		return IsExpression(condition)
	}
	return false
}

// validateQuery checks a state against its query language: which fields it
// may use, and that each {% %} string is a JSONata expression that compiles
// and reads only the $states fields the field can see.
func validateQuery(state Object, kind, path, language string, add reportDiagnostic) {
	invalid := func(location, message string) { add("SCHEMA_VALIDATION_FAILED", path+location, message) }
	if language != JSONata {
		for _, field := range jsonataFields {
			if _, exists := state[field]; exists {
				invalid("/"+field, field+" is only supported when QueryLanguage is JSONata.")
			}
		}
		for i, rule := range Objects(state["Choices"]) {
			if _, exists := rule["Condition"]; exists {
				invalid(fmt.Sprintf("/Choices/%d/Condition", i), "Condition is only supported when QueryLanguage is JSONata.")
			}
		}
		for i, rule := range Objects(state["Catch"]) {
			if _, exists := rule["Output"]; exists {
				invalid(fmt.Sprintf("/Catch/%d/Output", i), "Output is only supported when QueryLanguage is JSONata.")
			}
		}
		return
	}
	for _, field := range jsonPathFields {
		if _, exists := state[field]; exists {
			invalid("/"+field, field+" is not supported when QueryLanguage is JSONata.")
		}
	}
	for i, rule := range Objects(state["Catch"]) {
		if _, exists := rule["ResultPath"]; exists {
			invalid(fmt.Sprintf("/Catch/%d/ResultPath", i), "ResultPath is not supported when QueryLanguage is JSONata.")
		}
	}
	for i, rule := range Objects(state["Choices"]) {
		for _, field := range []string{"Variable", "And", "Or", "Not"} {
			if _, exists := rule[field]; exists {
				invalid(fmt.Sprintf("/Choices/%d/%s", i, field), field+" is not supported when QueryLanguage is JSONata. Use Condition.")
			}
		}
	}
	scan := func(location string, value any, result, errorOutput bool) {
		var walk func(value any)
		walk = func(value any) {
			switch v := value.(type) {
			case string:
				if !strings.HasPrefix(v, "{%") && !strings.HasSuffix(v, "%}") {
					return
				}
				if err := ValidateExpression(v); err != nil {
					invalid(location, fmt.Sprintf("Invalid JSONata expression %q: %v", v, err))
					return
				}
				if !result && strings.Contains(v, "$states.result") {
					invalid(location, "$states.result is only available in Output and Assign of a Task, Parallel or Map state.")
				}
				if !errorOutput && strings.Contains(v, "$states.errorOutput") {
					invalid(location, "$states.errorOutput is only available in the Output and Assign of a Catch rule.")
				}
			case Object:
				for _, key := range slices.Sorted(maps.Keys(v)) {
					walk(v[key])
				}
			case []any:
				for _, child := range v {
					walk(child)
				}
			}
		}
		walk(value)
	}
	hasResult := kind == "Task" || kind == "Parallel" || kind == "Map"
	for _, field := range slices.Sorted(maps.Keys(state)) {
		switch field {
		case "Branches", "ItemProcessor", "Iterator", "Retry":
		case "Catch":
			for i, rule := range Objects(state["Catch"]) {
				for _, name := range []string{"Output", "Assign"} {
					scan(fmt.Sprintf("/Catch/%d/%s", i, name), rule[name], false, true)
				}
			}
		case "Choices":
			for i, rule := range Objects(state["Choices"]) {
				for _, name := range []string{"Condition", "Output", "Assign"} {
					scan(fmt.Sprintf("/Choices/%d/%s", i, name), rule[name], false, false)
				}
			}
		case "Output", "Assign":
			scan("/"+field, state[field], hasResult, false)
		default:
			scan("/"+field, state[field], false, false)
		}
	}
}

var (
	readerResources = []string{"arn:aws:states:::s3:getObject", "arn:aws:states:::s3:listObjectsV2"}
	inputTypes      = []string{"CSV", "JSON", "JSONL", "PARQUET", "MANIFEST"}
	manifestTypes   = []string{"ATHENA_DATA", "S3_INVENTORY"}
	delimiters      = []string{"COMMA", "PIPE", "SEMICOLON", "SPACE", "TAB"}
)

// validateMap checks the Map-specific fields, which differ between the inline
// and the distributed mode.
func validateMap(state, processor Object, path, language string, add reportDiagnostic) {
	invalid := func(location, message string) { add("SCHEMA_VALIDATION_FAILED", path+location, message) }
	config, _ := processor["ProcessorConfig"].(Object)
	mode := String(config, "Mode")
	if _, exists := config["Mode"]; exists && mode != "INLINE" && mode != "DISTRIBUTED" {
		invalid("/ItemProcessor/ProcessorConfig/Mode", "Mode must be INLINE or DISTRIBUTED.")
	}
	if mode != "DISTRIBUTED" {
		for _, field := range []string{"ItemReader", "ItemBatcher", "ResultWriter", "Label"} {
			if _, exists := state[field]; exists {
				invalid("/"+field, field+" is only supported when ProcessorConfig.Mode is DISTRIBUTED.")
			}
		}
		return
	}
	switch String(config, "ExecutionType") {
	case "STANDARD", "EXPRESS":
	default:
		invalid("/ItemProcessor/ProcessorConfig/ExecutionType", "ExecutionType must be STANDARD or EXPRESS when Mode is DISTRIBUTED.")
	}
	if label, exists := state["Label"]; exists {
		text, _ := label.(string)
		if text == "" || len([]rune(text)) > 40 || strings.ContainsFunc(text, func(r rune) bool {
			return r <= 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || strings.ContainsRune("?*<>{}[]:;,\\|^~$#%&`\"", r)
		}) {
			invalid("/Label", "Label must have 1 to 40 characters and no whitespace, wildcard, bracket or special characters.")
		}
	}
	arguments, other := "Parameters", "Arguments"
	if language == JSONata {
		arguments, other = other, arguments
	}
	if raw, exists := state["ItemReader"]; exists {
		reader, _ := raw.(Object)
		options, _ := reader["ReaderConfig"].(Object)
		resource := String(reader, "Resource")
		inputType := String(options, "InputType")
		switch {
		case !slices.Contains(readerResources, resource):
			invalid("/ItemReader/Resource", "Resource must be arn:aws:states:::s3:getObject or arn:aws:states:::s3:listObjectsV2.")
		case inputType != "" && !slices.Contains(inputTypes, inputType):
			invalid("/ItemReader/ReaderConfig/InputType", fmt.Sprintf("InputType %q is not supported. Use CSV, JSON, JSONL, PARQUET or MANIFEST.", inputType))
		case options["ManifestType"] != nil && !slices.Contains(manifestTypes, String(options, "ManifestType")):
			invalid("/ItemReader/ReaderConfig/ManifestType", "ManifestType must be ATHENA_DATA or S3_INVENTORY.")
		case options["ManifestType"] != nil && resource != "arn:aws:states:::s3:getObject":
			invalid("/ItemReader/ReaderConfig/ManifestType", "ManifestType needs s3:getObject, because it names the manifest object.")
		case resource == "arn:aws:states:::s3:getObject" && inputType == "":
			invalid("/ItemReader/ReaderConfig/InputType", "InputType is required for s3:getObject.")
		case options["Transformation"] == "LOAD_AND_FLATTEN" && (resource != "arn:aws:states:::s3:listObjectsV2" || inputType == "MANIFEST" || inputType == ""):
			invalid("/ItemReader/ReaderConfig/Transformation", "LOAD_AND_FLATTEN needs s3:listObjectsV2 and an InputType of CSV, JSON, JSONL or PARQUET.")
		}
		if _, ok := reader[arguments].(Object); !ok {
			invalid("/ItemReader/"+arguments, arguments+" must be an object with the S3 bucket and key or prefix.")
		}
		if _, exists := reader[other]; exists {
			invalid("/ItemReader/"+other, other+" is not supported with this QueryLanguage. Use "+arguments+".")
		}
		if inputType == "CSV" {
			location := String(options, "CSVHeaderLocation")
			if location != "FIRST_ROW" && location != "GIVEN" {
				invalid("/ItemReader/ReaderConfig/CSVHeaderLocation", "CSVHeaderLocation must be FIRST_ROW or GIVEN for CSV.")
			}
			if location == "GIVEN" {
				if headers, ok := options["CSVHeaders"].([]any); !ok || len(headers) == 0 {
					invalid("/ItemReader/ReaderConfig/CSVHeaders", "CSVHeaders must list the column names when CSVHeaderLocation is GIVEN.")
				}
			}
		}
		if delimiter, exists := options["CSVDelimiter"]; exists && !slices.Contains(delimiters, fmt.Sprint(delimiter)) {
			invalid("/ItemReader/ReaderConfig/CSVDelimiter", "CSVDelimiter must be COMMA, PIPE, SEMICOLON, SPACE or TAB.")
		}
		_, hasMax := options["MaxItems"]
		_, hasMaxPath := options["MaxItemsPath"]
		if hasMax && hasMaxPath {
			invalid("/ItemReader/ReaderConfig", "Specify either MaxItems or MaxItemsPath.")
		}
		if hasMaxPath && language == JSONata {
			invalid("/ItemReader/ReaderConfig/MaxItemsPath", "MaxItemsPath is not supported when QueryLanguage is JSONata.")
		}
	}
	if raw, exists := state["ItemBatcher"]; exists {
		batcher, ok := raw.(Object)
		_, items := batcher["MaxItemsPerBatch"]
		_, itemsPath := batcher["MaxItemsPerBatchPath"]
		_, bytes := batcher["MaxInputBytesPerBatch"]
		_, bytesPath := batcher["MaxInputBytesPerBatchPath"]
		if !ok || !(items || itemsPath || bytes || bytesPath) {
			invalid("/ItemBatcher", "ItemBatcher needs MaxItemsPerBatch, MaxInputBytesPerBatch or one of their Path forms.")
		}
		if items && itemsPath || bytes && bytesPath {
			invalid("/ItemBatcher", "Specify either a limit or its Path form, not both.")
		}
		if language == JSONata && (itemsPath || bytesPath) {
			invalid("/ItemBatcher", "The Path forms of the limits are not supported when QueryLanguage is JSONata.")
		}
		for _, field := range []string{"MaxItemsPerBatch", "MaxInputBytesPerBatch"} {
			if value, exists := batcher[field]; exists && !(language == JSONata && isExpressionValue(value)) && !integerField(value, 1, 262144) {
				invalid("/ItemBatcher/"+field, "Invalid value for "+field+".")
			}
		}
	}
	if raw, exists := state["ResultWriter"]; exists {
		writer, _ := raw.(Object)
		options, _ := writer["WriterConfig"].(Object)
		if len(writer) == 0 {
			invalid("/ResultWriter", "ResultWriter cannot be empty.")
		}
		if resource, exists := writer["Resource"]; exists && resource != "arn:aws:states:::s3:putObject" {
			invalid("/ResultWriter/Resource", "Resource must be arn:aws:states:::s3:putObject.")
		}
		_, hasResource := writer["Resource"]
		_, hasArguments := writer[arguments]
		if hasResource != hasArguments {
			invalid("/ResultWriter", "Resource and "+arguments+" go together.")
		}
		if _, exists := writer[other]; exists {
			invalid("/ResultWriter/"+other, other+" is not supported with this QueryLanguage. Use "+arguments+".")
		}
		if value, exists := options["Transformation"]; exists && !slices.Contains([]any{"NONE", "COMPACT", "FLATTEN"}, value) {
			invalid("/ResultWriter/WriterConfig/Transformation", "Transformation must be NONE, COMPACT or FLATTEN.")
		}
		if value, exists := options["OutputType"]; exists && !slices.Contains([]any{"JSON", "JSONL"}, value) {
			invalid("/ResultWriter/WriterConfig/OutputType", "OutputType must be JSON or JSONL.")
		}
	}
}
