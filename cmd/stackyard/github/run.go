package github

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/github/actions"
	"github.com/6cclab/stackyard/pkg/github/githublocal"
)

func newRunCmd() *cobra.Command {
	var req actions.RunRequest
	var inputs []string
	cmd := &cobra.Command{
		Use:   "run [dir]",
		Short: "Run a repository's workflows for an event, and follow them",
		Long: `Run the workflows an event triggers in a repository (the current directory
unless you name one), and follow them until they finish. The exit status is
0 when every run succeeded.

  stackyard github run                                  # push to the current branch
  stackyard github run --event workflow_dispatch --workflow deploy.yml --input env=staging

Ctrl-C cancels the runs and follows them until they've stopped; press it
again to stop following.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			abs, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			req.Dir = abs
			for _, in := range inputs {
				k, v, found := strings.Cut(in, "=")
				if !found {
					return fmt.Errorf("--input %q: want name=value", in)
				}
				if req.Inputs == nil {
					req.Inputs = map[string]string{}
				}
				req.Inputs[k] = v
			}
			return runWorkflows(cmd.OutOrStdout(), req)
		},
	}
	cmd.Flags().StringVar(&req.Event, "event", "push", "the event: push or workflow_dispatch")
	cmd.Flags().StringVar(&req.Workflow, "workflow", "", "run only this workflow (its file name, like ci.yml, or its name)")
	cmd.Flags().StringVar(&req.Ref, "ref", "", "the branch or ref the event is for (default: the current branch)")
	cmd.Flags().StringArrayVar(&inputs, "input", nil, "a workflow_dispatch input, as name=value (repeatable)")
	return cmd
}

func runWorkflows(out io.Writer, req actions.RunRequest) error {
	rs, err := readRunState()
	if err != nil {
		return fmt.Errorf("read %s: %w", githublocal.RunStatePath(), err)
	}
	if !running(rs) {
		return fmt.Errorf("github-local isn't running. Start it with `stackyard github start`")
	}
	base := rs.URL(githublocal.ServerService) + apiPath
	body, _ := json.Marshal(req)
	res, err := httpClient.Post(base+"runs", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var started struct {
		Runs  []actions.Run `json:"runs"`
		Error string        `json:"error"`
	}
	if err := json.NewDecoder(res.Body).Decode(&started); err != nil {
		return fmt.Errorf("github-local answered %s: %w", res.Status, err)
	}
	if started.Error != "" {
		return fmt.Errorf("%s", started.Error)
	}

	p := &printer{w: out, prefix: len(started.Runs) > 1}
	var wg sync.WaitGroup
	results := make([]string, len(started.Runs))
	for i, run := range started.Runs {
		p.line(run.Name, "", fmt.Sprintf("Run %d: %s, on %s for %s", run.ID, run.Path, run.Event, run.Ref))
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = follow(p, base, run)
		}()
	}
	interrupts := make(chan os.Signal, 2)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-interrupts:
		for _, run := range started.Runs {
			p.line(run.Name, "", cancel(base, run.ID))
		}
		select {
		case <-done:
		case <-interrupts:
			return exitCode(130)
		}
	}
	failed := false
	for i, run := range started.Runs {
		p.line(run.Name, "", fmt.Sprintf("Run %d %s", run.ID, describe(results[i])))
		if results[i] != actions.ConclusionSuccess {
			failed = true
		}
	}
	if failed {
		return exitCode(1)
	}
	return nil
}

// cancel cancels a run, and says what happened.
func cancel(base string, id int64) string {
	res, err := httpClient.Post(fmt.Sprintf("%sruns/%d/cancel", base, id), "application/json", nil)
	if err != nil {
		return fmt.Sprintf("Couldn't cancel run %d: %v", id, err)
	}
	defer res.Body.Close()
	if res.StatusCode != 202 {
		var e struct{ Error string }
		json.NewDecoder(res.Body).Decode(&e)
		return fmt.Sprintf("Couldn't cancel run %d: %s", id, e.Error)
	}
	return fmt.Sprintf("Cancelling run %d. Press Ctrl-C again to stop following it.", id)
}

// follow prints a run's events until it finishes, and returns its
// conclusion.
func follow(p *printer, base string, run actions.Run) string {
	res, err := httpClient.Get(fmt.Sprintf("%sruns/%d/events", base, run.ID))
	if err != nil {
		p.line(run.Name, "", "Couldn't reach github-local: "+err.Error())
		return ""
	}
	defer res.Body.Close()
	scanner := bufio.NewScanner(res.Body)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	conclusion := ""
	for scanner.Scan() {
		var e actions.Event
		if json.Unmarshal(scanner.Bytes(), &e) != nil {
			continue
		}
		switch e.Type {
		case "line":
			if text, show := logLine(e.Text); show {
				p.line(run.Name, e.Job, text)
			}
		case "step":
			if e.Status == actions.StatusCompleted && e.Conclusion != actions.ConclusionSuccess && e.Conclusion != "" {
				p.line(run.Name, e.Job, fmt.Sprintf("%s: %s", e.Step, e.Conclusion))
			}
		case "job":
			switch {
			case e.Text != "":
				p.line(run.Name, e.Job, e.Text)
			case e.Status == actions.StatusCompleted:
				p.line(run.Name, e.Job, "Job "+describe(e.Conclusion))
			}
		case "run":
			conclusion = e.Conclusion
		}
	}
	if conclusion == "" {
		p.line(run.Name, "", "The connection to github-local closed before the run finished. `stackyard github status` shows whether it's still running.")
	}
	return conclusion
}

// logLine turns a runner log line into what the terminal shows: group
// markers become the group's title, and the closing one is dropped.
func logLine(text string) (string, bool) {
	switch {
	case strings.HasPrefix(text, "##[endgroup]"):
		return "", false
	case strings.HasPrefix(text, "##[group]"):
		return "▸ " + strings.TrimPrefix(text, "##[group]"), true
	case strings.HasPrefix(text, "##[error]"):
		return "Error: " + strings.TrimPrefix(text, "##[error]"), true
	case strings.HasPrefix(text, "##[warning]"):
		return "Warning: " + strings.TrimPrefix(text, "##[warning]"), true
	}
	return text, true
}

func describe(conclusion string) string {
	switch conclusion {
	case actions.ConclusionSuccess:
		return "succeeded"
	case actions.ConclusionFailure:
		return "failed"
	case actions.ConclusionCancelled:
		return "was cancelled"
	case actions.ConclusionSkipped:
		return "was skipped"
	}
	return "didn't finish"
}

// printer writes whole lines from several runs' followers, each with its
// job's name (and its workflow's, when more than one runs).
type printer struct {
	mu     sync.Mutex
	w      io.Writer
	prefix bool
}

func (p *printer) line(workflow, job, text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var tag string
	switch {
	case p.prefix && job != "":
		tag = "[" + workflow + " / " + job + "] "
	case p.prefix:
		tag = "[" + workflow + "] "
	case job != "":
		tag = "[" + job + "] "
	}
	fmt.Fprintln(p.w, tag+text)
}
