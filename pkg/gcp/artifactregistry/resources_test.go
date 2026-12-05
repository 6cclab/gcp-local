package artifactregistry

import (
	"testing"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func TestRules(t *testing.T) {
	e := newEnv(t)
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM})
	parent := repoPath("npm")
	rule, err := e.client.CreateRule(e.ctx, &artifactregistrypb.CreateRuleRequest{Parent: parent, RuleId: "no-old",
		Rule: &artifactregistrypb.Rule{Action: artifactregistrypb.Rule_DENY, PackageId: "legacy"}})
	if err != nil {
		t.Fatal(err)
	}
	if rule.Name != parent+"/rules/no-old" || rule.Operation != artifactregistrypb.Rule_DOWNLOAD || rule.PackageId != "legacy" {
		t.Fatalf("rule: %v", rule)
	}
	if _, err := e.client.CreateRule(e.ctx, &artifactregistrypb.CreateRuleRequest{Parent: parent, RuleId: "no-old", Rule: &artifactregistrypb.Rule{Action: artifactregistrypb.Rule_ALLOW}}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := e.client.CreateRule(e.ctx, &artifactregistrypb.CreateRuleRequest{Parent: parent, RuleId: "bad", Rule: &artifactregistrypb.Rule{}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no action: %v", err)
	}
	upd, err := e.client.UpdateRule(e.ctx, &artifactregistrypb.UpdateRuleRequest{
		Rule: &artifactregistrypb.Rule{Name: rule.Name, Action: artifactregistrypb.Rule_ALLOW}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"action"}}})
	if err != nil || upd.Action != artifactregistrypb.Rule_ALLOW || upd.PackageId != "legacy" {
		t.Fatalf("update: %v %v", upd, err)
	}
	got, err := e.client.GetRule(e.ctx, &artifactregistrypb.GetRuleRequest{Name: rule.Name})
	if err != nil || got.Action != artifactregistrypb.Rule_ALLOW {
		t.Fatalf("get: %v %v", got, err)
	}
	it := e.client.ListRules(e.ctx, &artifactregistrypb.ListRulesRequest{Parent: parent})
	if r, err := it.Next(); err != nil || r.Name != rule.Name {
		t.Fatalf("list: %v %v", r, err)
	}
	if _, err := it.Next(); err != iterator.Done {
		t.Fatalf("list has more: %v", err)
	}
	if err := e.client.DeleteRule(e.ctx, &artifactregistrypb.DeleteRuleRequest{Name: rule.Name}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetRule(e.ctx, &artifactregistrypb.GetRuleRequest{Name: rule.Name}); status.Code(err) != codes.NotFound {
		t.Fatalf("get after delete: %v", err)
	}
}

func TestAttachments(t *testing.T) {
	e := newEnv(t)
	e.repo("docker", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER})
	parent := repoPath("docker")
	target := parent + "/packages/app/versions/sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"
	op, err := e.client.CreateAttachment(e.ctx, &artifactregistrypb.CreateAttachmentRequest{Parent: parent, AttachmentId: "sbom",
		Attachment: &artifactregistrypb.Attachment{Target: target, Type: "application/vnd.spdx+json", Files: []string{parent + "/files/sbom"}}})
	if err != nil {
		t.Fatal(err)
	}
	att, err := op.Wait(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if att.Name != parent+"/attachments/sbom" || att.CreateTime == nil || att.Target != target {
		t.Fatalf("attachment: %v", att)
	}
	if _, err := e.client.CreateAttachment(e.ctx, &artifactregistrypb.CreateAttachmentRequest{Parent: parent, AttachmentId: "empty",
		Attachment: &artifactregistrypb.Attachment{Target: target}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no files: %v", err)
	}
	if _, err := e.client.CreateAttachment(e.ctx, &artifactregistrypb.CreateAttachmentRequest{Parent: parent, AttachmentId: "elsewhere",
		Attachment: &artifactregistrypb.Attachment{Target: loc + "/repositories/other/packages/x", Files: []string{"f"}}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("target in another repository: %v", err)
	}
	list := func(filter string) int {
		n := 0
		it := e.client.ListAttachments(e.ctx, &artifactregistrypb.ListAttachmentsRequest{Parent: parent, Filter: filter})
		for {
			if _, err := it.Next(); err != nil {
				return n
			}
			n++
		}
	}
	if list("") != 1 || list(`type="application/vnd.spdx+json"`) != 1 || list(`type="other"`) != 0 || list(`target="`+target+`"`) != 1 {
		t.Fatal("attachment filters")
	}
	dop, err := e.client.DeleteAttachment(e.ctx, &artifactregistrypb.DeleteAttachmentRequest{Name: att.Name})
	if err != nil {
		t.Fatal(err)
	}
	if err := dop.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.GetAttachment(e.ctx, &artifactregistrypb.GetAttachmentRequest{Name: att.Name}); status.Code(err) != codes.NotFound {
		t.Fatalf("get after delete: %v", err)
	}
}

// Deleting a repository removes what the native formats stored in it.
func TestDeleteRepositoryClearsFormats(t *testing.T) {
	e := newEnv(t)
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM})
	e.want("PUT", "/npm/my-project/npm/app", npmPublishBody("app", "1.0.0", "latest", []byte("x")), 200)
	op, err := e.client.DeleteRepository(e.ctx, &artifactregistrypb.DeleteRepositoryRequest{Name: repoPath("npm")})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM})
	e.want("GET", "/npm/my-project/npm/app", nil, 404)
	if len(e.files("npm")) != 0 {
		t.Fatal("files survived the repository")
	}
}
