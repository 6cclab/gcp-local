// Package bqauth carries the IAM caller from the guard into BigQuery.
package bqauth

import (
	"context"
	"slices"
	"strings"
)

type Caller struct {
	Member  string
	Matches func(string) bool
	Check   func(permission, resource string) error
}

type callerKey struct{}

func WithCaller(ctx context.Context, caller Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

func From(ctx context.Context) Caller {
	caller, _ := ctx.Value(callerKey{}).(Caller)
	return caller
}

func Authorize(ctx context.Context, permission, resource string) error {
	if caller := From(ctx); caller.Check != nil {
		return caller.Check(permission, resource)
	}
	return nil
}

// MatchesGrantee uses the caller's full IAM identity, including group
// membership. For local calls without an IAM identity it uses the owner.
func MatchesGrantee(ctx context.Context, member string) bool {
	caller := From(ctx)
	if caller.Matches != nil {
		return caller.Matches(member)
	}
	principal := caller.Member
	if principal == "" {
		principal = "user:gcp-local@localhost"
	}
	if slices.Contains([]string{"allUsers", "allAuthenticatedUsers"}, member) {
		return true
	}
	if domain, ok := strings.CutPrefix(member, "domain:"); ok {
		return strings.HasSuffix(strings.ToLower(principal), "@"+strings.ToLower(domain))
	}
	return strings.EqualFold(member, principal)
}
