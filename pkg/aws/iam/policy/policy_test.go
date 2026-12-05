package policy

import "testing"

func TestConditions(t *testing.T) {
	tests := []struct{ op, actual, target string }{
		{"StringEquals", "value", "value"}, {"StringNotEquals", "value", "other"},
		{"StringEqualsIgnoreCase", "VaLuE", "value"}, {"StringNotEqualsIgnoreCase", "VALUE", "other"},
		{"StringLike", "folder/name", "folder/n?m*"}, {"StringNotLike", "folder/name", "other/*"},
		{"NumericEquals", "10.0", "10"}, {"NumericNotEquals", "10", "1"}, {"NumericLessThan", "1", "2"},
		{"NumericLessThanEquals", "2", "2"}, {"NumericGreaterThan", "2", "1"}, {"NumericGreaterThanEquals", "2", "2"},
		{"DateEquals", "2026-01-01T00:00:00Z", "1767225600"}, {"DateNotEquals", "2026-01-01T00:00:00Z", "2025-01-01T00:00:00Z"},
		{"DateLessThan", "1", "2"}, {"DateLessThanEquals", "2", "2"}, {"DateGreaterThan", "2", "1"}, {"DateGreaterThanEquals", "2", "2"},
		{"Bool", "true", "true"}, {"BinaryEquals", "YWJj", "YWJj"}, {"IpAddress", "192.0.2.7", "192.0.2.0/24"},
		{"NotIpAddress", "2001:db8::7", "192.0.2.0/24"}, {"ArnEquals", "arn:aws:s3:::reports/file", "arn:aws:s3:::reports/*"},
		{"ArnLike", "arn:aws:s3:::reports/file", "arn:aws:s3:::reports/f?le"},
		{"ArnNotEquals", "arn:aws:s3:::reports/file", "arn:aws:s3:::private/*"},
		{"ArnNotLike", "arn:aws:s3:::reports/file", "arn:aws:s3:::private/*"},
		{"Null", "", "true"}, {"StringEqualsIfExists", "", "value"},
		{"StringEquals", "alice", "${aws:username}"}, {"StringEquals", "TeamA", "${aws:PrincipalTag/project}"},
	}
	for _, tt := range tests {
		t.Run(tt.op+"/"+tt.actual, func(t *testing.T) {
			var values []string
			if tt.actual != "" {
				values = []string{tt.actual}
			}
			if !condition(tt.op, values, []string{tt.target}, map[string][]string{"aws:username": {"alice"}, "aws:principaltag/project": {"TeamA"}}) {
				t.Errorf("%s(%q, %q) = false", tt.op, tt.actual, tt.target)
			}
		})
	}
	quantifiers := []struct {
		op     string
		values []string
		want   bool
	}{
		{"ForAllValues:StringEquals", []string{"a", "b"}, false},
		{"ForAllValues:StringEquals", []string{"a", "a"}, true},
		{"ForAllValues:StringEquals", nil, true},
		{"ForAllValues:StringNotEquals", []string{"a", "b"}, false},
		{"ForAnyValue:StringEquals", []string{"a", "b"}, true},
		{"ForAnyValue:StringEquals", nil, false},
		{"ForAnyValue:StringNotEquals", []string{"a", "b"}, true},
		{"ForAnyValue:StringNotEquals", nil, false},
		{"StringNotEquals", nil, true},
		{"StringEquals", nil, false},
		{"StringEqualsIfExists", []string{"b"}, false},
		{"Null", []string{"a"}, false},
	}
	for _, tt := range quantifiers {
		if got := condition(tt.op, tt.values, []string{"a"}, nil); got != tt.want {
			t.Errorf("%s %v = %t, want %t", tt.op, tt.values, got, tt.want)
		}
	}
}

func TestEvaluationOrder(t *testing.T) {
	parse := func(text string) []Document {
		t.Helper()
		doc, err := Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		return []Document{doc}
	}
	allow := parse(`{"Statement":{"Effect":"Allow","Action":"S3:Get*","Resource":"arn:aws:s3:::reports/${aws:username}/*"}}`)
	resource := parse(`{"Statement":{"Effect":"Allow","Action":"s3:GetObject","Resource":"*","Principal":{"AWS":["123456789012"]}}}`)
	deny := parse(`{"Statement":{"Effect":"Deny","NotAction":"s3:PutObject","NotResource":"arn:aws:s3:::other/*","NotPrincipal":{"Service":"sns.amazonaws.com"}}}`)
	restrict := parse(`{"Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"*"}]}`)
	tests := []struct {
		name        string
		policy      Policies
		cross, root bool
		want        Result
	}{
		{name: "implicit", want: Result{Policy: Identity}},
		{name: "identity", policy: Policies{Identity: allow}, want: Result{Allowed: true}},
		{name: "same account allow", policy: Policies{Resource: resource, Boundary: restrict}, want: Result{Allowed: true, Policy: Resource}},
		{name: "explicit deny wins", policy: Policies{Identity: allow, Resource: append(append([]Document{}, resource...), deny...)}, want: Result{Explicit: true, Policy: Resource}},
		{name: "boundary", policy: Policies{Identity: allow, Boundary: restrict}, want: Result{Policy: Boundary}},
		{name: "session", policy: Policies{Identity: allow, Boundary: allow, Session: restrict}, want: Result{Policy: Session}},
		{name: "session explicit deny wins", policy: Policies{Identity: allow, Resource: resource, Session: deny}, want: Result{Explicit: true, Policy: Session}},
		{name: "cross identity only", policy: Policies{Identity: allow}, cross: true, want: Result{Policy: Resource}},
		{name: "cross resource only", policy: Policies{Resource: resource}, cross: true, want: Result{Policy: Identity}},
		{name: "cross both", policy: Policies{Identity: allow, Resource: resource}, cross: true, want: Result{Allowed: true}},
		{name: "root bypass", root: true, want: Result{Allowed: true}},
		{name: "root resource deny", root: true, policy: Policies{Resource: deny}, want: Result{Explicit: true, Policy: Resource}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := Request{Action: "s3:GetObject", Resource: "arn:aws:s3:::reports/alice/one", Principal: "arn:aws:iam::123456789012:user/alice", Account: "123456789012", ResourceAccount: "123456789012", Root: tt.root, Context: map[string][]string{"aws:username": {"alice"}}}
			if tt.cross {
				req.ResourceAccount = "000000000000"
			}
			if got := Evaluate(req, tt.policy); got != tt.want {
				t.Errorf("result = %+v, want %+v", got, tt.want)
			}
		})
	}
}
