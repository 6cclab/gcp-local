// Command gencatalog writes pkg/gcp/console/catalog.json: the resource types the
// console manages, read from the Google discovery documents that ship with
// google.golang.org/api, kept to the collections listed in collections.txt
// (the ones gcp-local serves; `go run ./pkg/gcp/console/gencatalog -all` lists
// every candidate instead). Run it from the repository root:
//
//	go run ./pkg/gcp/console/gencatalog
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// apis are the discovery documents, by gcp-local service.
var apis = []struct{ service, title, doc string }{
	{"storage", "Cloud Storage", "storage/v1"},
	{"pubsub", "Pub/Sub", "pubsub/v1"},
	{"functions", "Cloud Run functions", "cloudfunctions/v2"},
	{"iam", "IAM", "iam/v1"},
	{"secretmanager", "Secret Manager", "secretmanager/v1"},
	{"run", "Cloud Run", "run/v2"},
	{"firestore", "Firestore", "firestore/v1"},
	{"compute", "Compute Engine", "compute/v1"},
	{"tasks", "Cloud Tasks", "cloudtasks/v2"},
	{"scheduler", "Cloud Scheduler", "cloudscheduler/v1"},
	{"kms", "Cloud KMS", "cloudkms/v1"},
	{"artifactregistry", "Artifact Registry", "artifactregistry/v1"},
	{"eventarc", "Eventarc", "eventarc/v1"},
	{"logging", "Cloud Logging", "logging/v2"},
	{"monitoring", "Cloud Monitoring", "monitoring/v3"},
	{"dns", "Cloud DNS", "dns/v1"},
	{"redis", "Memorystore for Redis", "redis/v1"},
	{"sql", "Cloud SQL", "sqladmin/v1beta4"},
	{"spanner", "Spanner", "spanner/v1"},
	{"bigtable", "Bigtable", "bigtableadmin/v2"},
	{"datastore", "Datastore", "datastore/v1"},
	{"bigquery", "BigQuery", "bigquery/v2"},
	{"workflows", "Workflows", "workflows/v1"},
	{"workflows", "Workflows", "workflowexecutions/v1"}, // the same port serves both APIs
	{"alloydb", "AlloyDB", "alloydb/v1"},
	{"billing", "Cloud Billing", "cloudbilling/v1"},
	{"billing", "Cloud Billing", "billingbudgets/v1"},
}

type discovery struct {
	ServicePath string                     `json:"servicePath"`
	Resources   map[string]*dResource      `json:"resources"`
	Schemas     map[string]json.RawMessage `json:"schemas"`
}

type dResource struct {
	Methods   map[string]*dMethod   `json:"methods"`
	Resources map[string]*dResource `json:"resources"`
}

type dMethod struct {
	HTTPMethod string            `json:"httpMethod"`
	Path       string            `json:"path"`
	FlatPath   string            `json:"flatPath"`
	Parameters map[string]dParam `json:"parameters"`
	Request    *struct {
		Ref string `json:"$ref"`
	} `json:"request"`
	Response *struct {
		Ref string `json:"$ref"`
	} `json:"response"`
}

