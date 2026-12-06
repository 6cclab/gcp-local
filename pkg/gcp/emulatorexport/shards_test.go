package emulatorexport

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/syndtr/goleveldb/leveldb/journal"
)

// The production fixture is a Google-made export whose output file ends
// in a block of zero padding and whose keys name the project
// "swast-firestore".
const fixture = "../firestore/testdata/production-export/all_namespaces/kind_us-states/output-0"

func records(t *testing.T, data []byte) [][]byte {
	t.Helper()
	r := journal.NewReader(bytes.NewReader(data), nil, false, true)
	var out [][]byte
	for {
		rec, err := r.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rec)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
}

func TestRewriteProductionShard(t *testing.T) {
	original, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	shard := filepath.Join(dir, "output-0")
	if err := os.WriteFile(shard, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Rewrite(dir, "local-proj", "db1", nil); err != nil {
		t.Fatal(err)
	}
	rewritten, err := os.ReadFile(shard)
	if err != nil {
		t.Fatal(err)
	}
	before, after := records(t, original), records(t, rewritten)
	if len(before) != 50 || len(after) != 50 {
		t.Fatalf("records: %d before, %d after, want 50", len(before), len(after))
	}
	for i, rec := range after {
		if bytes.Contains(rec, []byte("swast-firestore")) || !bytes.Contains(rec, []byte("d~local-proj")) ||
			!bytes.Contains(rec, []byte("db1")) {
			t.Fatalf("record %d keeps the original project or lacks the target: %q", i, rec)
		}
	}
}

func TestRewriteRejectsCorruptShard(t *testing.T) {
	original, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	original[6] = 0x7f // invalid chunk type in the first header
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "output-0"), original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Rewrite(dir, "local-proj", "", nil); err == nil {
		t.Fatal("a corrupt shard was accepted")
	}
}
