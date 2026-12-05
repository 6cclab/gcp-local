package awslocal

import "context"

// ResourcePolicy is the policy and attributes of a resource at its owner.
type ResourcePolicy struct {
	Account, Document string
	Tags              map[string]string
	Context           map[string][]string
}

// ResourcePolicies looks up a resource by its canonical ARN.
type ResourcePolicies interface {
	ResourcePolicy(context.Context, string) (ResourcePolicy, error)
}
