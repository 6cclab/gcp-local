package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/6cclab/stackyard/pkg/local"
)

// stop and status act on the clouds turned on, and on any other that has a
// run state.
func TestInUse(t *testing.T) {
	gcpOnly := local.StackyardConfig{Clouds: []string{"gcp"}}
	none := func(string) bool { return false }
	if got := inUse(gcpOnly, none); !slices.Equal(got, []string{"gcp"}) {
		t.Errorf("gcp on, nothing running: %v", got)
	}
	awsRunning := func(c string) bool { return c == "aws" }
	if got := inUse(gcpOnly, awsRunning); !slices.Equal(got, []string{"gcp", "aws"}) {
		t.Errorf("gcp on, aws started by name: %v", got)
	}
	if got := inUse(local.StackyardConfig{Clouds: []string{"github", "gcp"}}, none); !slices.Equal(got, []string{"gcp", "github"}) {
		t.Errorf("in the console's order: %v", got)
	}
}

// Whole lines only, each with its prefix; a partial line waits for its end
// or for flush.
func TestPrefixWriter(t *testing.T) {
	var out bytes.Buffer
	w := &prefixWriter{prefix: "gcp    | ", w: &out, mu: &sync.Mutex{}}
	w.Write([]byte("one\ntw"))
	w.Write([]byte("o\nthree"))
	if got := out.String(); got != "gcp    | one\ngcp    | two\n" {
		t.Errorf("before flush: %q", got)
	}
	w.flush()
	if got := out.String(); got != "gcp    | one\ngcp    | two\ngcp    | three\n" {
		t.Errorf("after flush: %q", got)
	}
}

// fakeSelf writes a script that stands in for the stackyard binary:
// `self <cloud> start` runs the line given for that cloud.
func fakeSelf(t *testing.T, clouds map[string]string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/sh\ncase $1 in\n")
	for c, body := range clouds {
		b.WriteString(c + ") " + body + " ;;\n")
	}
	b.WriteString("esac\n")
	path := filepath.Join(t.TempDir(), "stackyard")
	if err := os.WriteFile(path, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// syncBuffer is a bytes.Buffer two clouds can write to, that says when a
// line containing want has arrived.
type syncBuffer struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	want []string
	seen chan struct{}
}

func (s *syncBuffer) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Write(b)
	all := true
	for _, w := range s.want {
		all = all && strings.Contains(s.buf.String(), w)
	}
	if all && s.seen != nil {
		close(s.seen)
		s.seen = nil
	}
	return len(b), nil
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// When one cloud fails, the others are stopped and start reports the one
// that failed.
func TestStartStopsTheOthersWhenOneFails(t *testing.T) {
	self := fakeSelf(t, map[string]string{
		// gcp runs until it's told to stop, and says how it stopped.
		"gcp": `trap 'echo gcp got TERM; exit 0' TERM; echo gcp up; while :; do sleep 1; done`,
		// aws can't start (a port in use, say).
		"aws": `echo aws port in use >&2; exit 2`,
	})
	out := &syncBuffer{}
	err := startClouds(self, []string{"gcp", "aws"}, out, out)
	if err == nil || !strings.Contains(err.Error(), "aws stopped") {
		t.Errorf("err = %v; want aws named", err)
	}
	if got := out.String(); !strings.Contains(got, "aws    | aws port in use\n") {
		t.Errorf("output: %q", got)
	}
}

// A Ctrl+C reaches start, which passes it to each cloud and waits for them
// all to shut down.
func TestStartPassesAnInterruptOn(t *testing.T) {
	body := `trap 'echo "$1 interrupted"; exit 0' INT; echo "$1 up"; while :; do sleep 1; done`
	self := fakeSelf(t, map[string]string{"gcp": body, "aws": body})
	out := &syncBuffer{want: []string{"gcp up", "aws up"}, seen: make(chan struct{})}
	seen := out.seen
	result := make(chan error, 1)
	go func() { result <- startClouds(self, []string{"gcp", "aws"}, out, out) }()
	<-seen // both are up, so start is already listening for signals
	syscall.Kill(os.Getpid(), syscall.SIGINT)
	if err := <-result; err != nil {
		t.Errorf("err = %v", err)
	}
	got := out.String()
	for _, c := range []string{"gcp", "aws"} {
		if !strings.Contains(got, c+"    | "+c+" interrupted") {
			t.Errorf("%s wasn't interrupted: %q", c, got)
		}
	}
}

func TestStartWithNoClouds(t *testing.T) {
	if err := startClouds("unused", nil, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Error("no error with no clouds turned on")
	}
}
