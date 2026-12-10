package gcp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/gcp/compute"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func newStatusCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether gcp-local is running, and its settings",
		Long: `Show whether gcp-local is running, and its settings. Exits with status 3
when it isn't running, so scripts can wait for it:

  until stackyard gcp status >/dev/null; do sleep 1; done`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			cfg, err := gcplocal.LoadConfig(*configPath)
			if err != nil {
				return err
			}
			rs, err := readRunState()
			if err != nil {
				return fmt.Errorf("read %s: %w", runStatePath(), err)
			}

			if rs.running() {
				fmt.Fprintf(out, "gcp-local is running (pid %d).\n\n", rs.PID)
				for _, s := range rs.Services {
					state := "not responding"
					if h, ok := probe(s.URL); ok && h.PID == rs.PID {
						state = "ok"
					}
					fmt.Fprintf(out, "  %-14s %-28s %s\n", s.Name, s.URL, state)
				}
				fmt.Fprintln(out)
				if lbs := loadBalancers(rs.URL("compute")); len(lbs) > 0 {
					fmt.Fprintln(out, "Load balancers:")
					for _, lb := range lbs {
						fmt.Fprintf(out, "  %-28s %s", lb.Project+"/"+lb.ForwardingRule, lb.URL)
						if lb.InternalURL != "" {
							fmt.Fprintf(out, "  (containers: %s)", lb.InternalURL)
						}
						fmt.Fprintln(out)
					}
					fmt.Fprintln(out)
				}
			} else {
				fmt.Fprint(out, "gcp-local isn't running. Start it with `stackyard gcp start`.\n\n")
				if names := leftovers(cmd.Context(), cfg.StateDir); len(names) > 0 {
					fmt.Fprintf(out, "A killed gcp-local left %d %s running (%s). `stackyard gcp stop` removes them, as the next start does.\n\n",
						len(names), containersNoun(len(names)), strings.Join(names, ", "))
				}
			}
			fmt.Fprintf(out, "Default project: %s\n", cfg.DefaultProject)
			fmt.Fprintf(out, "State:           %s\n", cfg.StateDir)
			fmt.Fprintf(out, "Config:          %s\n", *configPath)
			if cfg.IAM.Enforce {
				fmt.Fprintf(out, "IAM:             enforced (callers send Authorization: Bearer gcp-local:user:EMAIL)\n")
			} else {
				fmt.Fprintf(out, "IAM:             not enforced\n")
			}
			if !rs.running() {
				return exitCode(statusNotRunning)
			}
			return nil
		},
	}
}

// loadBalancers lists the running load balancers, from the compute port.
func loadBalancers(computeURL string) []compute.LoadBalancer {
	if computeURL == "" {
		return nil
	}
	res, err := healthClient.Get(computeURL + "/_gcp-local/load-balancers")
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	var list struct{ LoadBalancers []compute.LoadBalancer }
	json.NewDecoder(res.Body).Decode(&list)
	return list.LoadBalancers
}

// statusNotRunning is status's exit code when gcp-local isn't running (the
// LSB code for "program is not running"; 1 stays for errors).
const statusNotRunning = 3
