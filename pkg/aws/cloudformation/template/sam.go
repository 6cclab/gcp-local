package template

import (
	"bytes"
	"crypto/sha1"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The SAM transform: AWS::Serverless-2016-10-31 resources become the
// CloudFormation resources AWS's translator produces, with the same logical
// IDs, so a SAM stack looks the same here as in AWS.

type sam struct {
	t          *transformer
	in, out    Object
	globals    map[string]Object
	rest, http map[string]*apiModel
	renames    map[string]string
	connectors []string
}

var samGlobalSections = []string{"Function", "Api", "HttpApi", "SimpleTable", "StateMachine"}

func (t *transformer) sam() error {
	s := &sam{t: t, out: Object{}, rest: map[string]*apiModel{}, http: map[string]*apiModel{}, renames: map[string]string{}}
	s.in, _ = t.doc["Resources"].(map[string]any)
	if err := s.readGlobals(t.doc["Globals"]); err != nil {
		return err
	}
	delete(t.doc, "Globals")
	ids := Keys(s.in)
	for _, id := range ids {
		r := obj(s.in[id])
		switch String(r["Type"]) {
		case "AWS::Serverless::Api":
			s.registerAPI(id, r, false)
		case "AWS::Serverless::HttpApi":
			s.registerAPI(id, r, true)
		case "AWS::Serverless::Function", "AWS::Serverless::SimpleTable", "AWS::Serverless::LayerVersion", "AWS::Serverless::StateMachine":
		case "AWS::Serverless::Application":
		case "AWS::Serverless::Connector":
			s.connectors = append(s.connectors, id)
		default:
			if kind := String(r["Type"]); strings.HasPrefix(kind, "AWS::Serverless::") {
				return samError(id, "aws-local doesn't support the %s resource type.", kind)
			}
			s.out[id] = r
		}
	}
	for _, id := range ids {
		r := obj(s.in[id])
		var err error
		switch String(r["Type"]) {
		case "AWS::Serverless::Function":
			err = s.function(id, r)
		case "AWS::Serverless::SimpleTable":
			err = s.simpleTable(id, r)
		case "AWS::Serverless::LayerVersion":
			err = s.layerVersion(id, r)
		case "AWS::Serverless::StateMachine":
			err = s.stateMachine(id, r)
		case "AWS::Serverless::Application":
			err = s.application(id, r)
		}
		if err != nil {
			return err
		}
	}
	for _, id := range s.connectors {
		if err := s.connector(id, obj(s.in[id])); err != nil {
			return err
		}
	}
	for _, id := range Keys(s.rest) {
		if err := s.emitREST(s.rest[id]); err != nil {
			return err
		}
	}
	for _, id := range Keys(s.http) {
		if err := s.emitHTTP(s.http[id]); err != nil {
			return err
		}
	}
	t.doc["Resources"] = s.out
	if len(s.renames) > 0 {
		for _, section := range []string{"Resources", "Outputs", "Conditions"} {
			if value, ok := t.doc[section]; ok {
				t.doc[section] = renameReferences(value, s.renames, section == "Resources")
			}
		}
	}
	return nil
}

func samError(id, format string, args ...any) error {
	return fmt.Errorf("Invalid Serverless Application Specification document. Number of errors found: 1. Resource with id [%s] is invalid. %s", id, fmt.Sprintf(format, args...))
}

func eventError(id, event, format string, args ...any) error {
	return samError(id, "Event with id [%s] is invalid. %s", event, fmt.Sprintf(format, args...))
}

// add records a generated resource. It refuses to replace one the template
// or an earlier expansion defined.
func (s *sam) add(id, kind string, props Object, attrs ...Object) error {
	if _, exists := s.out[id]; exists {
		return samError(id, "A resource with this logical ID already exists in the template; rename one of them.")
	}
	r := Object{"Type": kind}
	if len(props) > 0 {
		r["Properties"] = props
	}
	for _, a := range attrs {
		for k, v := range a {
			r[k] = v
		}
	}
	s.out[id] = r
	return nil
}

func obj(v any) Object {
	o, _ := v.(map[string]any)
	return o
}

func list(v any) []any {
	switch v := v.(type) {
	case nil:
		return nil
	case []any:
		return v
	}
	return []any{v}
}

func ref(id string) Object { return Object{"Ref": id} }

func attr(id, attribute string) Object {
	return Object{"Fn::GetAtt": []any{id, attribute}}
}

func subWith(pattern string, vars Object) Object {
	return Object{"Fn::Sub": []any{pattern, vars}}
}

func isIntrinsic(v any) bool {
	o, ok := v.(map[string]any)
	if !ok || len(o) != 1 {
		return false
	}
	for k := range o {
		return k == "Ref" || k == "Condition" || strings.HasPrefix(k, "Fn::")
	}
	return false
}

// digest is SAM's logical ID hash: the SHA-1 of the data, as a string is, or
// anything else as Python's json.dumps writes it with sorted keys and compact
// separators.
func digest(v any) string {
	text, ok := v.(string)
	if !ok {
		text = pyJSON(v)
	}
	sum := sha1.Sum([]byte(text))
	return hex.EncodeToString(sum[:])
}

func digest10(v any) string { return digest(v)[:10] }

// pyJSON writes v as Python's json.dumps(v, separators=(",", ":"), sort_keys=True)
// does: no HTML escaping, and every non-ASCII character as a \u escape.
func pyJSON(v any) string {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(v)
	var out strings.Builder
	for _, r := range strings.TrimSuffix(buf.String(), "\n") {
		switch {
		case r < 0x80:
			out.WriteRune(r)
		case r >= 0x10000:
			r -= 0x10000
			fmt.Fprintf(&out, "\\u%04x\\u%04x", 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(&out, "\\u%04x", r)
		}
	}
	return out.String()
}

var alphanumeric = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// attributes are the resource attributes SAM passes to what it generates.
func attributes(r Object, names ...string) Object {
	out := Object{}
	for _, name := range names {
		if v, ok := r[name]; ok {
			out[name] = v
		}
	}
	return out
}

var (
	mainAttributes = []string{"Condition", "DependsOn", "DeletionPolicy", "UpdateReplacePolicy", "Metadata"}
	passAttributes = []string{"Condition", "DeletionPolicy", "UpdateReplacePolicy"}
)

func (s *sam) readGlobals(v any) error {
	s.globals = map[string]Object{}
	if v == nil {
		return nil
	}
	sections, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("Invalid Serverless Application Specification document. Number of errors found: 1. 'Globals' section is invalid. It must be an object.")
	}
	for name, section := range sections {
		if !slices.Contains(samGlobalSections, name) {
			return fmt.Errorf("Invalid Serverless Application Specification document. Number of errors found: 1. 'Globals' section is invalid. '%s' is not supported. Must be one of the following values - %v", name, samGlobalSections)
		}
		s.globals[name] = obj(section)
	}
	return nil
}

// withGlobals merges the Globals section into the resource's properties:
// objects merge, lists concatenate (globals first), anything else is
// replaced by the resource's value.
func (s *sam) withGlobals(section string, props Object) Object {
	global := s.globals[section]
	if global == nil {
		return props
	}
	return mergeGlobals(global, props).(Object)
}

func mergeGlobals(global, local any) any {
	switch g := global.(type) {
	case map[string]any:
		l, ok := local.(map[string]any)
		if !ok || isIntrinsic(g) || isIntrinsic(l) {
			return local
		}
		out := make(Object, len(g)+len(l))
		for k, v := range g {
			out[k] = v
		}
		for k, v := range l {
			if existing, ok := out[k]; ok {
				out[k] = mergeGlobals(existing, v)
			} else {
				out[k] = v
			}
		}
		return out
	case []any:
		if l, ok := local.([]any); ok {
			return append(slices.Clone(g), l...)
		}
	}
	return local
}

func checkProperties(id, kind string, props Object, known ...string) error {
	for _, name := range Keys(props) {
		if !slices.Contains(known, name) {
			return samError(id, "Property '%s' isn't supported by aws-local for %s.", name, kind)
		}
	}
	return nil
}

// s3Location turns an s3://bucket/key?versionId=v string, or an object with
// Bucket and Key, into the keys the CloudFormation resource wants.
func s3Location(id, property string, v any, bucket, key, version string) (Object, error) {
	invalid := func() (Object, error) {
		return nil, samError(id, "'%s' is not a valid S3 Uri of the form \"s3://bucket/key\" with optional versionId query parameter. aws-local doesn't read local paths. Package the template first (aws cloudformation package or sam package) so the code is in S3.", property)
	}
	switch v := v.(type) {
	case string:
		rest, ok := strings.CutPrefix(v, "s3://")
		if !ok {
			return invalid()
		}
		name, path, found := strings.Cut(rest, "/")
		if !found || name == "" || path == "" {
			return invalid()
		}
		out := Object{bucket: name}
		if object, query, hasQuery := strings.Cut(path, "?versionId="); hasQuery {
			path = object
			out[version] = query
		}
		out[key] = path
		return out, nil
	case map[string]any:
		if v["Bucket"] == nil || v["Key"] == nil {
			return invalid()
		}
		out := Object{bucket: v["Bucket"], key: v["Key"]}
		if v["Version"] != nil {
			out[version] = v["Version"]
		}
		return out, nil
	}
	return invalid()
}

func tagList(tags any, extra ...Object) []any {
	var out []any
	if m, ok := tags.(map[string]any); ok {
		for _, k := range Keys(m) {
			out = append(out, Object{"Key": k, "Value": m[k]})
		}
	}
	for _, e := range extra {
		out = append(out, e)
	}
	return out
}

// renameReferences points Ref, GetAtt, Sub and DependsOn at resources whose
// logical ID the translation changed (a layer version gets a hash suffix).
func renameReferences(v any, renames map[string]string, resources bool) any {
	rename := func(id string) string {
		if to, ok := renames[id]; ok {
			return to
		}
		return id
	}
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = renameReferences(item, renames, false)
		}
		return out
	case map[string]any:
		out := make(Object, len(v))
		for key, item := range v {
			switch {
			case key == "Ref" && len(v) == 1:
				if name, ok := item.(string); ok {
					out[key] = rename(name)
					continue
				}
			case key == "Fn::GetAtt" && len(v) == 1:
				switch arg := item.(type) {
				case []any:
					if len(arg) == 2 {
						out[key] = []any{rename(String(arg[0])), arg[1]}
						continue
					}
				case string:
					id, attribute, _ := strings.Cut(arg, ".")
					out[key] = rename(id) + "." + attribute
					continue
				}
			case key == "Fn::Sub" && len(v) == 1:
				out[key] = renameSub(item, rename)
				continue
			case key == "DependsOn":
				switch arg := item.(type) {
				case string:
					out[key] = rename(arg)
					continue
				case []any:
					names := make([]any, len(arg))
					for i, n := range arg {
						names[i] = rename(String(n))
					}
					out[key] = names
					continue
				}
			}
			out[key] = renameReferences(item, renames, false)
		}
		if resources {
			for id, to := range renames {
				if _, ok := out[id]; ok {
					out[to] = out[id]
					delete(out, id)
				}
			}
		}
		return out
	}
	return v
}

var substitution = regexp.MustCompile(`\$\{([^}!]+)\}`)

func renameSub(arg any, rename func(string) string) any {
	replace := func(text string, local Object) string {
		return substitution.ReplaceAllStringFunc(text, func(match string) string {
			name := match[2 : len(match)-1]
			id, attribute, hasAttribute := strings.Cut(name, ".")
			if _, isLocal := local[name]; isLocal {
				return match
			}
			if hasAttribute {
				return "${" + rename(id) + "." + attribute + "}"
			}
			return "${" + rename(name) + "}"
		})
	}
	switch arg := arg.(type) {
	case string:
		return replace(arg, nil)
	case []any:
		if len(arg) == 2 {
			vars, _ := arg[1].(map[string]any)
			text, _ := arg[0].(string)
			return []any{replace(text, vars), arg[1]}
		}
	}
	return arg
}
