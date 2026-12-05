package console_test

import (
	"net/http"
	"testing"
)

func TestECSConsoleDescribe(t *testing.T) {
	_, handler, _ := open(t)
	status, _ := call(t, handler, "", "ecs", "CreateCluster", `{"clusterName":"demo"}`)
	if status != http.StatusOK {
		t.Fatalf("CreateCluster returned %d", status)
	}
	status, out := call(t, handler, "", "ecs", "DescribeClusters", `{"cluster":"demo"}`)
	cluster, ok := out["clusters"].(map[string]any)
	if status != http.StatusOK || !ok || cluster["clusterName"] != "demo" {
		t.Fatalf("DescribeClusters: %d %v", status, out)
	}
	status, out = call(t, handler, "", "ecs", "DescribeClusters", `{"clusters":["demo"]}`)
	if clusters, ok := out["clusters"].([]any); status != http.StatusOK || !ok || len(clusters) != 1 {
		t.Fatalf("DescribeClusters with array input: %d %v", status, out)
	}
}
