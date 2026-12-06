package main

import (
	"slices"
	"testing"
)

func TestParse(t *testing.T) {
	page := `<h4 class="role-title add-link" id="pubsub.subscriber">Pub/Sub Subscriber</h4>
<td class="role-permissions"><p><code translate="no" dir="ltr">pubsub.<wbr>snapshots.<wbr>seek</code></p>
<p><code>pubsub.subscriptions.consume</code></p><p><code>pubsub.subscriptions.consume</code></p></td>
<h4 class="role-title" id="pubsub.viewer">Viewer</h4><td class="role-permissions"><p><code>pubsub.topics.get</code></p></td>
<p>(<code>roles/pubsub.viewer</code>) outside a permissions cell</p>`
	got := Parse(page)
	if !slices.Equal(got["roles/pubsub.subscriber"], []string{"pubsub.snapshots.seek", "pubsub.subscriptions.consume"}) {
		t.Errorf("subscriber: %v", got["roles/pubsub.subscriber"])
	}
	if !slices.Equal(got["roles/pubsub.viewer"], []string{"pubsub.topics.get"}) || len(got) != 2 {
		t.Errorf("roles: %v", got)
	}
}

func TestKeep(t *testing.T) {
	got := Keep([]string{"storage.objects.get", "cloudbuild.builds.create", "cloudsql.instances.delete", "iam.serviceAccounts.actAs", "iam.roles.get", "resourcemanager.projects.get", "resourcemanager.folders.get", "resourcemanager.tagBindings.create"})
	if !slices.Equal(got, []string{"iam.roles.get", "iam.serviceAccounts.actAs", "resourcemanager.folders.get", "resourcemanager.projects.get", "storage.objects.get"}) {
		t.Errorf("kept %v", got)
	}
}
