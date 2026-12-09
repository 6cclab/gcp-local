package iamcheck_test

// The derived permissions (derive.go) checked against Google's role
// reference: every method the enabled services serve either maps to a
// permission some predefined role has, or is marked as needing a caller only.

import (
	"slices"
	"strings"
	"testing"

	_ "cloud.google.com/go/cloudtasks/apiv2beta3/cloudtaskspb"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/6cclab/stackyard/pkg/gcp/alloydb"
	"github.com/6cclab/stackyard/pkg/gcp/artifactregistry"
	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
	"github.com/6cclab/stackyard/pkg/gcp/bigtable"
	"github.com/6cclab/stackyard/pkg/gcp/compute"
	"github.com/6cclab/stackyard/pkg/gcp/dataproc"
	"github.com/6cclab/stackyard/pkg/gcp/datastore"
	"github.com/6cclab/stackyard/pkg/gcp/eventarc"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/functions"
	"github.com/6cclab/stackyard/pkg/gcp/gke"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/monitoring"
	"github.com/6cclab/stackyard/pkg/gcp/redis"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/gcp/run"
	"github.com/6cclab/stackyard/pkg/gcp/scheduler"
	"github.com/6cclab/stackyard/pkg/gcp/serviceusage"
	"github.com/6cclab/stackyard/pkg/gcp/spanner"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
	"github.com/6cclab/stackyard/pkg/gcp/workflows"
)

// openServices builds the handler of every service whose methods the guard
// derives permissions for, so rest.Served lists what each registers.
func openServices(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	bq, err := bigquery.Open(dir, bigquery.Options{})
	check(err)
	t.Cleanup(func() { bq.Close() })

	rs, err := run.Open(dir, run.Options{})
	check(err)
	t.Cleanup(func() { rs.Close() })
	_, err = rs.Handler()
	check(err)

	fns, err := functions.Open(dir, functions.Options{})
	check(err)
	t.Cleanup(func() { fns.Close() })
	_, err = fns.Handler()
	check(err)

	sch, err := scheduler.Open(dir, scheduler.Options{})
	check(err)
	t.Cleanup(func() { sch.Close() })
	_, err = sch.Handler()
	check(err)

	wf, err := workflows.Open(dir, workflows.Options{})
	check(err)
	t.Cleanup(func() { wf.Close() })
	_, err = wf.Handler()
	check(err)

	ea, err := eventarc.Open(dir, eventarc.Options{})
	check(err)
	t.Cleanup(func() { ea.Close() })
	_, err = ea.Handler()
	check(err)

	lg, err := logging.Open(dir, logging.Options{})
	check(err)
	t.Cleanup(func() { lg.Close() })
	_, err = lg.Handler()
	check(err)

	mon, err := monitoring.Open(dir, monitoring.Options{})
	check(err)
	t.Cleanup(func() { mon.Close() })
	_, err = mon.Handler()
	check(err)

	ar, err := artifactregistry.Open(dir, nil)
	check(err)
	t.Cleanup(func() { ar.Close() })
	_, err = ar.Handler()
	check(err)

	rd, err := redis.Open(dir, redis.Options{})
	check(err)
	t.Cleanup(func() { rd.Close() })
	_, err = rd.Handler()
	check(err)

	store, err := storage.Open(dir, nil)
	check(err)
	t.Cleanup(func() { store.Close() })
	store.Handler()

	adb, err := alloydb.Open(dir, alloydb.Options{})
	check(err)
	t.Cleanup(func() { adb.Close() })
	_, err = adb.Handler()
	check(err)

	dp := dataproc.Open(dir, dataproc.Options{})
	t.Cleanup(func() { dp.Close() })
	_, err = dp.Handler()
	check(err)

	gk, err := gke.Open(dir, nil, 3, nil)
	check(err)
	_, err = gk.Handler()
	check(err)

	cs, err := compute.Open(dir, compute.Options{})
	check(err)
	t.Cleanup(func() { cs.Close() })
	_, err = cs.Handler()
	check(err)

	fs, err := firestore.Open(dir, firestore.Options{})
	check(err)
	t.Cleanup(func() { fs.Close() })
	_, err = fs.Handler()
	check(err)

	ds, err := datastore.Open(dir, datastore.Options{})
	check(err)
	t.Cleanup(func() { ds.Close() })
	_, err = ds.Handler()
	check(err)

	bt, err := bigtable.Open(dir, bigtable.Options{})
	check(err)
	t.Cleanup(func() { bt.Close() })
	_, err = bt.Handler()
	check(err)

	sp, err := spanner.Open(dir, spanner.Options{})
	check(err)
	t.Cleanup(func() { sp.Close() })
	_, err = sp.Handler()
	check(err)
	usage := serviceusage.Open(t.TempDir())
	t.Cleanup(func() { usage.Close() })
	_, err = usage.Handler()
	check(err)

}

