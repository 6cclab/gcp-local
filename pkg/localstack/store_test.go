package localstack

import (
	"reflect"
	"sync"
	"testing"
)

func TestMigrateAppliesPendingStepsOnce(t *testing.T) {
	stateDir := t.TempDir()
	steps := []string{
		`CREATE TABLE things (id INTEGER PRIMARY KEY)`,
		`ALTER TABLE things ADD COLUMN name TEXT`,
	}

	db, err := OpenProjectDB(stateDir, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db, "svc", steps[:1]); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Reopen: step 1 is recorded, so only step 2 runs. Re-running step 1 would fail
	// with "table things already exists".
	db, err = OpenProjectDB(stateDir, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(db, "svc", steps); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db, "svc", steps); err != nil {
		t.Fatalf("second run should be a no-op: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO things (name) VALUES ('x')`); err != nil {
		t.Fatalf("step 2 not applied: %v", err)
	}

	// Another service's versions are tracked separately.
	if err := Migrate(db, "other", []string{`CREATE TABLE other_things (id INTEGER)`}); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateFailureRollsBack(t *testing.T) {
	db, err := OpenProjectDB(t.TempDir(), "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(db, "svc", []string{`CREATE TABLE ok (id INTEGER)`, `NOT SQL`}); err == nil {
		t.Fatal("want error")
	}
	var version int
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations WHERE service = 'svc'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("version %d, want 1 (the failed step must not be recorded)", version)
	}
}

func TestOpenProjectDBRejectsBadProject(t *testing.T) {
	if _, err := OpenProjectDB(t.TempDir(), "../outside"); err == nil {
		t.Fatal("want error")
	}
}

func TestListProjects(t *testing.T) {
	stateDir := t.TempDir()
	for _, p := range []string{"project-b", "project-a"} {
		db, err := OpenProjectDB(stateDir, p)
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	got, err := ListProjects(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"project-a", "project-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	none, err := ListProjects(t.TempDir())
	if err != nil || len(none) != 0 {
		t.Fatalf("empty state dir: %v %v", none, err)
	}
}

// Services share a project's database and some share migrations (IAM
// policies), so two connections can migrate the same service at once.
func TestMigrateConcurrently(t *testing.T) {
	dir := t.TempDir()
	steps := []string{`CREATE TABLE a (x INTEGER)`, `CREATE TABLE b (y INTEGER)`}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		db, err := OpenProjectDB(dir, "my-project")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.Ping() // connect now, so the goroutines start together
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- Migrate(db, "shared", steps)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

// Several services open a new project's database at the same moment (a
// Terraform apply creating a bucket, a topic and a secret in parallel).
func TestOpenProjectDBConcurrently(t *testing.T) {
	for round := 0; round < 30; round++ {
		dir := t.TempDir()
		start := make(chan struct{})
		errs := make(chan error, 12)
		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				db, err := OpenProjectDB(dir, "my-project")
				if err == nil {
					err = Migrate(db, "svc"+string(rune('a'+i)), []string{`CREATE TABLE t` + string(rune('a'+i)) + ` (x INTEGER)`})
				}
				for j := 0; err == nil && j < 5; j++ {
					_, err = db.Exec(`INSERT INTO t`+string(rune('a'+i))+` VALUES (?)`, j)
				}
				if db != nil {
					db.Close()
				}
				errs <- err
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
		db, err := OpenProjectDB(dir, "my-project")
		if err != nil {
			t.Fatal(err)
		}
		var mode string
		db.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
		db.Close()
		if mode != "wal" {
			t.Fatalf("journal mode %q, want wal", mode)
		}
	}
}
