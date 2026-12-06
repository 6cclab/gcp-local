package policy

import "testing"

func TestOrganizationControls(t *testing.T) {
	parse := func(raw string) Document {
		doc, err := Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	allow := parse(`{"Statement":{"Effect":"Allow","Action":"*","Resource":"*"}}`)
	deny := parse(`{"Statement":{"Effect":"Deny","Action":"s3:DeleteBucket","Resource":"*"}}`)
	rcpAllow := parse(`{"Statement":{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}}`)
	rcpDeny := parse(`{"Statement":{"Effect":"Deny","Principal":"*","Action":"s3:DeleteBucket","Resource":"*","Condition":{"StringNotEquals":{"aws:PrincipalOrgID":"o-local"}}}}`)
	base := Request{Account: "111111111111", PrincipalType: "User", ResourceAccount: "111111111111",
		PrincipalARN: "arn:aws:iam::111111111111:user/alice", Action: "s3:DeleteBucket", Resource: "arn:aws:s3:::bucket"}
	for _, tc := range []struct {
		name   string
		change func(*Request, *Policies)
		want   Result
	}{
		{"nil controls", func(_ *Request, _ *Policies) {}, Result{Allowed: true}},
		{"allow at every level", func(_ *Request, p *Policies) { p.SCP = [][]Document{{allow}, {allow}, {allow}} }, Result{Allowed: true}},
		{"explicit deny wins over missing allow and resource grant", func(_ *Request, p *Policies) {
			p.Resource = []Document{rcpAllow}
			p.SCP = [][]Document{{allow}, {}, {allow, deny}}
		}, Result{Explicit: true, Policy: SCP}},
		{"missing OU allow", func(_ *Request, p *Policies) { p.SCP = [][]Document{{allow}, {}, {allow}} }, Result{Policy: SCP}},
		{"empty SCP slice", func(_ *Request, p *Policies) { p.SCP = [][]Document{} }, Result{Policy: SCP}},
		{"member root restricted", func(r *Request, p *Policies) { r.Root = true; p.SCP = [][]Document{{allow, deny}} }, Result{Explicit: true, Policy: SCP}},
		{"management exempt", func(r *Request, p *Policies) {
			p.ManagementAccount = r.Account
			p.SCP = [][]Document{{deny}}
			p.RCP = [][]Document{{rcpDeny}}
		}, Result{Allowed: true}},
		{"service-linked roles exempt", func(r *Request, p *Policies) {
			r.PrincipalType = "AssumedRole"
			r.PrincipalARN = "arn:aws:iam::111111111111:role/aws-service-role/s3.amazonaws.com/AWSServiceRoleForS3"
			p.SCP = [][]Document{{deny}}
			p.RCP = [][]Document{{rcpDeny}}
		}, Result{Allowed: true}},
		{"RCP denies an external account", func(r *Request, p *Policies) {
			r.Account = "222222222222"
			p.ManagementAccount = r.Account
			p.Resource = []Document{rcpAllow}
			p.RCP = [][]Document{{rcpAllow}, {rcpAllow, rcpDeny}}
		}, Result{Explicit: true, Policy: RCP}},
		{"RCP condition allows an org member with a resource grant", func(r *Request, p *Policies) {
			r.Account = "222222222222"
			r.Context = map[string][]string{"aws:PrincipalOrgID": {"o-local"}}
			p.Resource = []Document{rcpAllow}
			p.RCP = [][]Document{{rcpAllow}, {rcpAllow, rcpDeny}}
		}, Result{Allowed: true}},
		{"RCP missing allow", func(_ *Request, p *Policies) { p.RCP = [][]Document{{rcpAllow}, {}} }, Result{Policy: RCP}},
		{"RCP skips unsupported service", func(r *Request, p *Policies) { r.Action = "ec2:DescribeInstances"; p.RCP = [][]Document{} }, Result{Allowed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, p := base, Policies{Identity: []Document{allow}}
			tc.change(&req, &p)
			if actual := Evaluate(req, p); actual != tc.want {
				t.Fatalf("Evaluate returned %+v, want %+v", actual, tc.want)
			}
		})
	}
}
