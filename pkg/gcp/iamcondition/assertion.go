package iamcondition

import (
	"fmt"
	"reflect"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/ext"
)

// Workload identity federation evaluates two kinds of CEL expression against
// the claims of an external token: attribute mappings (assertion.sub,
// assertion.arn.extract('assumed-role/{role}/')) and attribute conditions
// (assertion.repository == 'octo/app'). They see three variables:
//
//	assertion  the external token's claims, or for AWS its GetCallerIdentity result
//	google     the attributes mapped to google.* so far (subject, groups)
//	attribute  the attributes mapped to attribute.* so far
//
// extract works as in IAM conditions.

var assertionEnv = func() *cel.Env {
	e, err := cel.NewEnv(
		ext.Strings(), // split, lowerAscii, upperAscii, replace, ...
		cel.Variable("assertion", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("google", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("attribute", cel.MapType(cel.StringType, cel.DynType)),
		cel.Function("extract", cel.MemberOverload("assertion_extract_string_string", []*cel.Type{cel.StringType, cel.StringType}, cel.StringType,
			cel.BinaryBinding(func(value, template ref.Val) ref.Val {
				return types.String(extract(string(value.(types.String)), string(template.(types.String))))
			}))),
	)
	if err != nil {
		panic(err)
	}
	return e
}()

// ValidateAssertion checks that an expression compiles in the federation
// environment.
func ValidateAssertion(expression string) error {
	_, err := compileAssertion(expression)
	return err
}

func compileAssertion(expression string) (*cel.Ast, error) {
	ast, issues := assertionEnv.Compile(expression)
	if err := issues.Err(); err != nil {
		return nil, err
	}
	return ast, nil
}

// EvalAssertion evaluates an expression. The result is a Go string, bool,
// number or []string, whatever the expression returns.
func EvalAssertion(expression string, assertion, google map[string]any, attribute map[string]string) (any, error) {
	ast, err := compileAssertion(expression)
	if err != nil {
		return nil, err
	}
	program, err := assertionEnv.Program(ast, cel.CostLimit(10000))
	if err != nil {
		return nil, err
	}
	attrs := make(map[string]any, len(attribute))
	for k, v := range attribute {
		attrs[k] = v
	}
	out, _, err := program.Eval(map[string]any{"assertion": nilToEmpty(assertion), "google": nilToEmpty(google), "attribute": attrs})
	if err != nil {
		return nil, err
	}
	if out.Type() == types.ListType {
		strs, err := out.ConvertToNative(reflect.TypeOf([]string(nil)))
		if err != nil {
			return nil, fmt.Errorf("the list holds something that isn't a string: %v", err)
		}
		return strs, nil
	}
	return out.Value(), nil
}

func nilToEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
