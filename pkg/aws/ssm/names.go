package ssm

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var namePattern = regexp.MustCompile(`^[a-zA-Z0-9_.\-/]+$`)

// maxDepth is how many levels a parameter hierarchy can have.
const maxDepth = 15

// segments splits a name into its path levels, ignoring a leading slash.
func segments(name string) []string { return strings.Split(strings.TrimPrefix(name, "/"), "/") }

// checkName applies Parameter Store's naming rules: letters, digits and
// . - _ / only, no empty level, at most 15 levels, and no "aws" or "ssm"
// prefix, which AWS keeps for its own parameters.
func checkName(name string) error {
	switch {
	case name == "":
		return invalid("1 validation error detected: Value '' at 'name' failed to satisfy constraint: Member must have length greater than or equal to 1")
	case len(name) > 1011:
		return invalid("Parameter name: the name is %d characters, and can be at most 1011.", len(name))
	case !namePattern.MatchString(name):
		return invalid("Parameter name: can't contain characters other than letters, numbers, and the symbols . - _ /: %q", name)
	}
	segs := segments(name)
	if slices.Contains(segs, "") {
		return invalid("Parameter name: can't have an empty level or end with a slash: %q", name)
	}
	if len(segs) > maxDepth {
		return ssmerr("HierarchyLevelLimitExceededException", "A hierarchy can have a maximum of %d levels, and %q has %d.", maxDepth, name, len(segs))
	}
	if first := strings.ToLower(segs[0]); strings.HasPrefix(first, "aws") || strings.HasPrefix(first, "ssm") {
		return invalid("Parameter name: can't be prefixed with %q (case-insensitive). If formed as a path, it can consist of sub-paths divided by slash symbol; more than one slash cannot be used in the beginning of the parameter name.", first[:3])
	}
	return nil
}

// parameterARN is a parameter's ARN: "parameter" plus the name, with a slash
// between them only when the name has none, so there's never a double slash.
func parameterARN(region, account, name string) string {
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	return "arn:aws:ssm:" + region + ":" + account + ":parameter" + name
}

// splitSelector separates "name:selector" (a version or a label) from the
// name. An ARN's own colons are skipped.
func splitSelector(ref string) (name, selector string) {
	from := 0
	if strings.HasPrefix(ref, "arn:") {
		i := strings.Index(ref, ":parameter")
		if i < 0 {
			return ref, ""
		}
		from = i + len(":parameter")
	}
	if i := strings.Index(ref[from:], ":"); i >= 0 {
		return ref[:from+i], ref[from+i+1:]
	}
	return ref, ""
}

// nameCandidates are the stored names a reference can mean: an ARN names
// "/a/b" or "a/b" the same way, so both are tried.
func nameCandidates(name string) []string {
	if !strings.HasPrefix(name, "arn:") {
		return []string{name}
	}
	_, rest, ok := strings.Cut(name, ":parameter")
	if !ok {
		return []string{name}
	}
	return []string{rest, strings.TrimPrefix(rest, "/")}
}

var labelPattern = regexp.MustCompile(`^[a-zA-Z0-9_.\-]{1,100}$`)

// validLabel applies the label rules: 1 to 100 of letters, digits and . - _,
// not starting with a digit, "aws" or "ssm".
func validLabel(l string) bool {
	if !labelPattern.MatchString(l) || (l[0] >= '0' && l[0] <= '9') {
		return false
	}
	low := strings.ToLower(l)
	return !strings.HasPrefix(low, "aws") && !strings.HasPrefix(low, "ssm")
}

// parseVersion reads a selector that is a version number.
func parseVersion(sel string) (int64, bool) {
	n, err := strconv.ParseInt(sel, 10, 64)
	return n, err == nil && n > 0
}

// ParameterFilter is a DescribeParameters / GetParametersByPath filter.
type ParameterFilter struct {
	Key    string   `json:"Key"`
	Option string   `json:"Option,omitempty"`
	Values []string `json:"Values,omitempty"`
}

// paramView is what filters look at: a parameter's latest version.
type paramView struct {
	Name, Type, KeyID, Tier, DataType string
	Labels                            []string
	Tags                              []Tag
}

// matchFilter reports whether a parameter passes one filter. Values are
// alternatives. Path is not handled here: it needs the recursion option.
func matchFilter(p paramView, f ParameterFilter) bool {
	opt := f.Option
	if opt == "" {
		opt = "Equals"
	}
	test := func(have string) bool {
		return slices.ContainsFunc(f.Values, func(v string) bool {
			switch opt {
			case "BeginsWith":
				return strings.HasPrefix(have, v)
			case "Contains":
				return strings.Contains(have, v)
			}
			return have == v
		})
	}
	switch {
	case f.Key == "Name":
		return test(p.Name) || test(strings.TrimPrefix(p.Name, "/")) || test("/"+p.Name)
	case f.Key == "Type":
		return test(p.Type)
	case f.Key == "KeyId":
		return test(p.KeyID)
	case f.Key == "Tier":
		return test(p.Tier)
	case f.Key == "DataType":
		return test(p.DataType)
	case f.Key == "Label":
		return slices.ContainsFunc(p.Labels, test)
	case f.Key == "Path":
		for _, v := range f.Values {
			if inPath(p.Name, v, opt == "Recursive") {
				return true
			}
		}
		return false
	case strings.HasPrefix(f.Key, "tag:"):
		key := strings.TrimPrefix(f.Key, "tag:")
		return slices.ContainsFunc(p.Tags, func(t Tag) bool { return t.Key == key && test(t.Value) })
	}
	return false
}

// inPath reports whether name is under path: directly, or at any depth when
// recursive. "/a" holds "/a/x" but not "/ab".
func inPath(name, path string, recursive bool) bool {
	path = strings.TrimSuffix(path, "/")
	rest, ok := strings.CutPrefix(name, path+"/")
	if !ok || rest == "" {
		return false
	}
	return recursive || !strings.Contains(rest, "/")
}
