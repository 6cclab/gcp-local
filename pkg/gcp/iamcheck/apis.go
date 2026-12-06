package iamcheck

import (
	"net/http"
	"strings"
)

// apis lists the services whose permissions are derived (derive.go), by the
// full name of the gRPC service. Services that share an api are listed in
// groups below. A method that breaks the naming convention has an entry in
// the api's over; "-" there means the method needs a caller and no
// permission. Only the services gcp-local serves are listed.
var apis = func() map[string]*api {
	m := map[string]*api{}
	group := func(a *api, services ...string) {
		for _, s := range services {
			m[s] = a
		}
	}

	group(&api{prefix: "serviceusage", over: map[string]string{
		"BatchEnableServices": "serviceusage.services.enable",
		"BatchGetServices":    "serviceusage.services.get",
		"EnableService":       "serviceusage.services.enable",
		"DisableService":      "serviceusage.services.disable",
		"GetService":          "serviceusage.services.get",
		"ListServices":        "serviceusage.services.list",
	}}, "google.api.serviceusage.v1.ServiceUsage")
	group(&api{prefix: "bigquery", collections: bigqueryCollections, over: map[string]string{
		"CreateReadSession": "bigquery.readsessions.create", "ReadRows": "bigquery.readsessions.getData", "SplitReadStream": "bigquery.readsessions.update",
	}}, "google.cloud.bigquery.storage.v1.BigQueryRead")
	group(&api{prefix: "bigquery", collections: bigqueryCollections, over: map[string]string{
		"CreateWriteStream": "bigquery.tables.updateData", "GetWriteStream": "bigquery.tables.get",
		"AppendRows": "bigquery.tables.updateData", "FinalizeWriteStream": "bigquery.tables.updateData",
		"FlushRows": "bigquery.tables.updateData", "BatchCommitWriteStreams": "bigquery.tables.updateData",
	}}, "google.cloud.bigquery.storage.v1.BigQueryWrite")

	group(&api{prefix: "bigquery", collections: []string{"connections"}, iam: map[string]string{"connections": "bigquery.connections"}}, "google.cloud.bigquery.connection.v1.ConnectionService")
	group(&api{prefix: "bigquery", collections: []string{"reservations"}, iam: map[string]string{"reservations": "bigquery.reservations"}, over: map[string]string{
		"CreateAssignment": "bigquery.reservationAssignments.create", "ListAssignments": "bigquery.reservationAssignments.list",
		"DeleteAssignment": "bigquery.reservationAssignments.delete", "UpdateAssignment": "bigquery.reservationAssignments.create",
		"SearchAssignments": "bigquery.reservationAssignments.search", "SearchAllAssignments": "bigquery.reservationAssignments.search",
		"MoveAssignment": "bigquery.reservationAssignments.create", "SplitCapacityCommitment": "bigquery.capacityCommitments.update",
		"MergeCapacityCommitments": "bigquery.capacityCommitments.update",
	}}, "google.cloud.bigquery.reservation.v1.ReservationService")
	group(&api{prefix: "bigquery", over: map[string]string{
		"GetDataSource": "bigquery.transfers.get", "ListDataSources": "bigquery.transfers.get", "CheckValidCreds": "bigquery.transfers.get",
		"CreateTransferConfig": "bigquery.transfers.update", "UpdateTransferConfig": "bigquery.transfers.update", "DeleteTransferConfig": "bigquery.transfers.update",
		"GetTransferConfig": "bigquery.transfers.get", "ListTransferConfigs": "bigquery.transfers.get", "ScheduleTransferRuns": "bigquery.transfers.update",
		"StartManualTransferRuns": "bigquery.transfers.update", "GetTransferRun": "bigquery.transfers.get", "DeleteTransferRun": "bigquery.transfers.update",
		"ListTransferRuns": "bigquery.transfers.get", "ListTransferLogs": "bigquery.transfers.get",
	}}, "google.cloud.bigquery.datatransfer.v1.DataTransferService")

	// The services that were guarded first have a hand-written table
	// (methods.go), which comes first; these cover the methods it leaves out.
	group(&api{
		prefix: "cloudkms", collections: kmsCollections,
		iam: map[string]string{"keyRings": "cloudkms.keyRings", "cryptoKeys": "cloudkms.cryptoKeys", "importJobs": "cloudkms.importJobs"},
		over: map[string]string{
			"Decapsulate": "cloudkms.cryptoKeyVersions.useToDecapsulate", "GenerateRandomBytes": "cloudkms.locations.generateRandomBytes",
			"ExportTrustedKeyWrappedCryptoKeyVersion": "cloudkms.cryptoKeyVersions.trustedImportExport",
			"ImportTrustedKeyWrappedCryptoKeyVersion": "cloudkms.cryptoKeyVersions.trustedImportExport",
			"ShowEffectiveAutokeyConfig":              "cloudkms.projects.showEffectiveAutokeyConfig",
		},
	}, "google.cloud.kms.v1.KeyManagementService", "google.cloud.kms.v1.Autokey", "google.cloud.kms.v1.AutokeyAdmin")

	group(&api{
		prefix: "secretmanager", collections: secretCollections, iam: map[string]string{"secrets": "secretmanager.secrets"},
		over: map[string]string{"EnableManagedRotation": "secretmanager.secrets.enableManagedRotation"},
	}, "google.cloud.secretmanager.v1.SecretManagerService")

	group(&api{
		prefix: "cloudtasks", collections: queueCollections, iam: map[string]string{"queues": "cloudtasks.queues"},
		over: map[string]string{
			"BatchCreateTasks": "cloudtasks.tasks.create", "BatchDeleteTasks": "cloudtasks.tasks.delete",
			"GetCmekConfig": "cloudtasks.cmekConfig.get", "UpdateCmekConfig": "cloudtasks.cmekConfig.update",
		},
	}, "google.cloud.tasks.v2.CloudTasks", "google.cloud.tasks.v2beta3.CloudTasks")

	group(&api{
		prefix: "iam", collections: saCollections, iam: map[string]string{"serviceAccounts": "iam.serviceAccounts"},
		over: map[string]string{
			"LintPolicy": callerOnly, "QueryAuditableServices": callerOnly, "QueryGrantableRoles": callerOnly, "QueryTestablePermissions": callerOnly,
			"SignBlob": "iam.serviceAccounts.signBlob", "SignJwt": "iam.serviceAccounts.signJwt", "UploadServiceAccountKey": "iam.serviceAccountKeys.create",
		},
	}, "google.iam.admin.v1.IAM")

	group(&api{
		prefix: "pubsub", collections: pubsubCollections,
		over: map[string]string{
			"DetachSubscription": "pubsub.topics.detachSubscription", "ListTopicSnapshots": "pubsub.topics.get",
			"ValidateMessage": "pubsub.schemas.validate", "ListSchemaRevisions": "pubsub.schemas.listRevisions",
			"DeleteSchemaRevision": "pubsub.schemas.delete",
		},
	}, "google.pubsub.v1.Publisher", "google.pubsub.v1.Subscriber", "google.pubsub.v1.SchemaService")

	group(&api{
		prefix: "run", collections: []string{"services", "jobs", "workerPools"},
		iam: map[string]string{"services": "run.services", "jobs": "run.jobs", "workerPools": "run.workerpools"},
		// Worker pool permissions are spelled run.workerpools.*, not derived from the method names.
		over: map[string]string{
			"CreateWorkerPool": "run.workerpools.create", "GetWorkerPool": "run.workerpools.get", "ListWorkerPools": "run.workerpools.list",
			"UpdateWorkerPool": "run.workerpools.update", "DeleteWorkerPool": "run.workerpools.delete",
		},
	}, "google.cloud.run.v2.Services", "google.cloud.run.v2.Jobs", "google.cloud.run.v2.Executions",
		"google.cloud.run.v2.Revisions", "google.cloud.run.v2.Tasks", "google.cloud.run.v2.WorkerPools")

	group(&api{
		prefix: "cloudfunctions", collections: []string{"functions"},
		iam: map[string]string{"functions": "cloudfunctions.functions"},
		over: map[string]string{
			"GenerateUploadUrl": "cloudfunctions.functions.sourceCodeSet", "GenerateDownloadUrl": "cloudfunctions.functions.sourceCodeGet",
			"ListRuntimes": callerOnly,
		},
	}, "google.cloud.functions.v2.FunctionService", "google.cloud.functions.v1.CloudFunctionsService")

	group(&api{prefix: "cloudscheduler", over: map[string]string{"ResumeJob": "cloudscheduler.jobs.enable"}},
		"google.cloud.scheduler.v1.CloudScheduler")

	group(&api{prefix: "workflows", over: map[string]string{"ListWorkflowRevisions": "workflows.workflows.listRevision"}},
		"google.cloud.workflows.v1.Workflows", "google.cloud.workflows.executions.v1.Executions")

	group(&api{prefix: "eventarc", over: map[string]string{"ListMessageBusEnrollments": "eventarc.messageBuses.get"}},
		"google.cloud.eventarc.v1.Eventarc")
	// The Publishing API: a provider publishes to a channel or channel
	// connection, an Eventarc Advanced client to a message bus.
	group(&api{prefix: "eventarc", over: map[string]string{
		"PublishEvents": "eventarc.channels.publish", "PublishChannelConnectionEvents": "eventarc.channelConnections.publish",
		"Publish": "eventarc.messageBuses.publish",
	}}, "google.cloud.eventarc.publishing.v1.Publisher")

	// Cloud Storage's Control API. Authorize checks a bucket, or a folder in
	// one, against the bucket's policy.
	group(&api{prefix: "storage", iam: map[string]string{"buckets": "storage.buckets"}, over: map[string]string{
		"CreateRapidCache": "storage.anywhereCaches.create", "DisableRapidCache": "storage.anywhereCaches.disable",
		"GetRapidCache": "storage.anywhereCaches.get", "ListRapidCaches": "storage.anywhereCaches.list", "UpdateRapidCache": "storage.anywhereCaches.update",
		"DeleteFolderRecursive": "storage.folders.delete", "GetStorageLayout": "storage.objects.list",
		"GetProjectIntelligenceConfig": "storage.intelligenceConfigs.get", "UpdateProjectIntelligenceConfig": "storage.intelligenceConfigs.update",
		"GetFolderIntelligenceConfig": "storage.intelligenceConfigs.get", "UpdateFolderIntelligenceConfig": "storage.intelligenceConfigs.update",
		"GetOrganizationIntelligenceConfig": "storage.intelligenceConfigs.get", "UpdateOrganizationIntelligenceConfig": "storage.intelligenceConfigs.update",
		"GetIntelligenceFinding": "storage.buckets.viewIntelligenceDetails", "GetIntelligenceFindingRevision": "storage.buckets.viewIntelligenceDetails",
		"ListIntelligenceFindings": "storage.buckets.viewIntelligenceDetails", "ListIntelligenceFindingRevisions": "storage.buckets.viewIntelligenceDetails",
		"SummarizeIntelligenceFindings": "storage.buckets.viewIntelligenceDetails", "ViewObjectFullContext": "storage.objects.get",
	}}, storageControlService)

	group(&api{prefix: "redis", over: map[string]string{
		"GetInstanceAuthString": "redis.instances.getAuthString", "RescheduleMaintenance": "redis.instances.rescheduleMaintenance",
	}}, "google.cloud.redis.v1.CloudRedis")

	group(&api{prefix: "alloydb", over: map[string]string{
		"BatchCreateInstances": "alloydb.instances.create", "CreateSecondaryCluster": "alloydb.clusters.create",
		"CreateSecondaryInstance": "alloydb.instances.create", "RestoreCluster": "alloydb.clusters.create",
		"ExportCluster": "alloydb.clusters.export", "ImportCluster": "alloydb.clusters.import", "UpgradeCluster": "alloydb.clusters.upgrade",
		"ExecuteSql": "alloydb.instances.executeSql", "GetConnectionInfo": "alloydb.instances.get",
		"GenerateClientCertificate": "alloydb.clusters.generateClientCertificate", "InjectFault": "alloydb.instances.injectFault",
	}}, "google.cloud.alloydb.v1.AlloyDBAdmin", "google.cloud.alloydb.v1alpha.AlloyDBAdmin", "google.cloud.alloydb.v1beta.AlloyDBAdmin")

	group(&api{prefix: "dataproc", over: map[string]string{
		"DiagnoseCluster": "dataproc.clusters.get", "SubmitJob": "dataproc.jobs.create", "SubmitJobAsOperation": "dataproc.jobs.create",
		"InstantiateInlineWorkflowTemplate": "dataproc.workflowTemplates.instantiateInline",
	}},
		"google.cloud.dataproc.v1.AutoscalingPolicyService", "google.cloud.dataproc.v1.BatchController",
		"google.cloud.dataproc.v1.ClusterController", "google.cloud.dataproc.v1.JobController",
		"google.cloud.dataproc.v1.WorkflowTemplateService")

	// GKE: changing a node pool, the labels or the addons is updating the cluster.
	gke := map[string]string{"GetServerConfig": callerOnly, "GetJSONWebKeys": callerOnly, "ListUsableSubnetworks": callerOnly}
	for _, name := range []string{"CreateNodePool", "DeleteNodePool", "UpdateNodePool", "CompleteNodePoolUpgrade", "RollbackNodePoolUpgrade",
		"SetNodePoolAutoscaling", "SetNodePoolManagement", "SetNodePoolSize", "SetAddonsConfig", "SetLabels", "SetLegacyAbac", "SetLocations",
		"SetLoggingService", "SetMonitoringService", "SetMaintenancePolicy", "SetMasterAuth", "SetNetworkPolicy", "StartIPRotation",
		"CompleteIPRotation", "UpdateMaster", "CompleteControlPlaneUpgrade", "CancelOperation"} {
		gke[name] = "container.clusters.update"
	}
	for _, name := range []string{"GetNodePool", "ListNodePools", "CheckAutopilotCompatibility", "FetchClusterUpgradeInfo", "FetchNodePoolUpgradeInfo"} {
		gke[name] = "container.clusters.get"
	}
	group(&api{prefix: "container", over: gke}, "google.container.v1.ClusterManager")

	group(&api{prefix: "logging", over: map[string]string{
		"CopyLogEntries": "logging.buckets.copyLogEntries", "CreateBucketAsync": "logging.buckets.create", "UpdateBucketAsync": "logging.buckets.update",
		"GetCmekSettings": "logging.settings.get", "UpdateCmekSettings": "logging.settings.update", "GetSettings": "logging.settings.get",
		"UpdateSettings": "logging.settings.update", "ListMonitoredResourceDescriptors": callerOnly,
		"WriteLogEntries": "logging.logEntries.create", "TailLogEntries": "logging.logEntries.list",
	}}, "google.logging.v2.ConfigServiceV2", "google.logging.v2.LoggingServiceV2", "google.logging.v2.MetricsServiceV2")

	group(&api{prefix: "monitoring", over: map[string]string{
		"ListGroupMembers": "monitoring.groups.get", "CreateServiceTimeSeries": "monitoring.timeSeries.create", "QueryTimeSeries": "monitoring.timeSeries.list",
		"CreateServiceLevelObjective": "monitoring.slos.create", "GetServiceLevelObjective": "monitoring.slos.get",
		"ListServiceLevelObjectives": "monitoring.slos.list", "UpdateServiceLevelObjective": "monitoring.slos.update",
		"DeleteServiceLevelObjective": "monitoring.slos.delete", "ListUptimeCheckIps": callerOnly,
		"GetNotificationChannelVerificationCode":  "monitoring.notificationChannels.getVerificationCode",
		"SendNotificationChannelVerificationCode": "monitoring.notificationChannels.sendVerificationCode",
		// Metrics scopes: linking and unlinking need metricsScopes.link (Monitoring Admin); reading
		// one needs what Monitoring Viewer has on the scoping project.
		"CreateMonitoredProject": "monitoring.metricsScopes.link", "DeleteMonitoredProject": "monitoring.metricsScopes.link",
		"GetMetricsScope": "resourcemanager.projects.get", "ListMetricsScopesByMonitoredProject": "resourcemanager.projects.get",
	}},
		"google.monitoring.v3.AlertPolicyService", "google.monitoring.v3.GroupService", "google.monitoring.v3.MetricService",
		"google.monitoring.v3.NotificationChannelService", "google.monitoring.v3.QueryService", "google.monitoring.v3.ServiceMonitoringService",
		"google.monitoring.v3.SnoozeService", "google.monitoring.v3.UptimeCheckService", "google.monitoring.dashboard.v1.DashboardsService",
		"google.monitoring.metricsscope.v1.MetricsScopes")

	group(&api{
		prefix: "artifactregistry", collections: []string{"repositories"},
		iam: map[string]string{"repositories": "artifactregistry.repositories"},
		over: map[string]string{
			"GetDockerImage": "artifactregistry.dockerimages.get", "ListDockerImages": "artifactregistry.dockerimages.list",
			"GetMavenArtifact": "artifactregistry.mavenartifacts.get", "ListMavenArtifacts": "artifactregistry.mavenartifacts.list",
			"GetNpmPackage": "artifactregistry.npmpackages.get", "ListNpmPackages": "artifactregistry.npmpackages.list",
			"GetPythonPackage": "artifactregistry.pythonpackages.get", "ListPythonPackages": "artifactregistry.pythonpackages.list",
			"GetProjectSettings": "artifactregistry.projectsettings.get", "UpdateProjectSettings": "artifactregistry.projectsettings.update",
			"GetVPCSCConfig": "artifactregistry.projectconfigs.get", "UpdateVPCSCConfig": "artifactregistry.projectconfigs.update",
			"ImportAptArtifacts": "artifactregistry.aptartifacts.create", "ImportYumArtifacts": "artifactregistry.yumartifacts.create",
			"ExportArtifact": "artifactregistry.repositories.exportArtifacts", "BatchDeleteVersions": "artifactregistry.versions.delete",
		},
	}, "google.devtools.artifactregistry.v1.ArtifactRegistry")

	// Firestore and Datastore indexes are schemas as far as IAM goes.
	group(&api{prefix: "datastore", over: map[string]string{
		"CreateIndex": "datastore.schemas.create", "DeleteIndex": "datastore.schemas.delete", "GetIndex": "datastore.schemas.get",
		"ListIndexes": "datastore.schemas.list", "GetField": "datastore.schemas.get", "ListFields": "datastore.schemas.list",
		"UpdateField": "datastore.schemas.update", "BulkDeleteDocuments": "datastore.databases.bulkDelete",
		"ExportDocuments": "datastore.databases.export", "ImportDocuments": "datastore.databases.import",
		"ExportEntities": "datastore.databases.export", "ImportEntities": "datastore.databases.import",
		"RestoreDatabase": "datastore.backups.restoreDatabase",
		"CreateUserCreds": "datastore.userCreds.create", "GetUserCreds": "datastore.userCreds.get", "DeleteUserCreds": "datastore.userCreds.delete",
		"EnableUserCreds": "datastore.userCreds.update", "DisableUserCreds": "datastore.userCreds.update", "ResetUserPassword": "datastore.userCreds.update",
	}}, "google.firestore.admin.v1.FirestoreAdmin", "google.datastore.admin.v1.DatastoreAdmin")

	group(&api{
		prefix: "bigtable", collections: []string{"instances", "tables", "authorizedViews", "backups"},
		iam: map[string]string{"instances": "bigtable.instances", "tables": "bigtable.tables", "authorizedViews": "bigtable.authorizedViews", "backups": "bigtable.backups"},
		over: map[string]string{
			"PartialUpdateCluster": "bigtable.clusters.update", "PartialUpdateInstance": "bigtable.instances.update",
			"CheckConsistency": "bigtable.tables.checkConsistency", "GenerateConsistencyToken": "bigtable.tables.generateConsistencyToken",
			"CopyBackup": "bigtable.backups.create", "CreateTableFromSnapshot": "bigtable.tables.create", "RestoreTable": "bigtable.backups.restore",
			"GetSnapshot": "bigtable.tables.get", "ListSnapshots": "bigtable.tables.list", "DeleteSnapshot": "bigtable.tables.delete",
			"SnapshotTable": "bigtable.tables.update", "DropRowRange": "bigtable.tables.update", "ModifyColumnFamilies": "bigtable.tables.update",
		},
	}, "google.bigtable.admin.v2.BigtableInstanceAdmin", "google.bigtable.admin.v2.BigtableTableAdmin")

	// The data plane (dataplane.go) names most of its methods' permissions;
	// these need only a caller.
	group(&api{prefix: "bigtable", over: map[string]string{
		"PingAndWarm": "bigtable.instances.ping", "ExecuteQuery": "bigtable.instances.executeQuery", "PrepareQuery": "bigtable.instances.executeQuery",
		"GetClientConfiguration": callerOnly, "OpenTable": callerOnly, "OpenAuthorizedView": callerOnly, "OpenMaterializedView": callerOnly,
	}}, BigtableService)
	group(&api{prefix: "spanner", over: map[string]string{"FetchCacheUpdate": callerOnly}}, SpannerService)
	group(&api{prefix: "datastore"}, FirestoreService, DatastoreService)

	group(&api{
		prefix: "spanner", collections: []string{"instances", "databases", "backups"},
		iam: map[string]string{"instances": "spanner.instances", "databases": "spanner.databases", "backups": "spanner.backups"},
		over: map[string]string{
			"AddSplitPoints": "spanner.databases.addSplitPoints", "GetDatabaseDdl": "spanner.databases.getDdl", "UpdateDatabaseDdl": "spanner.databases.updateDdl",
			"RestoreDatabase": "spanner.backups.restoreDatabase", "InternalUpdateGraphOperation": callerOnly, "MoveInstance": "spanner.instances.update",
		},
	}, "google.spanner.admin.database.v1.DatabaseAdmin", "google.spanner.admin.instance.v1.InstanceAdmin")

	return m
}()

