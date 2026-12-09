package spanner

// Keeping rows. The emulator holds them in memory, so gcp-local saves each
// database's rows to a file under the project's state directory a few
// seconds after a write, and when it stops, and loads them back when the
// emulator starts again (after the databases and their DDL are created).
// The rows are read and written through Google's own client library, so
// every column type, generated columns and commit timestamps behave as the
// emulator has them. A crash loses what was written in the last few
// seconds.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// DefaultSaveDelay is how long after a database's first unsaved write its
// rows are saved.
const DefaultSaveDelay = 5 * time.Second

// loadBatchCells caps the cells (columns of rows) in one commit when rows
// are loaded back, well under Spanner's limit on mutations per commit.
const loadBatchCells = 5000

// everyDatabase is the key for a write whose database isn't known.
const everyDatabase = "*"

// rowsPath is where a database's rows are saved:
// projects/{project}/spanner/{instance}.{database}.rows. Instance and
// database IDs hold no dots, so the name is unambiguous.
func (s *Service) rowsPath(db string) (string, bool) {
	p := strings.Split(db, "/")
	if len(p) != 6 || p[0] != "projects" || p[2] != "instances" || p[4] != "databases" || gcplocal.ValidateProjectID(p[1]) != nil {
		return "", false
	}
	if strings.ContainsAny(p[3]+p[5], "/\\") || p[3] == ".." || p[5] == ".." {
		return "", false
	}
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, p[1]), "spanner", p[3]+"."+p[5]+".rows"), true
}

// writeTo records a write to a database ("" when it isn't known).
func (s *Service) writeTo(db string) {
	if db == "" {
		db = everyDatabase
	}
	s.dirty.Mark(db)
}

// forgetRows removes a database's saved rows: the database is gone.
func (s *Service) forgetRows(db string) {
	if path, ok := s.rowsPath(db); ok {
		os.Remove(path)
	}
}

// blockSaves stops a database's rows from being saved over what's on disk
// for the rest of this run, because loading them failed.
func (s *Service) blockSaves(db string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noSave[db] = true
}

// allDatabases lists every recorded database.
func (s *Service) allDatabases() []string {
	projects, _ := gcplocal.ListProjects(s.stateDir)
	var out []string
	for _, p := range projects {
		db, err := s.projectDB(p)
		if err != nil {
			continue
		}
		rows, err := db.Query(`SELECT name FROM spanner_databases`)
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

// saveRows saves the databases whose rows are due, or every one written to
// when all is set. A save that fails is tried again later.
func (s *Service) saveRows(ctx context.Context, all bool) {
	if !s.emulatorRunning() {
		return
	}
	keys := s.dirty.Take(all)
	var dbs []string
	for _, k := range keys {
		if k == everyDatabase {
			dbs = append(dbs, s.allDatabases()...)
		} else {
			dbs = append(dbs, k)
		}
	}
	seen := map[string]bool{}
	for _, db := range dbs {
		if seen[db] {
			continue
		}
		seen[db] = true
		s.mu.Lock()
		blocked := s.noSave[db]
		s.mu.Unlock()
		if blocked {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		err := s.dumpDatabase(cctx, db)
		cancel()
		if err != nil {
			log.Printf("spanner: couldn't save the rows of %s: %v", db, err)
			if !all {
				s.dirty.Mark(db)
			}
		}
	}
}

// saveLoop saves written databases shortly after each write.
func (s *Service) saveLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if err := s.Tick(s.ctx); err != nil && s.ctx.Err() == nil {
				log.Printf("spanner: backup maintenance: %v", err)
			}
			if s.dirty.Pending() {
				s.saveRows(s.ctx, false)
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// dataClient opens a client library client for a database of the emulator,
// on a connection of its own. Closing it closes the connection.
func (s *Service) dataClient(ctx context.Context, db string) (*spanner.Client, func(), error) {
	conn, err := grpc.NewClient(s.grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, nil, err
	}
	c, err := spanner.NewClientWithConfig(ctx, db, spanner.ClientConfig{DisableNativeMetrics: true}, option.WithGRPCConn(conn))
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return c, func() { c.Close(); conn.Close() }, nil
}

// columnsQuery lists the columns that can be written (not generated ones)
// of every table, in order.
func columnsQuery(postgres bool) string {
	if postgres {
		return `SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = 'public' AND is_generated = 'NEVER' ORDER BY table_name, ordinal_position`
	}
	return `SELECT TABLE_NAME, COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = '' AND IS_GENERATED = 'NEVER' ORDER BY TABLE_NAME, ORDINAL_POSITION`
}

// dumpDatabase writes a database's rows to its file, from one read-only
// snapshot: tables in the order they load in, rows in key order.
func (s *Service) dumpDatabase(ctx context.Context, name string) error {
	path, ok := s.rowsPath(name)
	if !ok {
		return fmt.Errorf("%q isn't a database name", name)
	}
	s.rowsMu.Lock()
	defer s.rowsMu.Unlock()
	d, err := s.databases.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: name})
	if status.Code(err) == codes.NotFound {
		s.forgetRows(name)
		return nil
	}
	if err != nil {
		return err
	}
	ddl, err := s.databases.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: name})
	if err != nil {
		return err
	}
	return dumpRowsFile(path, func(w *rowsWriter) error {
		return s.exportRows(ctx, name, ddl.Statements, d.DatabaseDialect == databasepb.DatabaseDialect_POSTGRESQL, spanner.StrongRead(), w)
	})
}

