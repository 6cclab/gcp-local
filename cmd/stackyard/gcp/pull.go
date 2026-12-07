package gcp

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/alloydb"
	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
	"github.com/6cclab/stackyard/pkg/gcp/bigtable"
	"github.com/6cclab/stackyard/pkg/gcp/cloudsql"
	"github.com/6cclab/stackyard/pkg/gcp/database"
	"github.com/6cclab/stackyard/pkg/gcp/datastore"
	"github.com/6cclab/stackyard/pkg/gcp/firebaseauth"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/redis"
	"github.com/6cclab/stackyard/pkg/gcp/spanner"
)

// pullItem is an image and the services that use it.
type pullItem struct {
	image    string
	services []string
}

// pullServices are the services that run Docker images, in the order pull
// fetches them, with each one's images: the defaults, or the ones the
// environment chooses.
var pullServices = []struct {
	name   string
	images func(getenv func(string) string) []string
}{
	{"functions", func(getenv func(string) string) []string {
		return []string{or(getenv(envFunctionsBuilder), containers.DefaultBuilder), containers.PackImage}
	}},
	{"firestore", func(getenv func(string) string) []string {
		return []string{or(getenv(envFirestoreImage), firestore.DefaultImage)}
	}},
	{"datastore", func(getenv func(string) string) []string {
		return []string{or(getenv(envDatastoreImage), datastore.DefaultImage)}
	}},
	{"database", func(getenv func(string) string) []string {
		return []string{or(getenv(envDatabaseImage), database.DefaultImage)}
	}},
	{"auth", func(getenv func(string) string) []string {
		return []string{or(getenv(envAuthImage), firebaseauth.DefaultImage)}
	}},
	{"bigtable", func(getenv func(string) string) []string {
		return []string{or(getenv(envBigtableImage), bigtable.DefaultImage)}
	}},
	{"spanner", func(getenv func(string) string) []string {
		return []string{or(getenv(envSpannerImage), spanner.DefaultImage)}
	}},
	{"bigquery", func(getenv func(string) string) []string {
		return []string{or(getenv(envBigQueryImage), bigquery.DefaultImage)}
	}},
	{"redis", func(func(string) string) []string { return []string{redis.DefaultImage} }},
	{"sql", func(func(string) string) []string { return cloudsql.PullImages }},
	{"alloydb", func(func(string) string) []string { return alloydb.PullImages }},
}

func or(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

// pullPlan lists the images to fetch for the named services (all of them
// when none are named), each once.
func pullPlan(only []string, getenv func(string) string) ([]pullItem, error) {
	var names []string
	for _, s := range pullServices {
		names = append(names, s.name)
	}
	for _, o := range only {
		if !slices.Contains(names, o) {
			return nil, fmt.Errorf("%s doesn't run Docker images. These do: %s", o, strings.Join(names, ", "))
		}
	}
	var plan []pullItem
	for _, s := range pullServices {
		if len(only) > 0 && !slices.Contains(only, s.name) {
			continue
		}
		for _, img := range s.images(getenv) {
			i := slices.IndexFunc(plan, func(p pullItem) bool { return p.image == img })
			if i < 0 {
				plan = append(plan, pullItem{image: img})
				i = len(plan) - 1
			}
			plan[i].services = append(plan[i].services, s.name)
		}
	}
	return plan, nil
}

func newPullCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pull [SERVICE...]",
		Short: "Fetch the Docker images services run, ahead of first use",
		Long: `Fetch the Docker images gcp-local's services run, so the first deploy or
emulator start doesn't wait for a download. Some are large: the emulator image
Firestore, Datastore and Bigtable share is about 1.5 GB. Name services to fetch
only theirs (functions, firestore, datastore, bigtable, spanner, bigquery, redis,
sql, alloydb).
Images already on this machine are skipped.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			plan, err := pullPlan(args, os.Getenv)
			if err != nil {
				return err
			}
			d := &containers.Docker{}
			if err := d.Available(cmd.Context()); err != nil {
				return err
			}
			var failed []string
			for _, p := range plan {
				fmt.Fprintf(out, "%s (%s) ... ", p.image, strings.Join(p.services, ", "))
				var log bytes.Buffer
				if err := d.Pull(cmd.Context(), p.image, &log); err != nil {
					fmt.Fprintf(out, "failed: %v\n", err)
					failed = append(failed, p.image)
					continue
				}
				fmt.Fprintln(out, "ready")
			}
			if len(failed) > 0 {
				return fmt.Errorf("%d of %d images couldn't be fetched: %s. Check that Docker can reach their registries, then run stackyard gcp pull again", len(failed), len(plan), strings.Join(failed, ", "))
			}
			return nil
		},
	}
}
