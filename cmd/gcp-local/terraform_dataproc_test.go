package main

import (
	"context"
	"io"
	"strings"
	"testing"

	storage "cloud.google.com/go/storage"
	"fmt"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

func init() {
	examples = append(examples, example{
		dir: "dataproc", files: []string{"main.tf"}, resources: 10, docker: true,
		imports: []importCheck{
			// The Google provider does not support importing Dataproc clusters.
			{"google_dataproc_autoscaling_policy.workers", "projects/my-project/locations/europe-west1/autoscalingPolicies/example-workers", []string{"example-workers", "30s"}},
			{"google_dataproc_workflow_template.example", "projects/my-project/locations/europe-west1/workflowTemplates/example-workflow", []string{"example-workflow", "second"}},
		},
		afterApply: checkDataproc,
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/regions/europe-west1/clusters", base+portIndex("dataproc"))
		},
		listKey: "clusters",
	})
}

func checkDataproc(t *testing.T, base int, _ func(string) string) {
	ctx := context.Background()
	client, err := storage.NewClient(ctx, option.WithEndpoint(fmt.Sprintf("http://localhost:%d/storage/v1/", base+1)), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	bucket := client.Bucket("my-project-dataproc-example")
	objects := bucket.Objects(ctx, &storage.Query{Prefix: "word-count/part-"})
	var counts strings.Builder
	for {
		object, err := objects.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		reader, err := bucket.Object(object.Name).NewReader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(&counts, reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []string{`"word":"blue","count":2`, `"word":"red","count":2`, `"word":"green","count":1`} {
		if !strings.Contains(counts.String(), row) {
			t.Errorf("word count %q missing %q", counts.String(), row)
		}
	}
}
