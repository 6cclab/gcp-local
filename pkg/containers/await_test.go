package containers

import (
	"context"
	"strings"
	"testing"
	"time"
)

// An emulator whose container has exited fails within about a second, with
// the container's last output, instead of when the timeout runs out.
func TestAwaitAnswerFailsWhenTheContainerExits(t *testing.T) {
	d, _ := fakeDocker(t) // inspect prints nothing: the container isn't running
	start := time.Now()
	err := awaitAnswer(context.Background(), d, "gcp-local-bigquery-k1-p", 10*time.Millisecond, time.Minute, func() bool { return false })
	if err == nil {
		t.Fatal("no error for a container that exited")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %s, want about a second", took)
	}
	for _, want := range []string{"gcp-local-bigquery-k1-p exited before it answered", "warning: slow"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q doesn't contain %q", err, want)
		}
	}
}

func TestAwaitAnswerReturnsOnceItAnswers(t *testing.T) {
	d, _ := fakeDocker(t)
	calls := 0
	err := awaitAnswer(context.Background(), d, "c", time.Millisecond, time.Minute, func() bool { calls++; return calls == 3 })
	if err != nil || calls != 3 {
		t.Errorf("err %v after %d calls, want nil after 3", err, calls)
	}
}

// A runtime that can't inspect containers only waits, until the timeout.
func TestAwaitAnswerTimesOutWithoutInspection(t *testing.T) {
	var rt struct{ Runtime }
	err := awaitAnswer(context.Background(), rt, "c", time.Millisecond, 30*time.Millisecond, func() bool { return false })
	if err == nil || !strings.Contains(err.Error(), "didn't answer within 30ms") {
		t.Errorf("err %v, want the timeout", err)
	}
}

func TestAwaitAnswerStopsWithItsContext(t *testing.T) {
	var rt struct{ Runtime }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := awaitAnswer(ctx, rt, "c", time.Millisecond, time.Minute, func() bool { return false }); err != context.Canceled {
		t.Errorf("err %v, want context.Canceled", err)
	}
}

func TestFormatMinutes(t *testing.T) {
	for d, want := range map[time.Duration]string{time.Minute: "1 minute", 2 * time.Minute: "2 minutes", 90 * time.Second: "1m30s"} {
		if got := formatMinutes(d); got != want {
			t.Errorf("formatMinutes(%s) = %q, want %q", d, got, want)
		}
	}
}
