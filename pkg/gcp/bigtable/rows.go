package bigtable

// Keeping rows. The emulator holds them in memory, so gcp-local saves each
// instance's rows to a file under the project's state directory a few
// seconds after a write, and when it stops, and loads them back when the
// emulator starts again (after the tables are created). Rows are read and
// written through Google's own client library, with every cell's timestamp.
// A crash loses what was written in the last few seconds.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// DefaultSaveDelay is how long after an instance's first unsaved write its
// rows are saved.
const DefaultSaveDelay = 5 * time.Second

// loadBatchRows caps the rows in one MutateRows call when rows are loaded
// back.
const loadBatchRows = 1000

// everyInstance is the key for a write whose instance isn't known.
const everyInstance = "*"

// rowsPath is where an instance's rows are saved:
// projects/{project}/bigtable/{instance}.rows.
func (s *Service) rowsPath(instance string) (string, bool) {
	n, err := parseInstance(instance)
	if err != nil || strings.ContainsAny(n.Instance, `/\`) || strings.HasPrefix(n.Instance, ".") {
		return "", false
	}
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, n.Project), "bigtable", n.Instance+".rows"), true
}

// writeTo records a write to an instance ("" when it isn't known).
func (s *Service) writeTo(instance string) {
	if instance == "" {
		instance = everyInstance
	}
	s.dirty.Mark(instance)
}

// forgetRows removes an instance's saved rows: the instance is gone.
func (s *Service) forgetRows(instance string) {
	if path, ok := s.rowsPath(instance); ok {
		os.Remove(path)
	}
}

// blockSaves stops an instance's rows from being saved over what's on disk
// for the rest of this run, because loading them failed.
func (s *Service) blockSaves(instance string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noSave[instance] = true
}

// allInstances lists every recorded instance.
func (s *Service) allInstances() []string {
	projects, _ := gcplocal.ListProjects(s.stateDir)
	var out []string
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range projects {
		db, err := s.db(p)
		if err != nil {
			continue
		}
		rows, err := db.Query(`SELECT name FROM bt_instances`)
		if err != nil {
			continue
		}
		for rows.Next() {
			var name string
			if rows.Scan(&name) == nil {
				out = append(out, name)
			}
		}
		rows.Close()
	}
	return out
}

// saveRows saves the instances whose rows are due, or every one written to
// when all is set. A save that fails is tried again later.
func (s *Service) saveRows(ctx context.Context, all bool) {
	if s.emulatorAddr() == "" {
		return
	}
	var instances []string
	for _, k := range s.dirty.Take(all) {
		if k == everyInstance {
			instances = append(instances, s.allInstances()...)
		} else {
			instances = append(instances, k)
		}
	}
	seen := map[string]bool{}
	for _, inst := range instances {
		if seen[inst] {
			continue
		}
		seen[inst] = true
		s.mu.Lock()
		blocked := s.noSave[inst]
		s.mu.Unlock()
		if blocked {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		err := s.dumpInstance(cctx, inst)
		cancel()
		if err != nil {
			log.Printf("bigtable: couldn't save the rows of %s: %v", inst, err)
			if !all {
				s.dirty.Mark(inst)
			}
		}
	}
}

// saveLoop saves written instances shortly after each write.
func (s *Service) saveLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if err := s.Tick(s.ctx); err != nil && s.ctx.Err() == nil {
				log.Printf("bigtable: backup and stream maintenance: %v", err)
			}
			if s.dirty.Pending() {
				s.saveRows(s.ctx, false)
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// dataClients opens clients of the emulator for an instance, on a
// connection of its own. The returned function closes them.
func (s *Service) dataClients(ctx context.Context, n instanceName) (*bigtable.Client, adminpb.BigtableTableAdminClient, func(), error) {
	conn, err := grpc.NewClient("passthrough:///"+s.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, nil, nil, err
	}
	c, err := bigtable.NewClientWithConfig(ctx, n.Project, n.Instance, bigtable.ClientConfig{MetricsProvider: bigtable.NoopMetricsProvider{}}, option.WithGRPCConn(conn))
	if err != nil {
		conn.Close()
		return nil, nil, nil, err
	}
	return c, adminpb.NewBigtableTableAdminClient(conn), func() { c.Close(); conn.Close() }, nil
}

// listTableIDs lists an instance's tables in the emulator.
func listTableIDs(ctx context.Context, admin adminpb.BigtableTableAdminClient, instance string) ([]string, error) {
	var ids []string
	token := ""
	for {
		res, err := admin.ListTables(ctx, &adminpb.ListTablesRequest{Parent: instance, PageToken: token})
		if err != nil {
			return nil, err
		}
		for _, t := range res.Tables {
			ids = append(ids, t.Name[strings.LastIndex(t.Name, "/")+1:])
		}
		if token = res.NextPageToken; token == "" {
			sort.Strings(ids)
			return ids, nil
		}
	}
}

// dumpInstance writes the rows of an instance's tables, every cell with its
// timestamp, to the instance's file.
func (s *Service) dumpInstance(ctx context.Context, instance string) error {
	path, ok := s.rowsPath(instance)
	if !ok {
		return fmt.Errorf("%q isn't an instance name", instance)
	}
	n, _ := parseInstance(instance)
	if found, err := s.instanceExists(n); err == nil && !found {
		s.forgetRows(instance)
		return nil
	}
	s.rowsMu.Lock()
	defer s.rowsMu.Unlock()
	client, admin, closeClients, err := s.dataClients(ctx, n)
	if err != nil {
		return err
	}
	defer closeClients()
	tables, err := listTableIDs(ctx, admin, instance)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rows-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	w := newRowsWriter(tmp)
	for _, id := range tables {
		w.Table(id)
		err := client.Open(id).ReadRows(ctx, bigtable.InfiniteRange(""), func(r bigtable.Row) bool {
			w.Row([]byte(r.Key()), cellsOf(r))
			return true
		})
		if err != nil {
			tmp.Close()
			return fmt.Errorf("read table %s: %w", id, err)
		}
	}
	if err := w.Close(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// cellsOf lists a row's cells: families in name order, and in each the
// columns and versions as the emulator returned them.
func cellsOf(r bigtable.Row) []cell {
	families := make([]string, 0, len(r))
	for f := range r {
		families = append(families, f)
	}
	sort.Strings(families)
	var cells []cell
	for _, f := range families {
		for _, item := range r[f] {
			_, qualifier, _ := strings.Cut(item.Column, ":") // "family:qualifier"
			cells = append(cells, cell{Family: f, Qualifier: []byte(qualifier), Timestamp: int64(item.Timestamp), Value: item.Value})
		}
	}
	return cells
}

// mutationOf builds the mutation that writes a row's cells back, each at
// its saved timestamp.
func mutationOf(cells []cell) *bigtable.Mutation {
	m := bigtable.NewMutation()
	for _, c := range cells {
		m.Set(c.Family, string(c.Qualifier), bigtable.Timestamp(c.Timestamp), c.Value)
	}
	return m
}

// loadRows puts the saved rows of every instance back, in the tables that
// were just created again.
func (s *Service) loadRows(ctx context.Context) {
	projects, _ := gcplocal.ListProjects(s.stateDir)
	for _, p := range projects {
		files, _ := filepath.Glob(filepath.Join(gcplocal.ProjectDir(s.stateDir, p), "bigtable", "*.rows"))
		for _, file := range files {
			instance := "projects/" + p + "/instances/" + strings.TrimSuffix(filepath.Base(file), ".rows")
			if err := s.loadInstanceRows(ctx, instance, file); err != nil {
				log.Printf("bigtable: couldn't load the saved rows of %s: %v. gcp-local leaves %s as it is while it runs. Fix or delete that file, then restart gcp-local.", instance, err, file)
				s.blockSaves(instance)
			}
		}
	}
}

func (s *Service) loadInstanceRows(ctx context.Context, instance, file string) error {
	n, err := parseInstance(instance)
	if err != nil {
		return nil
	}
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	client, admin, closeClients, err := s.dataClients(ctx, n)
	if err != nil {
		return err
	}
	defer closeClients()
	ids, err := listTableIDs(ctx, admin, instance)
	if err != nil {
		return err
	}
	exists := map[string]bool{}
	for _, id := range ids {
		exists[id] = true
	}
	return loadTableRows(ctx, client, f, func(id string) (string, bool) { return id, exists[id] })
}

func loadTableRows(ctx context.Context, client *bigtable.Client, f io.Reader, target func(string) (string, bool)) error {
	var (
		table string
		skip  bool
		keys  []string
		muts  []*bigtable.Mutation
	)
	flush := func() error {
		if len(keys) == 0 {
			return nil
		}
		errs, err := client.Open(table).ApplyBulk(ctx, keys, muts)
		if err == nil {
			for _, e := range errs {
				if e != nil {
					err = e
					break
				}
			}
		}
		keys, muts = nil, nil
		if err != nil {
			return fmt.Errorf("table %s: %w", table, err)
		}
		return nil
	}
	err := readRows(f, func(id string) error {
		if err := flush(); err != nil {
			return err
		}
		var exists bool
		table, exists = target(id)
		skip = !exists
		return nil
	}, func(key []byte, cells []cell) error {
		if skip || len(cells) == 0 {
			return nil
		}
		keys, muts = append(keys, string(key)), append(muts, mutationOf(cells))
		if len(keys) >= loadBatchRows {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}

// ---- Noticing writes ----

// dataWrites are the Bigtable data calls that write.
var dataWrites = map[string]bool{
	"/google.bigtable.v2.Bigtable/MutateRow":          true,
	"/google.bigtable.v2.Bigtable/MutateRows":         true,
	"/google.bigtable.v2.Bigtable/CheckAndMutateRow":  true,
	"/google.bigtable.v2.Bigtable/ReadModifyWriteRow": true,
}

var instanceRE = regexp.MustCompile(`projects/[^/]+/instances/[^/]+`)

// writtenInstance reports whether a call may change rows, and in which
// instance ("" if the call doesn't say). Table administration calls that
// change a table (dropping a family, a row range or the table) carry it as
// table, already read.
func writtenInstance(method string, md metadata.MD, table string) (instance string, write bool) {
	if table != "" {
		return instanceRE.FindString(table), true
	}
	if !dataWrites[method] {
		return "", false
	}
	// Client libraries name the instance in google-cloud-resource-prefix,
	// and the table in x-goog-request-params.
	for _, v := range md.Get("google-cloud-resource-prefix") {
		if inst := instanceRE.FindString(v); inst != "" {
			return inst, true
		}
	}
	for _, params := range md.Get("x-goog-request-params") {
		for _, kv := range strings.Split(params, "&") {
			_, v, _ := strings.Cut(kv, "=")
			if v, err := url.QueryUnescape(v); err == nil {
				if inst := instanceRE.FindString(v); inst != "" {
					return inst, true
				}
			}
		}
	}
	return "", true
}
