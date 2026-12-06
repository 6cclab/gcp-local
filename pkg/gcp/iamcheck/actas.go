package iamcheck

import (
	"context"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// ActAsPermission is what a caller needs on a service account to make a
// resource run as it.
const ActAsPermission = "iam.serviceAccounts.actAs"

// actAsFields lists, for the methods that create or update a resource that
// runs as a service account, where the account is in the request: a path of
// field names, with [] after a repeated message. A method that sets one of
// them needs iam.serviceAccounts.actAs on that account for the caller, as
// in Google Cloud. The test checks every path against the request's proto.
var actAsFields = map[string][]string{
	"google.cloud.functions.v1.CloudFunctionsService.CreateFunction":                 {"function.service_account_email", "function.build_service_account"},
	"google.cloud.functions.v1.CloudFunctionsService.UpdateFunction":                 {"function.service_account_email", "function.build_service_account"},
	"google.cloud.bigquery.datatransfer.v1.DataTransferService.CreateTransferConfig": {"service_account_name"},
	"google.cloud.bigquery.datatransfer.v1.DataTransferService.UpdateTransferConfig": {"service_account_name"},
	"google.cloud.run.v2.Services.CreateService":                                     {"service.template.service_account"},
	"google.cloud.run.v2.Services.UpdateService":                                     {"service.template.service_account"},
	"google.cloud.run.v2.Jobs.CreateJob":                                             {"job.template.template.service_account"},
	"google.cloud.run.v2.Jobs.UpdateJob":                                             {"job.template.template.service_account"},
	"google.cloud.run.v2.WorkerPools.CreateWorkerPool":                               {"worker_pool.template.service_account"},
	"google.cloud.run.v2.WorkerPools.UpdateWorkerPool":                               {"worker_pool.template.service_account"},
	"google.cloud.functions.v2.FunctionService.CreateFunction":                       {"function.service_config.service_account_email"},
	"google.cloud.functions.v2.FunctionService.UpdateFunction":                       {"function.service_config.service_account_email"},

	"google.cloud.compute.v1.Instances.Insert":               {"instance_resource.service_accounts[].email"},
	"google.cloud.compute.v1.Instances.SetServiceAccount":    {"instances_set_service_account_request_resource.email"},
	"google.cloud.compute.v1.InstanceTemplates.Insert":       {"instance_template_resource.properties.service_accounts[].email"},
	"google.cloud.compute.v1.RegionInstanceTemplates.Insert": {"instance_template_resource.properties.service_accounts[].email"},

	"google.cloud.tasks.v2.CloudTasks.CreateTask":      taskAccounts,
	"google.cloud.tasks.v2beta3.CloudTasks.CreateTask": taskAccounts,

	"google.cloud.scheduler.v1.CloudScheduler.CreateJob": schedulerAccounts,
	"google.cloud.scheduler.v1.CloudScheduler.UpdateJob": schedulerAccounts,

	"google.cloud.workflows.v1.Workflows.CreateWorkflow": {"workflow.service_account"},
	"google.cloud.workflows.v1.Workflows.UpdateWorkflow": {"workflow.service_account"},

	"google.pubsub.v1.Subscriber.CreateSubscription": pushAccounts(""),
	"google.pubsub.v1.Subscriber.UpdateSubscription": pushAccounts("subscription."),
	"google.pubsub.v1.Subscriber.ModifyPushConfig":   {"push_config.oidc_token.service_account_email"},

	"google.cloud.dataproc.v1.ClusterController.CreateCluster": {"cluster.config.gce_cluster_config.service_account"},

	"google.container.v1.ClusterManager.CreateCluster":  {"cluster.node_config.service_account", "cluster.node_pools[].config.service_account"},
	"google.container.v1.ClusterManager.CreateNodePool": {"node_pool.config.service_account"},

	"google.cloud.eventarc.v1.Eventarc.CreateTrigger": {"trigger.service_account"},
	"google.cloud.eventarc.v1.Eventarc.UpdateTrigger": {"trigger.service_account"},
}

var taskAccounts = []string{"task.http_request.oidc_token.service_account_email", "task.http_request.oauth_token.service_account_email"}

var schedulerAccounts = []string{"job.http_target.oidc_token.service_account_email", "job.http_target.oauth_token.service_account_email"}

func pushAccounts(prefix string) []string {
	return []string{prefix + "push_config.oidc_token.service_account_email", prefix + "bigquery_config.service_account_email",
		prefix + "cloud_storage_config.service_account_email"}
}

// collectAccounts returns the values at path in msg (nothing where a message
// on the way isn't set).
func collectAccounts(msg protoreflect.Message, path string) []string {
	name, rest, more := strings.Cut(path, ".")
	repeated := strings.HasSuffix(name, "[]")
	fd := msg.Descriptor().Fields().ByName(protoreflect.Name(strings.TrimSuffix(name, "[]")))
	if fd == nil {
		return nil
	}
	if !more {
		if fd.Kind() == protoreflect.StringKind && !fd.IsList() {
			if v := msg.Get(fd).String(); v != "" {
				return []string{v}
			}
		}
		return nil
	}
	if fd.Kind() != protoreflect.MessageKind {
		return nil
	}
	if repeated {
		var out []string
		if fd.IsList() {
			list := msg.Get(fd).List()
			for i := 0; i < list.Len(); i++ {
				out = append(out, collectAccounts(list.Get(i).Message(), rest)...)
			}
		}
		return out
	}
	if fd.IsList() || !msg.Has(fd) {
		return nil
	}
	return collectAccounts(msg.Get(fd).Message(), rest)
}

// ActAsPaths returns where each checked method carries its service accounts
// (see actAsFields), for tests that check the paths against the protos.
func ActAsPaths() map[string][]string { return actAsFields }

// accountsIn lists the service accounts a request attaches, as the emails or
// names the request has.
func accountsIn(fullMethod string, in proto.Message) []string {
	var out []string
	for _, path := range actAsFields[fullMethod] {
		out = append(out, collectAccounts(in.ProtoReflect(), path)...)
	}
	return out
}

// checkActAs checks that the caller may act as every service account the
// request attaches to a resource.
func (g *Guard) checkActAs(_ context.Context, p Principal, fullMethod string, in proto.Message) *Error {
	for _, account := range accountsIn(fullMethod, in) {
		if e := g.ActAs(p, account); e != nil {
			return e
		}
	}
	return nil
}

// ActAs checks that the caller may make a resource run as a service account
// (an email, or projects/P/serviceAccounts/EMAIL), which takes
// iam.serviceAccounts.actAs on the account, or on its project or above.
func (g *Guard) ActAs(p Principal, account string) *Error {
	if p.Admin {
		return nil
	}
	return g.check(p, ActAsPermission, g.accountResource(account), saCollections, nil)
}

// accountResource names a service account's policy: projects/P/serviceAccounts/EMAIL.
func (g *Guard) accountResource(account string) string {
	if _, email, ok := strings.Cut(account, "/serviceAccounts/"); ok {
		account = email
	}
	if g.opts.Account != nil {
		if canon, ok := g.opts.Account("projects/-/serviceAccounts/" + account); ok {
			return canon
		}
	}
	// An account gcp-local doesn't know (a project's default one): its
	// project is in its email.
	_, domain, _ := strings.Cut(account, "@")
	switch {
	case strings.HasSuffix(domain, ".iam.gserviceaccount.com"):
		return "projects/" + strings.TrimSuffix(domain, ".iam.gserviceaccount.com") + "/serviceAccounts/" + account
	case domain == "developer.gserviceaccount.com": // NUMBER-compute@
		number, _, _ := strings.Cut(account, "-")
		return "projects/" + number + "/serviceAccounts/" + account
	case domain == "appspot.gserviceaccount.com": // PROJECT@
		project, _, _ := strings.Cut(account, "@")
		return "projects/" + project + "/serviceAccounts/" + account
	}
	return "projects/-/serviceAccounts/" + account
}
