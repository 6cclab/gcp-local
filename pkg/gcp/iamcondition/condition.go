// Package iamcondition compiles and evaluates the CEL attributes used by IAM.
package iamcondition

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"github.com/google/cel-go/interpreter/functions"
)

type Attributes struct {
	Time                 time.Time
	Name, Type, Service  string
	ModifiedGrantsByRole []string
}

const modifiedGrants = "iam.googleapis.com/modifiedGrantsByRole"

func env(deny bool) *cel.Env {
	resource := cel.OpaqueType("iam.Resource")
	opts := []cel.EnvOption{cel.Variable("resource", resource)}
	for _, name := range []string{"matchTag", "matchTagId"} {
		opts = append(opts, cel.Function(name, cel.MemberOverload(name+"_resource_strings",
			[]*cel.Type{resource, cel.StringType, cel.StringType}, cel.BoolType)))
	}
	if !deny {
		list := cel.ListType(cel.StringType)
		api := cel.OpaqueType("iam.API")
		opts = append(opts,
			cel.Variable("request.time", cel.TimestampType),
			cel.Variable("resource.name", cel.StringType),
			cel.Variable("resource.type", cel.StringType),
			cel.Variable("resource.service", cel.StringType),
			cel.Variable("api", api),
			cel.Function("extract", cel.MemberOverload("extract_string_string", []*cel.Type{cel.StringType, cel.StringType}, cel.StringType,
				cel.BinaryBinding(func(value, template ref.Val) ref.Val {
					return types.String(extract(string(value.(types.String)), string(template.(types.String))))
				}))),
			cel.Function("hasOnly", cel.MemberOverload("has_only", []*cel.Type{list, list}, cel.BoolType,
				cel.BinaryBinding(func(value, allowed ref.Val) ref.Val {
					items := value.(traits.Lister).Iterator()
					for items.HasNext() == types.True {
						if found := allowed.(traits.Lister).Contains(items.Next()); found != types.True {
							return found
						}
					}
					return types.True
				}))),
			cel.Function("getAttribute", cel.MemberOverload("get_attribute", []*cel.Type{api, cel.StringType, list}, list)))
	}
	e, err := cel.NewEnv(opts...)
	if err != nil {
		panic(err)
	}
	return e
}

var allowEnv, denyEnv = env(false), env(true)

func compile(expression string, deny bool) (*cel.Env, *cel.Ast, error) {
	e := allowEnv
	if deny {
		e = denyEnv
	}
	ast, err := CompileBoolean(e, expression)
	return e, ast, err
}

// CompileBoolean validates a CEL predicate against a service-specific environment.
func CompileBoolean(e *cel.Env, expression string) (*cel.Ast, error) {
	ast, issues := e.Compile(expression)
	if err := issues.Err(); err != nil {
		return nil, err
	}
	if !ast.OutputType().IsExactType(cel.BoolType) {
		return nil, fmt.Errorf("condition must return a boolean")
	}
	return ast, nil
}

func Validate(expression string, deny bool) error {
	_, _, err := compile(expression, deny)
	return err
}

// Match evaluates the expression. An evaluation error applies a deny rule
// and skips an allow binding.
func Match(expression string, a Attributes, deny bool) bool {
	e, ast, err := compile(expression, deny)
	if err != nil {
		return deny
	}
	program, err := e.Program(ast, cel.CostLimit(10000),
		cel.Functions(
			&functions.Overload{Operator: "matchTag_resource_strings", Function: noTags},
			&functions.Overload{Operator: "matchTagId_resource_strings", Function: noTags},
			&functions.Overload{Operator: "get_attribute", Function: func(args ...ref.Val) ref.Val {
				if args[1] == types.String(modifiedGrants) && a.ModifiedGrantsByRole != nil {
					return types.NewStringList(types.DefaultTypeAdapter, a.ModifiedGrantsByRole)
				}
				return args[2]
			}}))
	if err != nil {
		return deny
	}
	result, _, err := program.Eval(map[string]any{
		"request.time": a.Time, "resource.name": a.Name, "resource.type": a.Type,
		"resource.service": a.Service, "resource": types.NullValue, "api": types.NullValue,
	})
	if err != nil {
		return deny
	}
	return result == types.True
}

func noTags(...ref.Val) ref.Val { return types.False }

func extract(value, template string) string {
	prefix, field, ok := strings.Cut(template, "{")
	if !ok {
		return ""
	}
	field, suffix, ok := strings.Cut(field, "}")
	if !ok || field == "" || strings.ContainsAny(field+suffix+prefix, "{}") {
		return ""
	}
	_, value, ok = strings.Cut(value, prefix)
	if !ok {
		return ""
	}
	if suffix == "" {
		return value
	}
	before, _, ok := strings.Cut(value, suffix)
	if !ok {
		return ""
	}
	return before
}