type dParam struct {
	Location    string `json:"location"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
	Type        string `json:"type"`
}

// Catalog is what catalog.json holds.
type Catalog struct {
	Services []Service                             `json:"services"`
	Schemas  map[string]map[string]json.RawMessage `json:"schemas"` // service -> schema name -> schema
}

type Service struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	Types []Type `json:"types"`
}

// Type is one collection: a resource kind with a list method.
type Type struct {
	Key    string `json:"key"`    // discovery resource path, e.g. projects.topics
	Name   string `json:"name"`   // last part, e.g. topics
	Parent string `json:"parent"` // key of the type it lives under, or ""
	Schema string `json:"schema"` // the resource's schema name
	Items  string `json:"items"`  // the list response field holding the resources
	// Methods by name (list, get, create, insert, patch, update, delete, …).
	Methods map[string]Method `json:"methods"`
}

type Method struct {
	HTTP  string  `json:"http"`
	Path  string  `json:"path"` // with {param} placeholders, rooted at /
	Query []Query `json:"query,omitempty"`
	Body  string  `json:"body,omitempty"` // request schema
}

type Query struct {
	Name        string `json:"name"`
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
}

// listedMethods are the standard methods a type keeps.
var listedMethods = map[string]bool{"list": true, "get": true, "create": true, "insert": true, "patch": true, "update": true, "delete": true}

var paramRef = regexp.MustCompile(`\{\+?([A-Za-z0-9_]+)\}`)

func main() {
	all := flag.Bool("all", false, "list every candidate collection key, one per line, instead of writing the catalog")
	flag.Parse()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "google.golang.org/api").Output()
	if err != nil {
		log.Fatalf("find google.golang.org/api: %v", err)
	}
	root := strings.TrimSpace(string(out))
	keep := map[string]bool{}
	if !*all {
		keep = readAllowList("pkg/gcp/console/collections.txt")
	}

	cat := Catalog{Schemas: map[string]map[string]json.RawMessage{}}
	for _, a := range apis {
		matches, _ := filepath.Glob(filepath.Join(root, a.doc, "*-api.json"))
		if len(matches) != 1 {
			log.Fatalf("%s: no discovery document", a.doc)
		}
		data, err := os.ReadFile(matches[0])
		if err != nil {
			log.Fatal(err)
		}
		var d discovery
		if err := json.Unmarshal(data, &d); err != nil {
			log.Fatalf("%s: %v", a.doc, err)
		}
		svc := Service{Name: a.service, Title: a.title}
		var walk func(prefix string, res map[string]*dResource, parent string)
		walk = func(prefix string, res map[string]*dResource, parent string) {
			for _, name := range sortedKeys(res) {
				r := res[name]
				key := prefix + name
				next := parent
				if list := r.Methods["list"]; list != nil {
					t := buildType(d, key, name, parent, r)
					if *all {
						fmt.Printf("%s %s %s %s\n", a.service, key, t.Methods["list"].HTTP, t.Methods["list"].Path)
					} else if keep[a.service+" "+key] {
						svc.Types = append(svc.Types, t)
						next = key
					}
				}
				walk(key+".", r.Resources, next)
			}
		}
		walk("", d.Resources, "")
		if *all || len(svc.Types) == 0 {
			continue
		}
		schemas := reachableSchemas(d.Schemas, svc.Types)
		// A second document for a service (Workflows' executions) adds its
		// types and schemas to the first's.
		if i := slices.IndexFunc(cat.Services, func(s Service) bool { return s.Name == a.service }); i >= 0 {
			cat.Services[i].Types = append(cat.Services[i].Types, svc.Types...)
			inferParents(cat.Services[i].Types)
			for k, v := range schemas {
				cat.Schemas[a.service][k] = v
			}
			continue
		}
		inferParents(svc.Types)
		cat.Services = append(cat.Services, svc)
		cat.Schemas[a.service] = schemas
	}
	if *all {
		return
	}
	for k := range keep {
		if !found(cat, k) {
			log.Fatalf("collections.txt lists %q, which no discovery document has", k)
		}
	}
	f, err := os.Create("pkg/gcp/console/catalog.json")
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", " ")
	if err := enc.Encode(cat); err != nil {
		log.Fatal(err)
	}
}

// inferParents sets the parent of types the discovery document doesn't
// nest (Cloud Storage, Cloud SQL and Cloud DNS list every resource at the
// top): the type whose get path is the longest prefix of the type's list
// path, as buckets' /b/{bucket} is of objects' /b/{bucket}/o.
func inferParents(types []Type) {
	for i := range types {
		if types[i].Parent != "" {
			continue
		}
		list := types[i].Methods["list"].Path
		best := ""
		for _, o := range types {
			get, ok := o.Methods["get"]
			if !ok || o.Key == types[i].Key || !strings.HasPrefix(list, get.Path+"/") {
				continue
			}
			if len(get.Path) > len(best) {
				best, types[i].Parent = get.Path, o.Key
			}
		}
	}
}

func buildType(d discovery, key, name, parent string, r *dResource) Type {
	t := Type{Key: key, Name: name, Parent: parent, Methods: map[string]Method{}}
	for mname, m := range r.Methods {
		if !listedMethods[mname] {
			continue
		}
		path := m.FlatPath
		if path == "" {
			path = m.Path
		}
		// Monitoring v3's services take any parent ("projects/P" in
		// practice), which its flat path renders as two version-named
		// segments.
		path = strings.Replace(path, "{v3Id}/{v3Id1}", "projects/{projectsId}", 1)
		method := Method{HTTP: m.HTTPMethod, Path: "/" + d.ServicePath + paramRef.ReplaceAllString(path, "{$1}")}
		inPath := map[string]bool{}
		for _, p := range paramRef.FindAllStringSubmatch(path, -1) {
			inPath[p[1]] = true
		}
		for _, pname := range sortedKeys(m.Parameters) {
			p := m.Parameters[pname]
			// Some documents say "Required." in the description only.
			required := p.Required || strings.HasPrefix(strings.TrimSpace(p.Description), "Required")
			if p.Location == "query" && !inPath[pname] && (required || mname == "create" || mname == "insert" || pname == "updateMask") {
				method.Query = append(method.Query, Query{Name: pname, Required: required, Description: firstSentence(p.Description)})
			}
		}
		if m.Request != nil {
			method.Body = m.Request.Ref
		}
		t.Methods[mname] = method
	}
	if get := r.Methods["get"]; get != nil && get.Response != nil {
		t.Schema = get.Response.Ref
	}
	if list := r.Methods["list"]; list != nil && list.Response != nil {
		t.Items = itemsField(d.Schemas[list.Response.Ref], t.Schema)
		if t.Schema == "" {
			t.Schema = itemSchema(d.Schemas[list.Response.Ref], t.Items)
		}
	}
	return t
}

// itemsField is the list response's array field: the one of the resource's
// schema if there is one, else the first array of objects (BigQuery's
// describe their items inline, not by reference).
func itemsField(raw json.RawMessage, schema string) string {
	var s struct {
		Properties map[string]struct {
			Type  string `json:"type"`
			Items *struct {
				Ref  string `json:"$ref"`
				Type string `json:"type"`
			} `json:"items"`
		} `json:"properties"`
	}
	json.Unmarshal(raw, &s)
	first := ""
	for _, name := range sortedKeys(s.Properties) {
		p := s.Properties[name]
		if p.Type != "array" || p.Items == nil || (p.Items.Ref == "" && p.Items.Type != "object") {
			continue
		}
		if p.Items.Ref == schema {
			return name
		}
		if first == "" {
			first = name
		}
	}
	return first
}

func itemSchema(raw json.RawMessage, field string) string {
	var s struct {
		Properties map[string]struct {
			Items *struct {
				Ref string `json:"$ref"`
			} `json:"items"`
		} `json:"properties"`
	}
	json.Unmarshal(raw, &s)
	if p, ok := s.Properties[field]; ok && p.Items != nil {
		return p.Items.Ref
	}
	return ""
}

// reachableSchemas are the schemas the types use, with every schema they
// refer to, so the editor can describe nested fields.
func reachableSchemas(all map[string]json.RawMessage, types []Type) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	var visit func(name string)
	visit = func(name string) {
		if name == "" || out[name] != nil || all[name] == nil {
			return
		}
		out[name] = all[name]
		var walk func(v any)
		walk = func(v any) {
			switch x := v.(type) {
			case map[string]any:
				if ref, ok := x["$ref"].(string); ok {
					visit(ref)
				}
				for _, e := range x {
					walk(e)
				}
			case []any:
				for _, e := range x {
					walk(e)
				}
			}
		}
		var parsed any
		json.Unmarshal(all[name], &parsed)
		walk(parsed)
	}
	for _, t := range types {
		visit(t.Schema)
		for _, m := range t.Methods {
			visit(m.Body)
		}
	}
	return out
}

func readAllowList(path string) map[string]bool {
	f, err := os.Open(path)
	if err != nil {
		log.Fatalf("read %s: %v", path, err)
	}
	defer f.Close()
	keep := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			log.Fatalf("%s: %q: want SERVICE KEY", path, line)
		}
		keep[fields[0]+" "+fields[1]] = true
	}
	return keep
}

func found(cat Catalog, key string) bool {
	service, k, _ := strings.Cut(key, " ")
	for _, s := range cat.Services {
		for _, t := range s.Types {
			if s.Name == service && t.Key == k {
				return true
			}
		}
	}
	return false
}

func firstSentence(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if i := strings.Index(s, ". "); i >= 0 {
		return s[:i+1]
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
