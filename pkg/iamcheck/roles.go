package iamcheck

import "strings"

// Predefined roles and the permissions they carry, for the roles the checked
// services use. Written from Google's role reference as I know it, not
// generated from it: a role missing here grants nothing, and custom roles
// aren't emulated.

// perms builds a permission list from a service prefix and its verbs.
func perms(prefix string, verbs ...string) []string {
	out := make([]string, len(verbs))
	for i, v := range verbs {
		out[i] = prefix + "." + v
	}
	return out
}

func join(lists ...[]string) []string {
	var out []string
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

var (
	objectRead   = perms("storage.objects", "get", "list")
	objectWrite  = perms("storage.objects", "create", "delete", "update")
	objectAll    = join(objectRead, objectWrite, perms("storage.objects", "getIamPolicy", "setIamPolicy"))
	bucketRead   = perms("storage.buckets", "get", "list")
	bucketManage = perms("storage.buckets", "create", "delete", "update", "getIamPolicy", "setIamPolicy")

	secretVersionRead = perms("secretmanager.versions", "get", "list")
	secretView        = join(perms("secretmanager.secrets", "get", "list", "getIamPolicy"), secretVersionRead)
	secretVersionMgmt = perms("secretmanager.versions", "add", "enable", "disable", "destroy")

	kmsView = join(perms("cloudkms.keyRings", "get", "list"), perms("cloudkms.cryptoKeys", "get", "list"),
		perms("cloudkms.cryptoKeyVersions", "get", "list"), perms("cloudkms.importJobs", "get", "list"))
	kmsAdmin = join(kmsView,
		perms("cloudkms.keyRings", "create", "getIamPolicy", "setIamPolicy"),
		perms("cloudkms.cryptoKeys", "create", "update", "getIamPolicy", "setIamPolicy"),
		perms("cloudkms.cryptoKeyVersions", "create", "update", "destroy", "restore", "viewPublicKey"),
		perms("cloudkms.importJobs", "create", "useToImport", "getIamPolicy", "setIamPolicy"))

	tasksQueueView = perms("cloudtasks.queues", "get", "list")
	tasksView      = join(tasksQueueView, perms("cloudtasks.tasks", "get", "list"))

	saView = perms("iam.serviceAccounts", "get", "list")
	keyAll = perms("iam.serviceAccountKeys", "create", "delete", "get", "list", "disable", "enable")

	pubsubView = join(perms("pubsub.topics", "get", "list", "getIamPolicy"),
		perms("pubsub.subscriptions", "get", "list", "getIamPolicy"))
	pubsubUse = []string{"pubsub.topics.publish", "pubsub.topics.create", "pubsub.topics.update", "pubsub.topics.delete",
		"pubsub.topics.attachSubscription", "pubsub.subscriptions.consume", "pubsub.subscriptions.create",
		"pubsub.subscriptions.update", "pubsub.subscriptions.delete"}
)

// rolePermissions lists the permissions of every predefined role other than
// the basic ones, which roleHas handles.
var rolePermissions = map[string][]string{
	// Cloud Storage
	"roles/storage.objectViewer":       objectRead,
	"roles/storage.objectCreator":      {"storage.objects.create"},
	"roles/storage.objectUser":         join(objectRead, objectWrite),
	"roles/storage.objectAdmin":        objectAll,
	"roles/storage.legacyObjectReader": objectRead,
	"roles/storage.legacyObjectOwner":  perms("storage.objects", "get", "list", "update", "getIamPolicy", "setIamPolicy"),
	"roles/storage.legacyBucketReader": {"storage.buckets.get", "storage.objects.list"},
	"roles/storage.legacyBucketWriter": {"storage.buckets.get", "storage.objects.list", "storage.objects.create", "storage.objects.delete"},
	"roles/storage.legacyBucketOwner": join(bucketRead, []string{"storage.buckets.update", "storage.buckets.getIamPolicy", "storage.buckets.setIamPolicy"},
		objectRead, []string{"storage.objects.create", "storage.objects.delete"}),
	"roles/storage.admin": join(bucketRead, bucketManage, objectAll),

	// Secret Manager
	"roles/secretmanager.secretAccessor":       {"secretmanager.versions.access"},
	"roles/secretmanager.secretVersionAdder":   {"secretmanager.versions.add"},
	"roles/secretmanager.secretVersionManager": join(secretVersionMgmt, secretVersionRead),
	"roles/secretmanager.viewer":               secretView,
	"roles/secretmanager.admin": join(secretView, secretVersionMgmt, []string{"secretmanager.versions.access"},
		perms("secretmanager.secrets", "create", "update", "delete", "setIamPolicy")),

	// Cloud KMS
	"roles/cloudkms.cryptoKeyEncrypter":          {"cloudkms.cryptoKeyVersions.useToEncrypt"},
	"roles/cloudkms.cryptoKeyDecrypter":          {"cloudkms.cryptoKeyVersions.useToDecrypt"},
	"roles/cloudkms.cryptoKeyEncrypterDecrypter": {"cloudkms.cryptoKeyVersions.useToEncrypt", "cloudkms.cryptoKeyVersions.useToDecrypt"},
	"roles/cloudkms.signer":                      {"cloudkms.cryptoKeyVersions.useToSign", "cloudkms.cryptoKeyVersions.viewPublicKey"},
	"roles/cloudkms.signerVerifier":              {"cloudkms.cryptoKeyVersions.useToSign", "cloudkms.cryptoKeyVersions.useToVerify", "cloudkms.cryptoKeyVersions.viewPublicKey"},
	"roles/cloudkms.verifier":                    {"cloudkms.cryptoKeyVersions.useToVerify", "cloudkms.cryptoKeyVersions.viewPublicKey"},
	"roles/cloudkms.publicKeyViewer":             {"cloudkms.cryptoKeyVersions.viewPublicKey"},
	"roles/cloudkms.viewer":                      kmsView,
	"roles/cloudkms.admin":                       kmsAdmin,

	// Cloud Tasks
	"roles/cloudtasks.enqueuer":    {"cloudtasks.tasks.create", "cloudtasks.queues.get"},
	"roles/cloudtasks.taskRunner":  {"cloudtasks.tasks.run", "cloudtasks.tasks.get", "cloudtasks.tasks.list", "cloudtasks.queues.get"},
	"roles/cloudtasks.taskDeleter": {"cloudtasks.tasks.delete", "cloudtasks.queues.get"},
	"roles/cloudtasks.viewer":      tasksView,
	"roles/cloudtasks.queueAdmin":  join(perms("cloudtasks.queues", "create", "delete", "update", "pause", "resume", "purge"), tasksQueueView),
	"roles/cloudtasks.admin": join(tasksView, perms("cloudtasks.queues", "create", "delete", "update", "pause", "resume", "purge", "getIamPolicy", "setIamPolicy"),
		perms("cloudtasks.tasks", "create", "delete", "run")),

	// IAM
	"roles/iam.serviceAccountUser":         join(saView, []string{"iam.serviceAccounts.actAs"}),
	"roles/iam.serviceAccountTokenCreator": join(saView, perms("iam.serviceAccounts", "getAccessToken", "getOpenIdToken", "implicitDelegation", "signBlob", "signJwt")),
	"roles/iam.serviceAccountViewer":       join(saView, []string{"iam.serviceAccounts.getIamPolicy"}),
	"roles/iam.serviceAccountKeyAdmin":     join(saView, keyAll),
	"roles/iam.serviceAccountAdmin":        join(saView, perms("iam.serviceAccounts", "create", "update", "delete", "disable", "enable", "getIamPolicy", "setIamPolicy", "actAs")),

	// Project policies
	"roles/resourcemanager.projectIamAdmin": {"resourcemanager.projects.getIamPolicy", "resourcemanager.projects.setIamPolicy"},

	// Pub/Sub
	"roles/pubsub.publisher":  {"pubsub.topics.publish"},
	"roles/pubsub.subscriber": {"pubsub.subscriptions.consume", "pubsub.topics.attachSubscription"},
	"roles/pubsub.viewer":     pubsubView,
	"roles/pubsub.editor":     join(pubsubView, pubsubUse),
	"roles/pubsub.admin":      join(pubsubView, pubsubUse, []string{"pubsub.topics.setIamPolicy", "pubsub.subscriptions.setIamPolicy"}),
}

// roleSets is rolePermissions as sets, built once.
var roleSets = func() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for role, ps := range rolePermissions {
		out[role] = toSet(ps)
	}
	return out
}()

