package iamcheck

import (
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Method says which permission a gRPC/REST method needs. The resource it
// needs it on is the request's name, parent, resource, topic or
// subscription field (resourceName). Methods not listed need a caller but no
// permission (long-running operations, testIamPermissions).
type Method struct {
	// Perm is the permission.
	Perm string
	// Collections are the collections of the kind of resource that holds a
	// policy (a secret, a key ring and a key, ...): the resource and its
	// ancestors up to the project are checked.
	Collections []string
	// ByCollection picks the permission by the deepest of Collections in the
	// resource name, for the IAM policy methods every service shares.
	ByCollection map[string]string
	// Dynamic lists the permissions a request needs, all of them, when they
	// depend on what it does (a commit that deletes needs delete). It
	// replaces Perm.
	Dynamic func(in proto.Message) []string
	// Possible lists the permissions Dynamic may return, for tests.
	Possible []string
	// compute marks Compute Engine's methods: the resource is the project in
	// the request's project field.
	compute bool
}

var (
	secretCollections = []string{"secrets"}
	kmsCollections    = []string{"keyRings", "cryptoKeys", "importJobs"}
	queueCollections  = []string{"queues"}
	saCollections     = []string{"serviceAccounts"}
	pubsubCollections = []string{"topics", "subscriptions"}
	// allCollections are every kind of resource that has a policy of its
	// own, for testIamPermissions and for checks made as a service agent.
	allCollections = []string{"secrets", "keyRings", "cryptoKeys", "importJobs", "queues", "serviceAccounts", "topics", "subscriptions",
		"services", "jobs", "functions", "repositories", "instances", "databases", "tables", "backups"}
)

// methods is keyed by the method's full name, "package.Service.Method".
var methods = func() map[string]Method {
	m := map[string]Method{}
	add := func(service string, collections []string, perms map[string]string) {
		for name, perm := range perms {
			m[service+"."+name] = Method{Perm: perm, Collections: collections}
		}
	}

	add("google.cloud.secretmanager.v1.SecretManagerService", secretCollections, map[string]string{
		"CreateSecret": "secretmanager.secrets.create", "GetSecret": "secretmanager.secrets.get",
		"ListSecrets": "secretmanager.secrets.list", "UpdateSecret": "secretmanager.secrets.update",
		"DeleteSecret":     "secretmanager.secrets.delete",
		"AddSecretVersion": "secretmanager.versions.add", "GetSecretVersion": "secretmanager.versions.get",
		"ListSecretVersions": "secretmanager.versions.list", "AccessSecretVersion": "secretmanager.versions.access",
		"DisableSecretVersion": "secretmanager.versions.disable", "EnableSecretVersion": "secretmanager.versions.enable",
		"DestroySecretVersion": "secretmanager.versions.destroy",
	})

	add("google.cloud.kms.v1.KeyManagementService", kmsCollections, map[string]string{
		"CreateKeyRing": "cloudkms.keyRings.create", "GetKeyRing": "cloudkms.keyRings.get", "ListKeyRings": "cloudkms.keyRings.list",
		"CreateCryptoKey": "cloudkms.cryptoKeys.create", "GetCryptoKey": "cloudkms.cryptoKeys.get", "ListCryptoKeys": "cloudkms.cryptoKeys.list",
		"UpdateCryptoKey": "cloudkms.cryptoKeys.update", "UpdateCryptoKeyPrimaryVersion": "cloudkms.cryptoKeys.update",
		"CreateCryptoKeyVersion": "cloudkms.cryptoKeyVersions.create", "ImportCryptoKeyVersion": "cloudkms.cryptoKeyVersions.create", "GetCryptoKeyVersion": "cloudkms.cryptoKeyVersions.get",
		"ListCryptoKeyVersions": "cloudkms.cryptoKeyVersions.list", "UpdateCryptoKeyVersion": "cloudkms.cryptoKeyVersions.update",
		"DestroyCryptoKeyVersion": "cloudkms.cryptoKeyVersions.destroy", "RestoreCryptoKeyVersion": "cloudkms.cryptoKeyVersions.restore",
		"GetPublicKey": "cloudkms.cryptoKeyVersions.viewPublicKey",
		"Encrypt":      "cloudkms.cryptoKeyVersions.useToEncrypt", "RawEncrypt": "cloudkms.cryptoKeyVersions.useToEncrypt",
		"Decrypt": "cloudkms.cryptoKeyVersions.useToDecrypt", "RawDecrypt": "cloudkms.cryptoKeyVersions.useToDecrypt",
		"AsymmetricDecrypt": "cloudkms.cryptoKeyVersions.useToDecrypt",
		"AsymmetricSign":    "cloudkms.cryptoKeyVersions.useToSign", "MacSign": "cloudkms.cryptoKeyVersions.useToSign",
		"MacVerify":       "cloudkms.cryptoKeyVersions.useToVerify",
		"CreateImportJob": "cloudkms.importJobs.create", "GetImportJob": "cloudkms.importJobs.get", "ListImportJobs": "cloudkms.importJobs.list",
	})

	for _, v := range []string{"v2", "v2beta3"} {
		add("google.cloud.tasks."+v+".CloudTasks", queueCollections, map[string]string{
			"CreateQueue": "cloudtasks.queues.create", "GetQueue": "cloudtasks.queues.get", "ListQueues": "cloudtasks.queues.list",
			"UpdateQueue": "cloudtasks.queues.update", "DeleteQueue": "cloudtasks.queues.delete", "PurgeQueue": "cloudtasks.queues.purge",
			"PauseQueue": "cloudtasks.queues.pause", "ResumeQueue": "cloudtasks.queues.resume",
			"CreateTask": "cloudtasks.tasks.create", "GetTask": "cloudtasks.tasks.get", "ListTasks": "cloudtasks.tasks.list",
			"DeleteTask": "cloudtasks.tasks.delete", "RunTask": "cloudtasks.tasks.run",
		})
	}

	add("google.iam.admin.v1.IAM", saCollections, map[string]string{
		"CreateServiceAccount": "iam.serviceAccounts.create", "ListServiceAccounts": "iam.serviceAccounts.list",
		"GetServiceAccount": "iam.serviceAccounts.get", "PatchServiceAccount": "iam.serviceAccounts.update",
		"UpdateServiceAccount": "iam.serviceAccounts.update", "DeleteServiceAccount": "iam.serviceAccounts.delete",
		"DisableServiceAccount": "iam.serviceAccounts.disable", "EnableServiceAccount": "iam.serviceAccounts.enable",
		"CreateServiceAccountKey": "iam.serviceAccountKeys.create", "ListServiceAccountKeys": "iam.serviceAccountKeys.list",
		"GetServiceAccountKey": "iam.serviceAccountKeys.get", "DeleteServiceAccountKey": "iam.serviceAccountKeys.delete",
		"UploadServiceAccountKey": "iam.serviceAccountKeys.create", "UndeleteServiceAccount": "iam.serviceAccounts.undelete",
		"DisableServiceAccountKey": "iam.serviceAccountKeys.disable", "EnableServiceAccountKey": "iam.serviceAccountKeys.enable",
	})

	add("google.iam.admin.v1.IAM", nil, map[string]string{
		"CreateRole": "iam.roles.create", "GetRole": "iam.roles.get", "ListRoles": "iam.roles.list",
		"UpdateRole": "iam.roles.update", "DeleteRole": "iam.roles.delete", "UndeleteRole": "iam.roles.undelete",
	})
	add("google.iam.v2.Policies", nil, map[string]string{
		"CreatePolicy": "iam.denypolicies.create", "GetPolicy": "iam.denypolicies.get",
		"ListPolicies": "iam.denypolicies.list", "UpdatePolicy": "iam.denypolicies.update",
		"DeletePolicy": "iam.denypolicies.delete",
	})

	add("google.pubsub.v1.Publisher", pubsubCollections, map[string]string{
		"CreateTopic": "pubsub.topics.create", "GetTopic": "pubsub.topics.get", "UpdateTopic": "pubsub.topics.update",
		"ListTopics": "pubsub.topics.list", "DeleteTopic": "pubsub.topics.delete", "Publish": "pubsub.topics.publish",
		"ListTopicSubscriptions": "pubsub.topics.get",
	})
	add("google.pubsub.v1.Subscriber", pubsubCollections, map[string]string{
		"CreateSubscription": "pubsub.subscriptions.create", "GetSubscription": "pubsub.subscriptions.get",
		"UpdateSubscription": "pubsub.subscriptions.update", "ListSubscriptions": "pubsub.subscriptions.list",
		"DeleteSubscription": "pubsub.subscriptions.delete", "ModifyAckDeadline": "pubsub.subscriptions.consume",
		"Acknowledge": "pubsub.subscriptions.consume", "Pull": "pubsub.subscriptions.consume",
		"StreamingPull": "pubsub.subscriptions.consume", "Seek": "pubsub.subscriptions.consume",
		"ModifyPushConfig": "pubsub.subscriptions.update",
	})

	// The IAM policy methods are one service for every API; the permission
	// follows the resource.
	get, set := map[string]string{}, map[string]string{}
	for _, c := range []struct{ collection, prefix string }{
		{"secrets", "secretmanager.secrets"}, {"keyRings", "cloudkms.keyRings"}, {"cryptoKeys", "cloudkms.cryptoKeys"},
		{"importJobs", "cloudkms.importJobs"}, {"queues", "cloudtasks.queues"}, {"serviceAccounts", "iam.serviceAccounts"},
		{"topics", "pubsub.topics"}, {"subscriptions", "pubsub.subscriptions"},
	} {
		get[c.collection], set[c.collection] = c.prefix+".getIamPolicy", c.prefix+".setIamPolicy"
	}
	m["google.iam.v1.IAMPolicy.GetIamPolicy"] = Method{Collections: allCollections, ByCollection: get}
	m["google.iam.v1.IAMPolicy.SetIamPolicy"] = Method{Collections: allCollections, ByCollection: set}
	m["google.iam.admin.v1.IAM.GetIamPolicy"] = Method{Perm: "iam.serviceAccounts.getIamPolicy", Collections: saCollections}
	m["google.iam.admin.v1.IAM.SetIamPolicy"] = Method{Perm: "iam.serviceAccounts.setIamPolicy", Collections: saCollections}
	return m
}()

// requestFields are the request fields that name the resource, in the order
// they're tried.
var requestFields = []protoreflect.Name{"name", "resource", "parent", "topic", "subscription", "project", "location"}

// resourceName returns the resource a request is about: the first of
// requestFields that is set, else the name of the first embedded resource
// (UpdateSecretRequest.secret.name).
func resourceName(msg proto.Message) string {
	name := requestResource(msg)
	// A metrics scope is named after its scoping project, outside projects/.
	if rest, ok := strings.CutPrefix(name, "locations/global/metricsScopes/"); ok {
		project, _, _ := strings.Cut(rest, "/")
		return "projects/" + project
	}
	return name
}

func requestResource(msg proto.Message) string {
	m := msg.ProtoReflect()
	fields := m.Descriptor().Fields()
	for _, n := range requestFields {
		if fd := fields.ByName(n); fd != nil && fd.Kind() == protoreflect.StringKind && !fd.IsList() {
			if v := m.Get(fd).String(); v != "" {
				return v
			}
		}
	}
	// Any other string field that holds a resource name: a database, a
	// session, a table, a sink (the first, in the order the proto declares).
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if fd.Kind() == protoreflect.StringKind && !fd.IsList() {
			if v := m.Get(fd).String(); strings.HasPrefix(v, "projects/") {
				return v
			}
		}
	}
	for i := 0; i < fields.Len(); i++ { // resource_names, on log queries
		fd := fields.Get(i)
		if fd.Kind() == protoreflect.StringKind && fd.IsList() && m.Get(fd).List().Len() > 0 {
			if v := m.Get(fd).List().Get(0).String(); strings.HasPrefix(v, "projects/") {
				return v
			}
		}
	}
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() || !m.Has(fd) {
			continue
		}
		if nested := fd.Message().Fields().ByName("name"); nested != nil && nested.Kind() == protoreflect.StringKind {
			if v := m.Get(fd).Message().Get(nested).String(); v != "" {
				return v
			}
		}
	}
	// A bare project ID: Datastore's project_id, Dataproc's, GKE's.
	if fd := fields.ByName("project_id"); fd != nil && fd.Kind() == protoreflect.StringKind {
		if v := m.Get(fd).String(); v != "" {
			return "projects/" + v
		}
	}
	return ""
}

