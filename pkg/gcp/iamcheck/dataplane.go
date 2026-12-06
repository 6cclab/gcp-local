package iamcheck

import (
	"cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"cloud.google.com/go/datastore/apiv1/datastorepb"
	"cloud.google.com/go/firestore/apiv1/firestorepb"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/proto"
)

// The data planes of the emulators gcp-local fronts: documents and
// entities (Firestore, Datastore), sessions and queries (Spanner), rows
// (Bigtable). Their admin APIs are derived like any other (apis.go); these
// methods are named for what they read and write, so their permissions are
// listed. The calls reach the emulator through gcp-local's proxy, which
// checks them here before passing them on.

// Service names, for the REST routes of the proxies (WrapRoutes) and tests.
const (
	FirestoreService = "google.firestore.v1.Firestore"
	DatastoreService = "google.datastore.v1.Datastore"
	SpannerService   = "google.spanner.v1.Spanner"
	BigtableService  = "google.bigtable.v2.Bigtable"
)

// DataPlaneServices are the data services the guard maps by hand.
var DataPlaneServices = []string{FirestoreService, DatastoreService, SpannerService, BigtableService}

var dataMethods = func() map[string]Method {
	m := map[string]Method{}
	// collections are the resources whose own policies count, besides the
	// project's: a database's, a table's.
	var collections []string
	add := func(service string, perms map[string]string) {
		for name, perm := range perms {
			m[service+"."+name] = Method{Perm: perm, Collections: collections}
		}
	}
	dynamic := func(service, name string, f func(proto.Message) []string, possible ...string) {
		m[service+"."+name] = Method{Dynamic: f, Possible: possible, Collections: collections}
	}
	entities := []string{"datastore.entities.create", "datastore.entities.update", "datastore.entities.delete"}

	// Firestore documents are Datastore entities as far as IAM goes.
	add(FirestoreService, map[string]string{
		"GetDocument": "datastore.entities.get", "BatchGetDocuments": "datastore.entities.get", "Listen": "datastore.entities.get",
		"ListDocuments": "datastore.entities.list", "RunQuery": "datastore.entities.list", "RunAggregationQuery": "datastore.entities.list",
		"PartitionQuery": "datastore.entities.list", "ListCollectionIds": "datastore.entities.list", "ExecutePipeline": "datastore.entities.list",
		"CreateDocument": "datastore.entities.create", "UpdateDocument": "datastore.entities.update", "DeleteDocument": "datastore.entities.delete",
		"BeginTransaction": "datastore.databases.get", "Rollback": "datastore.databases.get",
	})
	for _, name := range []string{"Commit", "BatchWrite", "Write"} {
		dynamic(FirestoreService, name, func(in proto.Message) []string {
			var writes []*firestorepb.Write
			switch r := in.(type) {
			case *firestorepb.CommitRequest:
				writes = r.GetWrites()
			case *firestorepb.BatchWriteRequest:
				writes = r.GetWrites()
			case *firestorepb.WriteRequest:
				writes = r.GetWrites()
			}
			return firestoreWritePerms(writes)
		}, entities...)
	}

	add(DatastoreService, map[string]string{
		"Lookup": "datastore.entities.get", "RunQuery": "datastore.entities.list", "RunAggregationQuery": "datastore.entities.list",
		"BeginTransaction": "datastore.databases.get", "Rollback": "datastore.databases.get",
		"AllocateIds": "datastore.entities.allocateIds", "ReserveIds": "datastore.entities.allocateIds",
	})
	dynamic(DatastoreService, "Commit", func(in proto.Message) []string {
		r, _ := in.(*datastorepb.CommitRequest)
		perms := map[string]bool{}
		for _, mut := range r.GetMutations() {
			switch mut.GetOperation().(type) {
			case *datastorepb.Mutation_Insert:
				perms["datastore.entities.create"] = true
			case *datastorepb.Mutation_Update:
				perms["datastore.entities.update"] = true
			case *datastorepb.Mutation_Upsert:
				perms["datastore.entities.create"], perms["datastore.entities.update"] = true, true
			case *datastorepb.Mutation_Delete:
				perms["datastore.entities.delete"] = true
			}
		}
		return keys(perms, "datastore.entities.update")
	}, entities...)

	collections = []string{"instances", "databases"}
	// Spanner: a session is the database's; running a statement or reading
	// is select or read, writing is write. A read-only transaction needs
	// less than a read-write one.
	add(SpannerService, map[string]string{
		"CreateSession": "spanner.sessions.create", "BatchCreateSessions": "spanner.sessions.create",
		"GetSession": "spanner.sessions.get", "ListSessions": "spanner.sessions.list", "DeleteSession": "spanner.sessions.delete",
		"ExecuteSql": "spanner.databases.select", "ExecuteStreamingSql": "spanner.databases.select",
		"PartitionQuery": "spanner.databases.select", "PartitionRead": "spanner.databases.select",
		"Read": "spanner.databases.read", "StreamingRead": "spanner.databases.read",
		"ExecuteBatchDml": "spanner.databases.write", "Commit": "spanner.databases.write", "BatchWrite": "spanner.databases.write",
		"Rollback": "spanner.databases.beginOrRollbackReadWriteTransaction",
	})
	dynamic(SpannerService, "BeginTransaction", func(in proto.Message) []string {
		if r, _ := in.(*spannerpb.BeginTransactionRequest); r.GetOptions().GetReadOnly() != nil {
			return []string{"spanner.databases.beginReadOnlyTransaction"}
		}
		return []string{"spanner.databases.beginOrRollbackReadWriteTransaction"}
	}, "spanner.databases.beginReadOnlyTransaction", "spanner.databases.beginOrRollbackReadWriteTransaction")

	collections = []string{"instances", "tables", "authorizedViews"}
	add(BigtableService, map[string]string{
		"ReadChangeStream": "bigtable.tables.readRows", "GenerateInitialChangeStreamPartitions": "bigtable.tables.readRows",
	})
	for method, action := range map[string]string{
		"ReadRows": "readRows", "SampleRowKeys": "sampleRowKeys", "MutateRow": "mutateRows", "MutateRows": "mutateRows",
		"CheckAndMutateRow": "mutateRows", "ReadModifyWriteRow": "mutateRows",
	} {
		tablePerm := "bigtable.tables." + action
		viewPerm := "bigtable.authorizedViews." + action
		dynamic(BigtableService, method, func(in proto.Message) []string {
			if r, ok := in.(interface{ GetAuthorizedViewName() string }); ok && r.GetAuthorizedViewName() != "" {
				return []string{viewPerm}
			}
			return []string{tablePerm}
		}, tablePerm, viewPerm)
	}
	return m
}()