func dumpRowsFile(path string, dump func(*rowsWriter) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rows-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	w := newRowsWriter(tmp)
	if err := dump(w); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (s *Service) exportRows(ctx context.Context, name string, ddl []string, postgres bool, bound spanner.TimestampBound, w *rowsWriter) error {
	client, closeClient, err := s.dataClient(ctx, name)
	if err != nil {
		return err
	}
	defer closeClient()
	tx := client.ReadOnlyTransaction().WithTimestampBound(bound)
	defer tx.Close()

	// The writable columns of each table.
	columns := map[string][]string{}
	it := tx.Query(ctx, spanner.Statement{SQL: columnsQuery(postgres)})
	err = it.Do(func(r *spanner.Row) error {
		var table, column string
		if err := r.Columns(&table, &column); err != nil {
			return err
		}
		columns[table] = append(columns[table], column)
		return nil
	})
	if err != nil {
		return fmt.Errorf("read the columns: %w", err)
	}

	for _, table := range tableOrder(ddl, postgres) {
		cols := columns[table]
		if len(cols) == 0 {
			continue
		}
		if err := dumpTable(ctx, tx, w, table, cols); err != nil {
			return fmt.Errorf("read table %s: %w", table, err)
		}
	}
	return nil
}

// dumpTable writes a table's rows, in key order. A table without rows adds
// nothing to the file.
func dumpTable(ctx context.Context, tx *spanner.ReadOnlyTransaction, w *rowsWriter, table string, cols []string) error {
	it := tx.Read(ctx, table, spanner.AllKeys(), cols)
	defer it.Stop()
	first := true
	for {
		row, err := it.Next()
		if err == iterator.Done {
			return nil
		}
		if err != nil {
			return err
		}
		vals := make([]*structpb.Value, len(cols))
		var types []*sppb.Type
		for i := range cols {
			var g spanner.GenericColumnValue
			if err := row.Column(i, &g); err != nil {
				return err
			}
			vals[i] = g.Value
			types = append(types, g.Type)
		}
		if first {
			w.Table(table, cols, types)
			first = false
		}
		w.Row(vals)
	}
}

// loadRows puts a database's saved rows back, parents before the rows that
// depend on them (the file lists tables in that order). A database with
// nothing saved is left as it is.
func (s *Service) loadRows(ctx context.Context, name string, ddl []string, postgres bool) error {
	path, ok := s.rowsPath(name)
	if !ok {
		return nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return s.restoreRows(ctx, name, ddl, postgres, f)
}

func (s *Service) restoreRows(ctx context.Context, name string, ddl []string, postgres bool, f io.Reader) error {
	client, closeClient, err := s.dataClient(ctx, name)
	if err != nil {
		return err
	}
	defer closeClient()

	known := map[string]bool{}
	for _, t := range tableOrder(ddl, postgres) {
		known[t] = true
	}
	var (
		table   string
		cols    []string
		types   []*sppb.Type
		skip    bool
		batch   []*spanner.Mutation
		cells   int
		flushed int
	)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if _, err := client.Apply(ctx, batch); err != nil {
			return fmt.Errorf("table %s: %w", table, err)
		}
		flushed += len(batch)
		batch, cells = nil, 0
		return nil
	}
	err = readRows(f, func(name string, c []string, t []*sppb.Type) error {
		if err := flush(); err != nil {
			return err
		}
		table, cols, types = name, c, t
		skip = !known[name] // the table was dropped since the rows were saved
		return nil
	}, func(values []*structpb.Value) error {
		if skip {
			return nil
		}
		if len(values) != len(cols) {
			return fmt.Errorf("table %s: a row has %d values for %d columns", table, len(values), len(cols))
		}
		vals := make([]any, len(values))
		for i, v := range values {
			vals[i] = spanner.GenericColumnValue{Type: types[i], Value: v}
		}
		batch = append(batch, spanner.InsertOrUpdate(table, cols, vals))
		if cells += len(cols); cells >= loadBatchCells {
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

var databaseRE = regexp.MustCompile(`projects/[^/]+/instances/[^/]+/databases/[^/]+`)

// dataWrite reports whether a request to the emulator may write rows, and
// to which database ("" if the request doesn't say). It reads a
// BeginTransaction request's body to tell partitioned DML (a write that
// ends without a commit) from a transaction that only reads, and puts the
// body back.
func dataWrite(r *http.Request) (db string, write bool) {
	if isGRPC(r) {
		method, ok := strings.CutPrefix(r.URL.Path, "/google.spanner.v1.Spanner/")
		if !ok {
			return "", false
		}
		switch method {
		case "Commit", "BatchWrite":
			return grpcDatabase(r), true
		case "BeginTransaction":
			body := peek(r)
			if len(body) < 5 || body[0] != 0 {
				return "", false
			}
			req := &sppb.BeginTransactionRequest{}
			if proto.Unmarshal(body[5:], req) != nil || req.GetOptions().GetPartitionedDml() == nil {
				return "", false
			}
			return grpcDatabase(r), true
		}
		return "", false
	}
	if r.Method != http.MethodPost || !strings.Contains(r.URL.Path, "/sessions/") {
		return "", false
	}
	switch verb := r.URL.Path[strings.LastIndex(r.URL.Path, ":")+1:]; verb {
	case "commit", "batchWrite":
		return databaseRE.FindString(r.URL.Path), true
	case "beginTransaction":
		if bytes.Contains(peek(r), []byte("partitionedDml")) {
			return databaseRE.FindString(r.URL.Path), true
		}
	}
	return "", false
}

// grpcDatabase reads the database a gRPC call is for: client libraries name
// it in the google-cloud-resource-prefix header, and the session or
// database in x-goog-request-params.
func grpcDatabase(r *http.Request) string {
	if db := databaseRE.FindString(r.Header.Get("google-cloud-resource-prefix")); db != "" {
		return db
	}
	for _, kv := range strings.Split(r.Header.Get("x-goog-request-params"), "&") {
		_, v, _ := strings.Cut(kv, "=")
		if v, err := url.QueryUnescape(v); err == nil {
			if db := databaseRE.FindString(v); db != "" {
				return db
			}
		}
	}
	return ""
}

// peek reads a small request body and puts it back for the proxy.
func peek(r *http.Request) []byte {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
	return body
}