// serviceMethods lists the full names of a service's methods from its proto.
func serviceMethods(t *testing.T, service string) []string {
	t.Helper()
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service))
	if err != nil {
		t.Fatalf("%s: %v", service, err)
	}
	sd := d.(protoreflect.ServiceDescriptor)
	var out []string
	for i := 0; i < sd.Methods().Len(); i++ {
		out = append(out, string(sd.Methods().Get(i).FullName()))
	}
	return out
}

func TestDerivedPermissionsAreInTheCatalog(t *testing.T) {
	openServices(t)
	served := rest.Served()

	var methods []string
	for _, service := range iamcheck.APIServices() {
		var registered []string
		for _, m := range served {
			if strings.HasPrefix(m, service+".") {
				registered = append(registered, m)
			}
		}
		if len(registered) > 0 {
			methods = append(methods, registered...)
			continue
		}
		// A service the emulators or a proxy serve over gRPC only: every method.
		methods = append(methods, serviceMethods(t, service)...)
	}
	// Compute has too many services to list: those the emulator registers.
	for _, m := range served {
		if iamcheck.IsComputeMethod(m) {
			methods = append(methods, m)
		}
	}
	slices.Sort(methods)
	methods = slices.Compact(methods)
	if len(methods) < 500 {
		t.Fatalf("only %d methods found; the services didn't register", len(methods))
	}

	var uncovered, missing []string
	for _, m := range methods {
		perms, covered := iamcheck.MethodPermissions(m)
		if !covered {
			uncovered = append(uncovered, m)
		}
		for _, p := range perms {
			if !iamcheck.InCatalog(p) {
				missing = append(missing, m+" -> "+p)
			}
		}
	}
	if len(uncovered) > 0 {
		t.Errorf("methods with no permission derived (give them an override, or mark them as needing a caller only):\n  %s", strings.Join(uncovered, "\n  "))
	}
	if len(missing) > 0 {
		t.Errorf("derived permissions that aren't in Google's role reference (give the method an override):\n  %s", strings.Join(missing, "\n  "))
	}
}

// An actAs path that names a field the request doesn't have would check
// nothing: every path is walked through the request's proto.
func TestActAsPathsExist(t *testing.T) {
	openServices(t)
	for full, paths := range iamcheck.ActAsPaths() {
		cut := strings.LastIndex(full, ".")
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(full[:cut]))
		if err != nil {
			t.Errorf("%s: %v", full, err)
			continue
		}
		md := d.(protoreflect.ServiceDescriptor).Methods().ByName(protoreflect.Name(full[cut+1:]))
		if md == nil {
			t.Errorf("%s: no such method", full)
			continue
		}
		for _, path := range paths {
			cur := md.Input()
			segs := strings.Split(path, ".")
			for i, seg := range segs {
				fd := cur.Fields().ByName(protoreflect.Name(strings.TrimSuffix(seg, "[]")))
				if fd == nil {
					t.Errorf("%s: %s has no field %q (path %s)", full, cur.FullName(), seg, path)
					break
				}
				if i == len(segs)-1 {
					if fd.Kind() != protoreflect.StringKind {
						t.Errorf("%s: %s is not a string", full, path)
					}
				} else if fd.Message() == nil {
					t.Errorf("%s: %s is not a message (path %s)", full, seg, path)
					break
				} else {
					cur = fd.Message()
				}
			}
		}
	}
}

// Every served method is either guarded or one of the few deliberately left out.
func TestEveryServedMethodIsCovered(t *testing.T) {
	openServices(t)
	var uncovered []string
	for _, m := range rest.Served() {
		service, _, _ := strings.Cut(strings.TrimPrefix(m, "google."), ".")
		_ = service
		if strings.HasPrefix(m, "google.longrunning.Operations.") || strings.HasPrefix(m, "google.iam.v1.IAMPolicy.") {
			continue // any known caller; the policy methods follow the service guarded with WrapAPI
		}
		if _, covered := iamcheck.MethodPermissions(m); !covered {
			uncovered = append(uncovered, m)
		}
	}
	if len(uncovered) > 0 {
		t.Errorf("served methods the guard doesn't cover:\n  %s", strings.Join(uncovered, "\n  "))
	}
}
