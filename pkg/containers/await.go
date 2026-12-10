package containers

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// AnswerTimeout is how long AwaitAnswer waits for an emulator container to
// answer.
const AnswerTimeout = 2 * time.Minute

// AwaitAnswer polls answers every interval until it reports true, and fails
// as soon as the container named name stops running, with its last output,
// rather than when the timeout runs out. An emulator that can't open its data
// exits within a second (a bind mount it can't write, say), and its own error
// says why.
//
// Waiting on another process is real time, so this uses the real clock.
// Checking the container needs a runtime that can inspect one (Docker); with
// any other, it only waits.
func AwaitAnswer(ctx context.Context, rt Runtime, name string, interval time.Duration, answers func() bool) error {
	return awaitAnswer(ctx, rt, name, interval, AnswerTimeout, answers)
}

func awaitAnswer(ctx context.Context, rt Runtime, name string, interval, timeout time.Duration, answers func() bool) error {
	inspector, _ := rt.(interface {
		ContainerRunning(context.Context, string) (bool, error)
	})
	backstop := time.NewTimer(timeout)
	defer backstop.Stop()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	nextCheck := time.Now().Add(time.Second)
	for {
		if answers() {
			return nil
		}
		if inspector != nil && !time.Now().Before(nextCheck) {
			nextCheck = time.Now().Add(time.Second)
			if running, err := inspector.ContainerRunning(ctx, name); err == nil && !running {
				return exitedError(ctx, rt, name)
			}
		}
		select {
		case <-tick.C:
		case <-backstop.C:
			return fmt.Errorf("the emulator didn't answer within %s", formatMinutes(timeout))
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func exitedError(ctx context.Context, rt Runtime, name string) error {
	msg := "the emulator's container " + name + " exited before it answered"
	if logger, ok := rt.(interface {
		ContainerLogs(context.Context, string) string
	}); ok {
		if out := LastLines(logger.ContainerLogs(ctx, name), 5); out != "" {
			return errors.New(msg + ": " + out)
		}
	}
	return errors.New(msg)
}

func formatMinutes(d time.Duration) string {
	if d%time.Minute == 0 {
		if d == time.Minute {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	}
	return d.String()
}