// computeAPI is the permissions of every google.cloud.compute.v1 service.
// Its over maps a method name to the action it needs on the service's
// collection (a word), or to a whole permission (with dots), or "Service.Method"
// to either.
var computeAPI = &api{prefix: "compute", compute: true, over: func() map[string]string {
	m := map[string]string{
		"BulkInsert": "create", "BulkSetLabels": "setLabels", "Move": "create", "SetEdgeSecurityPolicy": "setSecurityPolicy",
		"RegionNetworkFirewallPolicies.GetEffectiveFirewalls": "compute.networks.getEffectiveFirewalls", "VpnGateways.GetStatus": "get", "Interconnects.GetDiagnostics": "get", "SwitchToCustomMode": "switchToCustomMode",
		"GetHealth": "get", "GetEffectiveSecurityPolicies": "get", "Wait": "get", "ListUsable": "list",
		"ListErrors": "list", "ListManagedInstances": "list", "ListPerInstanceConfigs": "list", "ListInstances": "list",
		"ListNetworkEndpoints": "list", "ListNamedSets": "list", "ReportHostAsFaulty": "update",
		"RequestRemovePeering": "removePeering", "CancelRequestRemovePeering": "removePeering",
		"GetNamedSet": "get", "GetNatIpInfo": "get", "GetNatMappingInfo": "get", "GetRouterStatus": "get", "Preview": "get",
		"DeleteNamedSet": "update", "PatchNamedSet": "update", "UpdateNamedSet": "update", "PatchRoutePolicy": "update",
		// Cloud Armor rule edits, target pool backups and TCP proxy settings
		// update the resource (Google has no per-rule or per-setter permission).
		"SecurityPolicies.AddRule": "update", "SecurityPolicies.PatchRule": "update", "SecurityPolicies.RemoveRule": "update",
		"SecurityPolicies.GetRule": "get", "SecurityPolicies.ListPreconfiguredExpressionSets": "list",
		"RegionSecurityPolicies.AddRule": "update", "RegionSecurityPolicies.PatchRule": "update", "RegionSecurityPolicies.RemoveRule": "update",
		"RegionSecurityPolicies.GetRule": "get", "RegionSecurityPolicies.SetLabels": "update",
		"TargetPools.SetBackup": "update", "TargetTcpProxies.SetBackendService": "update", "TargetTcpProxies.SetProxyHeader": "update",
		"Projects.DisableXpnHost": "compute.organizations.disableXpnHost", "Projects.EnableXpnHost": "compute.organizations.enableXpnHost",
		"Projects.DisableXpnResource": "compute.organizations.disableXpnResource", "Projects.EnableXpnResource": "compute.organizations.enableXpnResource",
		"Projects.GetXpnHost": "get", "Projects.GetXpnResources": "get", "Projects.ListXpnHosts": "get",
		"Projects.MoveDisk": "compute.disks.create", "Projects.MoveInstance": "compute.instances.create",
	}
	for _, service := range []string{"FirewallPolicies", "NetworkFirewallPolicies", "RegionNetworkFirewallPolicies"} {
		for _, method := range []string{"AddAssociation", "RemoveAssociation", "PatchAssociation", "AddRule", "PatchRule", "RemoveRule", "AddPacketMirroringRule", "PatchPacketMirroringRule", "RemovePacketMirroringRule"} {
			m[service+"."+method] = "update"
		}
		for _, method := range []string{"GetRule", "GetAssociation", "ListAssociations", "GetPacketMirroringRule"} {
			m[service+"."+method] = "get"
		}
	}
	// Managing the instances of a group is updating the group.
	for _, name := range []string{"AbandonInstances", "ApplyUpdatesToInstances", "CreateInstances", "DeleteInstances", "DeletePerInstanceConfigs",
		"PatchPerInstanceConfigs", "RecreateInstances", "Resize", "ResumeInstances", "SetInstanceTemplate", "SetTargetPools", "StartInstances",
		"StopInstances", "SuspendInstances", "UpdatePerInstanceConfigs", "AddInstances", "RemoveInstances", "SetNamedPorts"} {
		m["InstanceGroupManagers."+name], m["RegionInstanceGroupManagers."+name] = "update", "update"
		if name == "AddInstances" || name == "RemoveInstances" || name == "SetNamedPorts" {
			m["InstanceGroups."+name], m["RegionInstanceGroups."+name] = "update", "update"
		}
	}
	// Disks resize in place; the generic Resize is the group's.
	m["Disks.Resize"], m["RegionDisks.Resize"] = "resize", "resize"
	return m
}()}