// computeResource is the project of a Compute Engine request, whose
// resource field is an instance, a disk or a firewall, not a name to check.
func computeResource(msg proto.Message) string {
	m := msg.ProtoReflect()
	for _, field := range []protoreflect.Name{"parent_id", "target_resource"} {
		if fd := m.Descriptor().Fields().ByName(field); fd != nil && fd.Kind() == protoreflect.StringKind {
			if v := m.Get(fd).String(); strings.HasPrefix(v, "organizations/") || strings.HasPrefix(v, "folders/") {
				return v
			}
		}
	}
	if fd := m.Descriptor().Fields().ByName("project"); fd != nil && fd.Kind() == protoreflect.StringKind {
		if v := m.Get(fd).String(); v != "" {
			return "projects/" + v
		}
	}
	return ""
}

// permissionFor returns the permission a method needs on a resource name.
func (mt Method) permissionFor(resource string) string {
	if mt.ByCollection == nil {
		return mt.Perm
	}
	segs := strings.Split(resource, "/")
	perm := ""
	for i := 0; i+1 < len(segs); i += 2 {
		if p, ok := mt.ByCollection[segs[i]]; ok {
			perm = p
		}
	}
	return perm
}

// ancestors lists the policy-bearing resources of a name, most specific
// first, ending with the project: "projects/p/locations/l/keyRings/r/
// cryptoKeys/k/cryptoKeyVersions/1" gives the key, the key ring, "projects/p".
// ok is false when the name doesn't start with projects/ID.
func ancestors(name string, collections []string) (chain []string, ok bool) {
	segs := strings.Split(strings.Trim(name, "/"), "/")
	if len(segs) < 2 || segs[0] != "projects" || segs[1] == "" {
		return nil, false
	}
	for i := 2; i+1 < len(segs); i += 2 {
		for _, c := range collections {
			if segs[i] == c {
				chain = append([]string{strings.Join(segs[:i+2], "/")}, chain...)
			}
		}
	}
	return append(chain, "projects/"+segs[1]), true
}
