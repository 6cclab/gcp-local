package main

import "fmt"

func init() {
	examples = append(examples, example{
		dir: "hierarchy", files: []string{"main.tf"}, resources: 7,
		// The organization comes from the config; Terraform finds it by domain.
		config: map[string]any{"organization": map[string]string{"id": "123456789012", "display_name": "example.com"}},
		imports: []importCheck{
			{"google_folder.engineering", "output.engineering_id", []string{`"Engineering"`, "organizations/123456789012"}},
			// Folder numbers come from a counter other examples share.
			{"google_project.shop", "shop-prod-1", []string{`"Shop"`, "folder_id", "output.production_id"}},
			{"google_cloud_identity_group.engineers", "output.group_id", []string{`"Engineers"`, "engineers@example.com"}},
			{"google_cloud_identity_group_membership.ana", "output.membership_id", []string{"ana@example.com", "MEMBER"}},
			{"google_folder_iam_member.viewers", "output.folder_member_id", []string{"roles/viewer", "group:engineers@example.com"}},
		},
		// Importing a project leaves deletion_policy at its default, PREVENT.
		applyAfterImport: true,
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/resource_manager/v3/folders?parent=organizations/123456789012", base+portIndex("gateway"))
		},
		listKey: "folders",
	})
}