func toSet(ps []string) map[string]bool {
	set := make(map[string]bool, len(ps))
	for _, p := range ps {
		set[p] = true
	}
	return set
}

// viewerPermissions are what roles/viewer carries: reading metadata, never
// data (object contents, secret values, key use).
var viewerPermissions = toSet(join(
	bucketRead, []string{"storage.buckets.getIamPolicy"},
	perms("secretmanager.secrets", "get", "list"), secretVersionRead,
	kmsView, tasksView, saView, perms("iam.serviceAccountKeys", "get", "list"), pubsubView))

// roleHas reports whether role grants permission. roles/owner grants every
// permission; roles/editor every permission gcp-local knows except changing
// IAM policies and reading or changing the project's; roles/viewer the read-only metadata permissions. Any other
// role grants what rolePermissions lists.
func roleHas(role, permission string) bool {
	switch role {
	case "roles/owner":
		return true
	case "roles/editor":
		return Known(permission) && !strings.HasSuffix(permission, ".setIamPolicy") && !strings.HasPrefix(permission, "resourcemanager.")
	case "roles/viewer":
		return viewerPermissions[permission]
	}
	return roleSets[role][permission]
}

// Known reports whether gcp-local has a permission in its tables.
func Known(permission string) bool { return knownPermissions[permission] }

var knownPermissions = func() map[string]bool {
	set := map[string]bool{}
	for _, ps := range rolePermissions {
		for _, p := range ps {
			set[p] = true
		}
	}
	for _, m := range methods {
		set[m.Perm] = true
		for _, p := range m.ByCollection {
			set[p] = true
		}
	}
	for _, p := range storagePermissions {
		set[p] = true
	}
	return set
}()