const computePrefix = "google.cloud.compute.v1."

func apiFor(service string) *api {
	if a, ok := apis[service]; ok {
		return a
	}
	if strings.HasPrefix(service, computePrefix) {
		return computeAPI
	}
	return nil
}

// derivedMethod is the Method for a method of a service in apis.
func derivedMethod(fullMethod string) (Method, bool) {
	service, name, found := splitMethod(fullMethod)
	if !found {
		return Method{}, false
	}
	a := apiFor(service)
	if a == nil {
		return Method{}, false
	}
	if isIAMMethod(name) && !a.compute {
		if name == "TestIamPermissions" || len(a.iam) == 0 {
			return Method{}, false
		}
		by := map[string]string{}
		for collection, prefix := range a.iam {
			by[collection] = prefix + "." + lowerFirst(name)
		}
		return Method{Collections: a.collections, ByCollection: by}, true
	}
	if name == "TestIamPermissions" {
		return Method{}, false
	}
	perm, ok := a.derive(service, name)
	if !ok {
		return Method{}, false
	}
	return Method{Perm: perm, Collections: a.collections, compute: a.compute}, true
}

// lookup returns what a method needs: the hand-written table first (the
// services that were guarded first), then the data planes, then the derived
// permissions. ok is false for a method that needs a caller and no
// permission.
func lookup(fullMethod string) (Method, bool) {
	if m, ok := methods[fullMethod]; ok {
		return m, true
	}
	if m, ok := dataMethods[fullMethod]; ok {
		return m, true
	}
	return derivedMethod(fullMethod)
}

// bigqueryPolicyAction maps BigQuery's hand-written row policy REST routes.
func bigqueryPolicyAction(method string, rest []string) string {
	if len(rest) == 0 {
		switch method {
		case http.MethodGet:
			return "list"
		case http.MethodPost:
			return "create"
		}
	}
	if len(rest) == 1 {
		if strings.HasSuffix(rest[0], ":getIamPolicy") && method == http.MethodPost {
			return "getIamPolicy"
		}
		switch method {
		case http.MethodGet:
			return "get"
		case http.MethodPut:
			return "update"
		case http.MethodDelete:
			return "delete"
		}
	}
	return ""
}
