package bigtable

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"google.golang.org/grpc/metadata"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func TestRowsFileRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	w := newRowsWriter(&buf)
	w.Table("events")
	w.Row([]byte("user#1"), []cell{
		{Family: "cf1", Qualifier: []byte("name"), Timestamp: 1_700_000_002_000_000, Value: []byte("new")},
		{Family: "cf1", Qualifier: []byte("name"), Timestamp: 1_700_000_001_000_000, Value: []byte("old")},
		{Family: "cf2", Qualifier: []byte{0, 255, ':'}, Timestamp: 1_700_000_000_000_000, Value: nil},
	})
	w.Table("empty")
	w.Table("later")
	w.Row([]byte{0xff, 0}, []cell{{Family: "f", Qualifier: nil, Timestamp: 1000, Value: []byte{}}})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	type got struct {
		table string
		key   string
		cells []cell
	}
	var out []got
	table := ""
	err := readRows(&buf, func(id string) error { table = id; out = append(out, got{table: id}); return nil },
		func(k []byte, c []cell) error { out = append(out, got{table, string(k), c}); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 5 || out[0].table != "events" || out[1].key != "user#1" || len(out[1].cells) != 3 || out[2].table != "empty" || out[4].key != "\xff\x00" {
		t.Fatalf("read back: %+v", out)
	}
	if c := out[1].cells; c[0].Timestamp != 1_700_000_002_000_000 || string(c[1].Value) != "old" || !bytes.Equal(c[2].Qualifier, []byte{0, 255, ':'}) {
		t.Errorf("cells: %+v", c)
	}
}

func TestReadRowsRejectsDamagedFiles(t *testing.T) {
	for name, in := range map[string]string{
		"row before a table": `{"k":"YQ==","c":[]}` + "\n",
		"row without a key":  `{"table":"t"}` + "\n" + `{"c":[{"f":"a"}]}` + "\n",
		"not JSON":           "garbage\n",
	} {
		err := readRows(strings.NewReader(in), func(string) error { return nil }, func([]byte, []cell) error { return nil })
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestWrittenInstance(t *testing.T) {
	const inst = "projects/p/instances/orders-db"
	prefix := metadata.Pairs("google-cloud-resource-prefix", inst)
	params := metadata.Pairs("x-goog-request-params", "table_name=projects%2Fp%2Finstances%2Forders-db%2Ftables%2Fevents&app_profile_id=")
	for _, c := range []struct {
		name   string
		method string
		md     metadata.MD
		table  string
		inst   string
		write  bool
	}{
		{"MutateRow", "/google.bigtable.v2.Bigtable/MutateRow", prefix, "", inst, true},
		{"MutateRows", "/google.bigtable.v2.Bigtable/MutateRows", prefix, "", inst, true},
		{"CheckAndMutateRow", "/google.bigtable.v2.Bigtable/CheckAndMutateRow", prefix, "", inst, true},
		{"ReadModifyWriteRow", "/google.bigtable.v2.Bigtable/ReadModifyWriteRow", prefix, "", inst, true},
		{"instance from the request params", "/google.bigtable.v2.Bigtable/MutateRow", params, "", inst, true},
		{"a write that names no instance", "/google.bigtable.v2.Bigtable/MutateRow", nil, "", "", true},
		{"ReadRows", "/google.bigtable.v2.Bigtable/ReadRows", prefix, "", "", false},
		{"SampleRowKeys", "/google.bigtable.v2.Bigtable/SampleRowKeys", prefix, "", "", false},
		{"a table call that changes a table", "/google.bigtable.admin.v2.BigtableTableAdmin/DropRowRange", nil, inst + "/tables/events", inst, true},
		{"a table call that changes none", "/google.bigtable.admin.v2.BigtableTableAdmin/ListTables", prefix, "", "", false},
	} {
		inst, write := writtenInstance(c.method, c.md, c.table)
		if inst != c.inst || write != c.write {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.name, inst, write, c.inst, c.write)
		}
	}
}

func TestRowsPath(t *testing.T) {
	s := &Service{stateDir: "/state"}
	if p, ok := s.rowsPath("projects/my-project/instances/orders-db"); !ok || p != "/state/projects/my-project/bigtable/orders-db.rows" {
		t.Errorf("path %q %v", p, ok)
	}
	for _, bad := range []string{"", "projects/my-project", "projects/my-project/instances/..", "projects/my-project/instances/a/tables/t"} {
		if p, ok := s.rowsPath(bad); ok {
			t.Errorf("%q gave %q", bad, p)
		}
	}
}

// ---- With the fake emulator ----

const instance = "projects/" + project + "/instances/rows-db1"

// saved reads an instance's rows file: table, then row key, then cells.
func (e *env) saved() map[string]map[string][]cell {
	e.t.Helper()
	path, _ := e.svc.rowsPath(instance)
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	out := map[string]map[string][]cell{}
	table := ""
	err = readRows(f, func(id string) error { table = id; out[id] = map[string][]cell{}; return nil },
		func(k []byte, c []cell) error { out[table][string(k)] = c; return nil })
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *env) set(tbl *bigtable.Table, key, value string) {
	e.t.Helper()
	m := bigtable.NewMutation()
	m.Set("cf1", "name", bigtable.Now(), []byte(value))
	if err := tbl.Apply(context.Background(), key, m); err != nil {
		e.t.Fatal(err)
	}
}

// rowsEnv is an instance with a table "events" (cf1 keeps 3 versions, cf2
// is a counter family) and a client of it.
func rowsEnv(t *testing.T, dir string) (*env, *bigtable.Table, *bigtable.AdminClient) {
	t.Helper()
	ctx := context.Background()
	e := start(t, dir)
	e.createInstance("rows-db1", 1)
	ta := e.tableAdmin("rows-db1")
	if err := ta.CreateTableFromConf(ctx, &bigtable.TableConf{TableID: "events", Families: map[string]bigtable.GCPolicy{
		"cf1": bigtable.MaxVersionsPolicy(3), "cf2": bigtable.MaxVersionsPolicy(1)}}); err != nil {
		t.Fatal(err)
	}
	client, err := bigtable.NewClient(ctx, project, "rows-db1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return e, client.Open("events"), ta
}

func TestRowsAreSavedAfterTheDelay(t *testing.T) {
	e, tbl, _ := rowsEnv(t, t.TempDir())
	ctx := context.Background()

	e.set(tbl, "user#1", "ada")
	e.saveDue() // nothing is due yet
	if e.saved() != nil {
		t.Fatal("rows saved before the delay")
	}
	e.step(4 * time.Second)
	e.set(tbl, "user#2", "grace") // a later write doesn't move the first one's deadline
	e.saveDue()
	if e.saved() != nil {
		t.Fatal("rows saved 4s into a 5s delay")
	}
	e.step(2 * time.Second)
	e.saveDue()
	if rows := e.saved()["events"]; len(rows) != 2 {
		t.Fatalf("saved after the delay: %v", rows)
	}

	// Reads aren't writes.
	if err := tbl.ReadRows(ctx, bigtable.InfiniteRange(""), func(bigtable.Row) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if e.svc.dirty.Pending() {
		t.Error("a read left rows to save")
	}
}

// saveDue saves what is due, as the service's loop does each second.
func (e *env) saveDue() { e.svc.saveRows(context.Background(), false) }

func TestEveryWriteCallIsNoticed(t *testing.T) {
	e, tbl, ta := rowsEnv(t, t.TempDir())
	ctx := context.Background()
	e.set(tbl, "user#1", "ada")
	e.set(tbl, "user#2", "grace")
	e.svc.saveRows(ctx, true)
	if len(e.saved()["events"]) != 2 {
		t.Fatalf("saved: %v", e.saved())
	}

	for _, c := range []struct {
		name string
		do   func() error
		want func(rows map[string][]cell) bool
	}{
		{"MutateRow", func() error { e.set(tbl, "user#3", "linus"); return nil }, func(r map[string][]cell) bool { return len(r["user#3"]) == 1 }},
		{"MutateRows", func() error {
			m := bigtable.NewMutation()
			m.Set("cf1", "name", bigtable.Now(), []byte("bulk"))
			_, err := tbl.ApplyBulk(ctx, []string{"user#4", "user#5"}, []*bigtable.Mutation{m, m})
			return err
		}, func(r map[string][]cell) bool { return len(r["user#4"]) == 1 && len(r["user#5"]) == 1 }},
		{"CheckAndMutateRow", func() error {
			var matched bool
			yes := bigtable.NewMutation()
			yes.Set("cf1", "name", bigtable.Now(), []byte("matched"))
			cond := bigtable.NewCondMutation(bigtable.ColumnFilter("name"), yes, nil)
			return tbl.Apply(ctx, "user#1", cond, bigtable.GetCondMutationResult(&matched))
		}, func(r map[string][]cell) bool { return len(r["user#1"]) == 2 }},
		{"ReadModifyWriteRow", func() error {
			rmw := bigtable.NewReadModifyWrite()
			rmw.AppendValue("cf1", "name", []byte("!"))
			_, err := tbl.ApplyReadModifyWrite(ctx, "user#2", rmw)
			return err
		}, func(r map[string][]cell) bool { return len(r["user#2"]) == 2 }},
		{"DropRowRange", func() error { return ta.DropRowRange(ctx, "events", "user#3") }, func(r map[string][]cell) bool { _, ok := r["user#3"]; return !ok }},
		{"dropping a column family", func() error { return ta.DeleteColumnFamily(ctx, "events", "cf2") }, func(r map[string][]cell) bool { return true }},
		{"DeleteTable", func() error { return ta.DeleteTable(ctx, "events") }, func(r map[string][]cell) bool { return r == nil }},
	} {
		if err := c.do(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !e.svc.dirty.Pending() {
			t.Errorf("%s: no rows left to save", c.name)
		}
		e.svc.saveRows(ctx, true)
		if !c.want(e.saved()["events"]) {
			t.Errorf("%s: saved rows are %v", c.name, e.saved())
		}
	}
	if _, ok := e.saved()["events"]; ok {
		t.Errorf("a deleted table's rows are still saved")
	}
}

func TestRowsComeBackWithEveryVersion(t *testing.T) {
	dir := t.TempDir()
	e, tbl, _ := rowsEnv(t, dir)
	ctx := context.Background()
	base := bigtable.Time(time.Unix(1_700_000_000, 0))
	for i, v := range []string{"v1", "v2", "v3"} {
		m := bigtable.NewMutation()
		m.Set("cf1", "name", base+bigtable.Timestamp(i)*1000, []byte(v)) // a millisecond apart
		m.Set("cf2", "n\x00\xff", base, []byte{byte(i)})
		if err := tbl.Apply(ctx, "k\x00\xff", m); err != nil {
			t.Fatal(err)
		}
	}
	other := bigtable.NewMutation()
	other.Set("cf1", "name", base, []byte("other"))
	if err := tbl.Apply(ctx, "user#2", other); err != nil {
		t.Fatal(err)
	}
	before, _ := tbl.ReadRow(ctx, "k\x00\xff")

	e.stop() // saves on the way out
	e, tbl, _ = rowsRestart(t, dir)
	after, err := tbl.ReadRow(ctx, "k\x00\xff")
	if err != nil || !reflect.DeepEqual(before, after) || len(after["cf1"]) != 3 || after["cf1"][0].Timestamp != base+2000 {
		t.Errorf("row after a restart:\n got %v\nwant %v (%v)", after, before, err)
	}
	if row, err := tbl.ReadRow(ctx, "user#2"); err != nil || string(row["cf1"][0].Value) != "other" {
		t.Errorf("other row: %v %v", row, err)
	}
	// Loading isn't a write: nothing waits to be saved.
	if e.svc.dirty.Pending() {
		t.Error("the load marked the instance as written")
	}
}

// rowsRestart starts the service again on the state of an earlier one.
func rowsRestart(t *testing.T, dir string) (*env, *bigtable.Table, *bigtable.AdminClient) {
	t.Helper()
	e := start(t, dir)
	client, err := bigtable.NewClient(context.Background(), project, "rows-db1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return e, client.Open("events"), e.tableAdmin("rows-db1")
}

func TestStoppingSavesWhatIsWaiting(t *testing.T) {
	dir := t.TempDir()
	e, tbl, _ := rowsEnv(t, dir)
	e.set(tbl, "user#1", "ada")
	e.stop() // no time passed: the delay hasn't run out
	e, tbl, _ = rowsRestart(t, dir)
	if row, err := tbl.ReadRow(context.Background(), "user#1"); err != nil || len(row["cf1"]) != 1 {
		t.Errorf("row after a restart: %v %v", row, err)
	}
}

func TestRowsOfADroppedTableDoNotComeBack(t *testing.T) {
	dir := t.TempDir()
	e, tbl, ta := rowsEnv(t, dir)
	ctx := context.Background()
	e.set(tbl, "user#1", "ada")
	e.svc.saveRows(ctx, true)
	// The table goes away without the rows being saved again (a crash
	// before the next save): its rows must not break the load.
	path, _ := e.svc.rowsPath(instance)
	saved, _ := os.ReadFile(path)
	if err := ta.DeleteTable(ctx, "events"); err != nil {
		t.Fatal(err)
	}
	e.svc.dirty.Take(true)
	e.stop()
	if err := os.WriteFile(path, saved, 0o644); err != nil {
		t.Fatal(err)
	}
	e = start(t, dir)
	if tables, err := e.tableAdmin("rows-db1").Tables(ctx); err != nil || len(tables) != 0 {
		t.Fatalf("tables: %v %v", tables, err)
	}
	if e.svc.noSave[instance] {
		t.Error("a dropped table blocked saving")
	}
}

func TestSavedRowsThatCantBeLoadedAreKept(t *testing.T) {
	dir := t.TempDir()
	e, tbl, _ := rowsEnv(t, dir)
	e.set(tbl, "user#1", "ada")
	e.stop()
	path, _ := e.svc.rowsPath(instance)
	damaged := []byte("{\"table\":\"events\"}\nnot a row\n")
	if err := os.WriteFile(path, damaged, 0o644); err != nil {
		t.Fatal(err)
	}

	e, tbl, _ = rowsRestart(t, dir)
	e.set(tbl, "user#2", "grace")
	e.svc.saveRows(context.Background(), true)
	e.stop()
	if got, _ := os.ReadFile(path); !bytes.Equal(got, damaged) {
		t.Errorf("the damaged file was overwritten with:\n%s", got)
	}
	// The next run, with the file repaired by hand, is saved again.
	if err := os.WriteFile(path, []byte("{\"table\":\"events\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e, tbl, _ = rowsRestart(t, dir)
	e.set(tbl, "user#3", "linus")
	e.svc.saveRows(context.Background(), true)
	if rows := e.saved()["events"]; len(rows) == 0 {
		t.Errorf("not saved after a good load: %v", e.saved())
	}
}

func TestDeletingAnInstanceRemovesItsRows(t *testing.T) {
	e, tbl, _ := rowsEnv(t, t.TempDir())
	e.set(tbl, "user#1", "ada")
	e.svc.saveRows(context.Background(), true)
	path, _ := e.svc.rowsPath(instance)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if err := e.instanceAdmin().DeleteInstance(context.Background(), "rows-db1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("rows file after deleting the instance: %v", err)
	}
	// A save that was already waiting doesn't bring it back.
	e.svc.dirty.Mark(instance)
	e.svc.saveRows(context.Background(), true)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("rows file came back: %v", err)
	}
}

func TestRowsAreKeptPerProject(t *testing.T) {
	dir := t.TempDir()
	e, tbl, _ := rowsEnv(t, dir)
	e.set(tbl, "user#1", "ada")
	e.svc.saveRows(context.Background(), true)
	want := filepath.Join(gcplocal.ProjectDir(dir, project), "bigtable", "rows-db1.rows")
	if _, err := os.Stat(want); err != nil {
		t.Errorf("rows file: %v", err)
	}
}
