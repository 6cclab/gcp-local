package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	executions "cloud.google.com/go/workflows/executions/apiv1"
	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// checkWorkflows runs an execution of the workflow Terraform deployed,
// through Google's Executions client, and reads what it did: its result,
// the object it archived over HTTP and the message it published through the
// Pub/Sub connector.
func checkWorkflows(t *testing.T, base int, output func(name string) string) {
	ctx := context.Background()
	conn, err := grpc.NewClient(fmt.Sprintf("localhost:%d", base+portIndex("workflows")), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client, err := executions.NewClient(ctx, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	workflow := output("workflow")
	ex, err := client.CreateExecution(ctx, &executionspb.CreateExecutionRequest{
		Parent:    workflow,
		Execution: &executionspb.Execution{Argument: `{"id": 7, "item": "book"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	backstop := time.Now().Add(time.Minute)
	for ex.State == executionspb.Execution_ACTIVE {
		if time.Now().After(backstop) {
			t.Fatalf("execution still active after a minute: %v", ex)
		}
		time.Sleep(50 * time.Millisecond) // polling for the outcome; the backstop above bounds it
		if ex, err = client.GetExecution(ctx, &executionspb.GetExecutionRequest{Name: ex.Name}); err != nil {
			t.Fatal(err)
		}
	}
	if ex.State != executionspb.Execution_SUCCEEDED || ex.Result != `{"archived":true,"id":7,"messages":1}` {
		t.Fatalf("execution %v: result %q, error %v", ex.State, ex.Result, ex.Error)
	}

	archived := fmt.Sprintf("http://localhost:%d/storage/v1/b/my-project-order-archive/o/latest.json?alt=media", base+1)
	if got := waitForObject(t, archived); got != `{"id":7,"item":"book"}` {
		t.Errorf("archived order: %s", got)
	}
	pull := fmt.Sprintf("http://localhost:%d/v1/projects/my-project/subscriptions/order-audit:pull", base+portIndex("pubsub"))
	res, err := http.Post(pull, "application/json", strings.NewReader(`{"maxMessages":1}`))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ReceivedMessages []struct{ Message struct{ Data string } }
	}
	json.NewDecoder(res.Body).Decode(&got)
	res.Body.Close()
	if len(got.ReceivedMessages) != 1 {
		t.Fatalf("pull: %+v", got)
	}
	if data, _ := base64.StdEncoding.DecodeString(got.ReceivedMessages[0].Message.Data); string(data) != `{"id":7,"item":"book"}` {
		t.Errorf("announced order: %s", data)
	}
}
