package seal

import (
	"bytes"
	"testing"
)

func TestSealer(t *testing.T) {
	s, err := New(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealed := s.Seal([]byte("hunter2"), "projects/p/secrets/s/versions/1")
	if bytes.Contains(sealed, []byte("hunter2")) {
		t.Fatal("value stored in the clear")
	}
	if got, err := s.Open(sealed, "projects/p/secrets/s/versions/1"); err != nil || string(got) != "hunter2" {
		t.Fatalf("open: %q %v", got, err)
	}
	if _, err := s.Open(sealed, "projects/p/secrets/s/versions/2"); err == nil {
		t.Error("a value opened under another version's name")
	}
	other, _ := New(bytes.Repeat([]byte{8}, 32))
	if _, err := other.Open(sealed, "projects/p/secrets/s/versions/1"); err == nil {
		t.Error("a value opened with another key")
	}
}

func TestLoadKey(t *testing.T) {
	path := t.TempDir() + "/sub/x.key"
	a, err := LoadKey(path)
	if err != nil || len(a) != 32 {
		t.Fatalf("first load: %d %v", len(a), err)
	}
	b, err := LoadKey(path)
	if err != nil || string(a) != string(b) {
		t.Error("a second load gave another key")
	}
}