// firestoreWritePerms is what a batch of writes needs: update for a write or
// transform, create for one that must create the document, delete for a delete.
func firestoreWritePerms(writes []*firestorepb.Write) []string {
	perms := map[string]bool{}
	for _, w := range writes {
		switch w.GetOperation().(type) {
		case *firestorepb.Write_Delete:
			perms["datastore.entities.delete"] = true
		case *firestorepb.Write_Update:
			if exists, ok := w.GetCurrentDocument().GetConditionType().(*firestorepb.Precondition_Exists); ok && !exists.Exists {
				perms["datastore.entities.create"] = true
			} else {
				perms["datastore.entities.update"] = true
			}
		default:
			perms["datastore.entities.update"] = true
		}
	}
	return keys(perms, "datastore.entities.update")
}

// keys lists the set, sorted; with an empty set, it lists fallback.
func keys(set map[string]bool, fallback string) []string {
	if len(set) == 0 {
		return []string{fallback}
	}
	var out []string
	for _, p := range []string{"datastore.entities.create", "datastore.entities.update", "datastore.entities.delete"} {
		if set[p] {
			out = append(out, p)
		}
	}
	return out
}

var (
	_ = bigtablepb.File_google_bigtable_v2_bigtable_proto
	_ = firestorepb.File_google_firestore_v1_firestore_proto
	_ = datastorepb.File_google_datastore_v1_datastore_proto
	_ = spannerpb.File_google_spanner_v1_spanner_proto
)
