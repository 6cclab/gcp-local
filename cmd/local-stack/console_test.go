package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// The console's catalog against the real services: every resource type it
// lists is served (not 501), so no list in the UI is a dead end. A
// top-level list answers 200; a nested one may answer 404 for its made-up
// parent, as long as a service (not a missing route) said so.
func TestConsoleCatalogListsAreServed(t *testing.T) {
	s := newStack(t, 4)
	s.start()
	defer s.stop()
	api := fmt.Sprintf("http://localhost:%d/_local-stack/api/v1/", s.base)

	if code, body := httpGet(t, fmt.Sprintf("http://localhost:%d/_local-stack/projects/my-project/pubsub", s.base)); code != 200 || !strings.Contains(body, `<div id="root">`) {
		t.Fatalf("the console's page: %d %.200s", code, body)
	}
	var cat struct {
		Services []struct {
			Name  string
			Types []struct {
				Key, Parent string
				Methods     map[string]struct {
					Path  string
					Query []struct {
						Name     string
						Required bool
					}
				}
			}
		}
	}
	code, body := httpGet(t, api+"catalog")
	if code != 200 || json.Unmarshal([]byte(body), &cat) != nil {
		t.Fatalf("catalog: %d", code)
	}
	param := regexp.MustCompile(`\{(\w+)\}`)
	n := 0
	for _, svc := range cat.Services {
		for _, typ := range svc.Types {
			n++
			list := typ.Methods["list"]
			path := param.ReplaceAllStringFunc(list.Path, func(m string) string {
				switch m[1 : len(m)-1] {
				case "projectsId", "project", "projectId":
					return "my-project"
				case "locationsId", "location", "region":
					return "europe-west1"
				case "zone":
					return "europe-west1-b"
				}
				return "nope"
			})
			for _, q := range list.Query {
				if q.Required && (q.Name == "project" || q.Name == "projectId") {
					path += "?" + q.Name + "=my-project"
				}
			}
			code, body := httpGet(t, api+"proxy/"+svc.Name+path)
			served := code == 200 || typ.Parent != "" && (code == 404 || code == 400) && strings.Contains(body, "message")
			if !served {
				t.Errorf("%s %s: GET %s answered %d %.160s", svc.Name, typ.Key, path, code, body)
			}
		}
	}
	if n < 70 {
		t.Errorf("the catalog has %d types; collections.txt lists more", n)
	}
}

func httpGet(t *testing.T, url string) (int, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}
