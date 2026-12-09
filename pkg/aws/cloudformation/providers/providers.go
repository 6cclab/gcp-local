// Package providers adapts CloudFormation resources to in-process AWS operations.
package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type Object = template.Object

type State struct {
	template.Value
	Name  string
	Extra Object
}

type Client map[string]*protocol.Table

type authorizerKey struct{}

// WithAuthorizer selects the request authorizer for each downstream service.
func WithAuthorizer(ctx context.Context, authorize func(string) protocol.Authorizer) context.Context {
	return context.WithValue(ctx, authorizerKey{}, authorize)
}

func (c Client) Call(ctx context.Context, service, operation string, in Object) (Object, error) {
	t := c[service]
	if t == nil {
		return nil, fmt.Errorf("service %s is unavailable", service)
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	if authorize, ok := ctx.Value(authorizerKey{}).(func(string) protocol.Authorizer); ok {
		ctx = protocol.WithAuthorizer(ctx, authorize(service))
	} else {
		ctx = protocol.WithAuthorizer(ctx, nil)
	}
	data, err := t.CallJSON(ctx, operation, body)
	if err != nil {
		return nil, err
	}
	var out Object
	err = json.Unmarshal(data, &out)
	return out, err
}

type Provider struct {
	NameProperty string
	ReplaceOn    []string
	Create       func(context.Context, Client, string, Object) (State, error)
	Read         func(context.Context, Client, State, Object) (Object, error)
	Update       func(context.Context, Client, State, Object, Object) (State, error)
	Delete       func(context.Context, Client, State, Object) error
}

func (p Provider) Replacement(old, next Object) bool {
	if p.Update == nil {
		return !equal(old, next)
	}
	for _, key := range p.ReplaceOn {
		if !equal(old[key], next[key]) {
			return true
		}
	}
	return false
}

func (p Provider) Name(props Object, generated string) string {
	if name := template.String(props[p.NameProperty]); name != "" {
		return name
	}
	return generated
}

var registry = map[string]Provider{}

func Lookup(kind string) (Provider, bool) {
	p, ok := registry[kind]
	return p, ok
}

func state(name, ref string, attrs Object) State {
	return State{Name: name, Value: template.Value{Ref: ref, Attributes: attrs}}
}

func pick(props Object, names string) Object {
	out := Object{}
	for _, name := range strings.Fields(names) {
		if v, ok := props[name]; ok {
			out[name] = v
		}
	}
	return out
}

func nested(out Object, path string) any {
	var value any = out
	for _, key := range strings.Split(path, ".") {
		switch v := value.(type) {
		case Object:
			value = v[key]
		case []any:
			if key != "0" || len(v) == 0 {
				return nil
			}
			value = v[0]
		default:
			return nil
		}
	}
	return value
}

func str(out Object, path string) string { return template.String(nested(out, path)) }

func jsonText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func attributes(props Object, names string) map[string]string {
	out := map[string]string{}
	for key, value := range pick(props, names) {
		out[key] = jsonText(value)
	}
	return out
}

func tags(v any) Object {
	if m, ok := v.(Object); ok {
		return m
	}
	out := Object{}
	if list, ok := v.([]any); ok {
		for _, item := range list {
			if tag, ok := item.(Object); ok {
				out[str(tag, "Key")] = tag["Value"]
			}
		}
	}
	return out
}

func tagChanges(old, next Object) (Object, []string) {
	before, after := tags(old["Tags"]), tags(next["Tags"])
	var removed []string
	for _, key := range template.Keys(before) {
		if _, ok := after[key]; !ok {
			removed = append(removed, key)
		}
	}
	added := Object{}
	for key, value := range after {
		if !equal(before[key], value) {
			added[key] = value
		}
	}
	return added, removed
}

func syncTags(ctx context.Context, c Client, service, addOp, removeOp string, in Object, old, next Object, asList bool) error {
	added, removed := tagChanges(old, next)
	if len(removed) > 0 {
		remove := maps.Clone(in)
		remove["TagKeys"] = removed
		if _, err := c.Call(ctx, service, removeOp, remove); err != nil {
			return err
		}
	}
	if len(added) > 0 {
		add := maps.Clone(in)
		add["Tags"] = added
		if asList {
			add["Tags"] = tagList(added)
		}
		_, err := c.Call(ctx, service, addOp, add)
		return err
	}
	return nil
}

func arn(ctx context.Context, service, resource string) string {
	c := protocol.CallerFrom(ctx)
	if service == "iam" || service == "s3" {
		c.Region = ""
	}
	if service == "s3" {
		c.Account = ""
	}
	return "arn:aws:" + service + ":" + c.Region + ":" + c.Account + ":" + resource
}

type operation struct {
	service, create, read, update, remove string
	name, key, fields                     string
	build                                 func(context.Context, string, Object) Object
	target                                func(State, Object) Object
	result                                func(context.Context, string, Object, Object) State
	readResult                            func(Object, Object) Object
}

func (o operation) provider() Provider {
	target := o.target
	if target == nil {
		key := o.key
		if key == "" {
			key = o.name
		}
		target = func(s State, _ Object) Object { return Object{key: s.Name} }
	}
	build := o.build
	if build == nil {
		build = func(_ context.Context, name string, props Object) Object {
			in := pick(props, o.fields)
			if o.name != "" {
				in[o.name] = name
			}
			return in
		}
	}
	result := o.result
	if result == nil {
		result = func(_ context.Context, name string, _, _ Object) State { return state(name, name, nil) }
	}
	p := Provider{NameProperty: o.name}
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		out, err := c.Call(ctx, o.service, o.create, build(ctx, name, props))
		if err != nil {
			return State{}, err
		}
		return result(ctx, name, props, out), nil
	}
	if o.read != "" {
		p.Read = func(ctx context.Context, c Client, s State, props Object) (Object, error) {
			out, err := c.Call(ctx, o.service, o.read, target(s, props))
			if err != nil {
				return nil, err
			}
			if o.readResult != nil {
				return o.readResult(out, props), nil
			}
			return out, nil
		}
	}
	if o.update != "" {
		p.ReplaceOn = strings.Fields(o.name)
		p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
			in := build(ctx, s.Name, props)
			maps.Copy(in, target(s, props))
			_, err := c.Call(ctx, o.service, o.update, in)
			return s, err
		}
	}
	p.Delete = func(ctx context.Context, c Client, s State, props Object) error {
		_, err := c.Call(ctx, o.service, o.remove, target(s, props))
		return err
	}
	return p
}

// equal compares property values across template evaluation and persisted JSON.
func equal(a, b any) bool {
	left, err := json.Marshal(a)
	right, otherErr := json.Marshal(b)
	return err == nil && otherErr == nil && bytes.Equal(left, right)
}
