package gateway

import (
	"context"
	"net/http/httptest"
	"testing"

	"google.golang.org/api/option"
	"google.golang.org/api/runtimeconfig/v1beta1"
)

func TestRuntimeConfigClient(t *testing.T) {
	g := New(t.TempDir())
	defer g.Close()
	srv := httptest.NewServer(g.RuntimeConfigHandler())
	defer srv.Close()
	api, err := runtimeconfig.NewService(context.Background(), option.WithEndpoint(srv.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	const project = "projects/my-project"
	const root = project + "/configs/example"
	const name = root + "/variables/nested/greeting"
	if _, err := api.Projects.Configs.Create(project, &runtimeconfig.RuntimeConfig{Name: root}).Do(); err != nil {
		t.Fatal(err)
	}
	configs, err := api.Projects.Configs.List(project).Do()
	if err != nil || len(configs.Configs) != 1 {
		t.Fatalf("configs: %v %v", configs, err)
	}
	vars := api.Projects.Configs.Variables
	if _, err := vars.Create(root, &runtimeconfig.Variable{Name: name, Text: "first"}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := vars.Update(name, &runtimeconfig.Variable{Name: name, Text: "hello"}).Do(); err != nil {
		t.Fatal(err)
	}
	item, err := vars.Get(name).Do()
	if err != nil || item.Text != "hello" {
		t.Fatalf("variable: %v %v", item, err)
	}
	items, err := vars.List(root).Do()
	if err != nil || len(items.Variables) != 1 {
		t.Fatalf("variables: %v %v", items, err)
	}
	config, err := g.RuntimeConfig("my-project")
	if err != nil || config["example"].(map[string]any)["nested"].(map[string]any)["greeting"] != "hello" {
		t.Fatalf("config: %v %v", config, err)
	}
	if _, err := vars.Delete(root + "/variables/nested").Recursive(true).Do(); err != nil {
		t.Fatal(err)
	}
	items, err = vars.List(root).Do()
	if err != nil || len(items.Variables) != 0 {
		t.Fatalf("recursive delete: %v %v", items, err)
	}
}
