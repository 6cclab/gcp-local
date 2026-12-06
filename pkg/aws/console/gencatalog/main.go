// Command gencatalog writes pkg/aws/console/catalog.json: the resource types
// the console manages for each AWS service aws-local emulates. The shapes
// (what a request and a resource hold, with the docs) come from AWS's Smithy
// JSON models, github.com/aws/api-models-aws (Apache-2.0), pinned to a commit.
// Which operations make up a resource type is written by hand in types.txt,
// since the models list operations, not resources. Run it from the
// repository root:
//
//	go run ./pkg/aws/console/gencatalog
//
// The models are downloaded once into the user cache directory.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// commit pins the models. It is at least two weeks old (2026-11-17).
const commit = "00963cb6e3bd2cee061a279682a744bf54e544b2"

// services are the models to read, by aws-local's service name.
var services = []struct{ name, title, dir, version string }{
	{"s3", "S3", "s3", "2006-03-01"},
	{"acm", "Certificate Manager", "acm", "2015-12-08"},
	{"sqs", "SQS", "sqs", "2012-11-05"},
	{"sns", "SNS", "sns", "2010-03-31"},
	{"ses", "SES", "sesv2", "2019-09-27"},
	{"secretsmanager", "Secrets Manager", "secrets-manager", "2017-10-17"},
	{"ssm", "Systems Manager", "ssm", "2014-11-06"},
	{"kms", "KMS", "kms", "2014-11-01"},
	{"dynamodb", "DynamoDB", "dynamodb", "2012-08-10"},
	{"iam", "IAM", "iam", "2010-05-08"},
	{"logs", "CloudWatch Logs", "cloudwatch-logs", "2014-03-28"},
	{"cloudwatch", "CloudWatch", "cloudwatch", "2010-08-01"},
	{"events", "EventBridge", "eventbridge", "2015-10-07"},
	{"scheduler", "EventBridge Scheduler", "scheduler", "2021-06-30"},
	{"firehose", "Firehose", "firehose", "2015-08-04"},
	{"kinesis", "Kinesis", "kinesis", "2013-12-02"},
	{"lambda", "Lambda", "lambda", "2015-03-31"},
	{"states", "Step Functions", "sfn", "2016-11-23"},
	{"ec2", "EC2 and VPC", "ec2", "2016-11-15"},
	{"autoscaling", "EC2 Auto Scaling", "auto-scaling", "2011-01-01"},
	{"ecr", "ECR", "ecr", "2015-09-21"},
	{"eks", "EKS", "eks", "2017-11-01"},
	{"rds", "RDS", "rds", "2014-10-31"},
	{"ecs", "ECS", "ecs", "2014-11-13"},
	{"elasticache", "ElastiCache", "elasticache", "2015-02-02"},
	{"elasticloadbalancing", "Elastic Load Balancing", "elastic-load-balancing-v2", "2015-12-01"},
	{"cognito-idp", "Cognito user pools", "cognito-identity-provider", "2016-04-18"},
	{"cognito-identity", "Cognito identity pools", "cognito-identity", "2014-06-30"},
	{"apigateway", "API Gateway", "api-gateway", "2015-07-09"},
	{"cloudformation", "CloudFormation", "cloudformation", "2010-05-15"},
	{"apigatewayv2", "API Gateway HTTP APIs", "apigatewayv2", "2018-11-29"},
	{"route53", "Route 53", "route-53", "2013-04-01"},
	{"organizations", "Organizations", "organizations", "2016-11-28"},
	{"sso-admin", "IAM Identity Center", "sso-admin", "2020-07-20"},
	{"s3tables", "S3 Tables", "s3tables", "2018-05-10"},
	{"servicediscovery", "Cloud Map", "servicediscovery", "2017-03-14"},
}

// jsonNamed lists the models whose members are sent under another name
// (@jsonName): API Gateway's list outputs are "item", not "items". For these,
// members take their JSON names, which is what the service's table speaks.
var jsonNamed = map[string]bool{"api-gateway": true, "apigatewayv2": true}

// Catalog is what catalog.json holds, and what the console app reads
// (web/src/lib/catalog.ts).
type Catalog struct {
	Services []Service                    `json:"services"`
	Schemas  map[string]map[string]Schema `json:"schemas"`
}

type Service struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	Types []Type `json:"types"`
}

type Type struct {
	Key     string            `json:"key"`
	Name    string            `json:"name"`
	Parent  string            `json:"parent"`
	Schema  string            `json:"schema"`
	Items   string            `json:"items"`
	ID      string            `json:"id"`
	ItemID  string            `json:"itemId,omitempty"`
	Unwrap  string            `json:"unwrap,omitempty"`
	KV      bool              `json:"kv,omitempty"`
	Methods map[string]Method `json:"methods"`
}

// Method is one operation of a type.
type Method struct {
	Op       string          `json:"op"`
	Body     string          `json:"body,omitempty"`     // the input's shape
	Output   string          `json:"output,omitempty"`   // the output's shape
	TokenIn  string          `json:"tokenIn,omitempty"`  // list: the input member that takes a page token
	TokenOut string          `json:"tokenOut,omitempty"` // list: the output member that gives the next
	Defaults json.RawMessage `json:"defaults,omitempty"` // input members every call sets
}

// Schema is the part of JSON Schema the console reads.
type Schema struct {
	Type                 string            `json:"type,omitempty"`
	Description          string            `json:"description,omitempty"`
	Properties           map[string]Schema `json:"properties,omitempty"`
	Required             []string          `json:"required,omitempty"`
	Items                *Schema           `json:"items,omitempty"`
	AdditionalProperties *Schema           `json:"additionalProperties,omitempty"`
	Ref                  string            `json:"$ref,omitempty"`
	Enum                 []string          `json:"enum,omitempty"`
	Format               string            `json:"format,omitempty"`
}

// ---- Smithy ----

type shape struct {
	Type    string                     `json:"type"`
	Members map[string]member          `json:"members"`
	Member  *member                    `json:"member"`
	Key     *member                    `json:"key"`
	Value   *member                    `json:"value"`
	Input   *struct{ Target string }   `json:"input"`
	Output  *struct{ Target string }   `json:"output"`
	Traits  map[string]json.RawMessage `json:"traits"`
}

type member struct {
	Target string                     `json:"target"`
	Traits map[string]json.RawMessage `json:"traits"`
}

type model struct {
	ns     string // com.amazonaws.sqs
	shapes map[string]*shape
}

func load(dir, version string) *model {
	path := cached(dir, version)
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	var raw struct {
		Shapes map[string]*shape `json:"shapes"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		log.Fatalf("%s: %v", path, err)
	}
	m := &model{shapes: raw.Shapes}
	if jsonNamed[dir] {
		for _, s := range raw.Shapes {
			for name, mem := range s.Members {
				var alias string
				_ = json.Unmarshal(mem.Traits["smithy.api#jsonName"], &alias)
				if dir == "apigatewayv2" && alias == "" {
					alias = strings.ToLower(name[:1]) + name[1:]
				}
				if alias != "" && alias != name {
					delete(s.Members, name)
					s.Members[alias] = mem
				}
			}
		}
	}
	for id, s := range raw.Shapes {
		if s.Type == "service" {
			m.ns, _, _ = strings.Cut(id, "#")
		}
	}
	if dir == "ec2" {
		// The EC2 console projection flattens reservations into instances.
		result := raw.Shapes[m.ns+"#DescribeInstancesResult"]
		result.Members["Instances"] = member{Target: m.ns + "#InstanceList"}
	}
	return m
}

// cached downloads a model into the cache directory, once.
func cached(dir, version string) string {
	cache, err := os.UserCacheDir()
	if err != nil {
		log.Fatal(err)
	}
	path := filepath.Join(cache, "aws-local", "api-models", commit, dir+"-"+version+".json")
	if _, err := os.Stat(path); err == nil {
		return path
	}
	url := fmt.Sprintf("https://raw.githubusercontent.com/aws/api-models-aws/%s/models/%s/service/%s/%s-%s.json", commit, dir, version, dir, version)
	res, err := http.Get(url)
	if err != nil {
		log.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		log.Fatalf("%s: %s", url, res.Status)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := io.Copy(f, res.Body); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
	return path
}

func (m *model) op(name string) *shape {
	s := m.shapes[m.ns+"#"+name]
	if s == nil || s.Type != "operation" {
		log.Fatalf("%s has no operation %s", m.ns, name)
	}
	return s
}

func short(id string) string {
	_, s, _ := strings.Cut(id, "#")
	return s
}

func (m *model) get(id string) *shape {
	if strings.HasPrefix(id, "smithy.api#") {
		return &shape{Type: strings.ToLower(short(id))}
	}
	s := m.shapes[id]
	if s == nil {
		log.Fatalf("no shape %s", id)
	}
	return s
}

var (
	tags     = regexp.MustCompile(`<[^>]*>`)
	spaces   = regexp.MustCompile(`\s+`)
	required = "smithy.api#required"
)

// doc is a shape's or member's documentation as plain text.
func doc(traits map[string]json.RawMessage) string {
	raw, ok := traits["smithy.api#documentation"]
	if !ok {
		return ""
	}
	var s string
	json.Unmarshal(raw, &s)
	s = html.UnescapeString(tags.ReplaceAllString(s, " "))
	s = strings.TrimSpace(spaces.ReplaceAllString(s, " "))
	s = strings.ReplaceAll(s, " .", ".")
	s = strings.ReplaceAll(s, " ,", ",")
	if len(s) > 320 {
		cut := strings.LastIndex(s[:320], " ")
		s = s[:cut] + "…"
	}
	return s
}

// schemaCollector turns shapes into schemas, keeping the named structures
// (and unions) the ones it has seen refer to.
type schemaCollector struct {
	m    *model
	out  map[string]Schema
	todo []string
}

func (c *schemaCollector) ref(id string) string {
	name := short(id)
	if _, seen := c.out[name]; !seen {
		c.out[name] = Schema{} // placeholder, so a cycle ends
		c.todo = append(c.todo, id)
	}
	return name
}

func (c *schemaCollector) drain() {
	for len(c.todo) > 0 {
		id := c.todo[0]
		c.todo = c.todo[1:]
		c.out[short(id)] = c.structure(id)
	}
}

func (c *schemaCollector) structure(id string) Schema {
	s := c.m.get(id)
	out := Schema{Type: "object", Description: doc(s.Traits), Properties: map[string]Schema{}}
	for name, mem := range s.Members {
		p := c.of(mem.Target)
		if d := doc(mem.Traits); d != "" {
			p.Description = d
		}
		out.Properties[name] = p
		if _, ok := mem.Traits[required]; ok {
			out.Required = append(out.Required, name)
		}
	}
	sort.Strings(out.Required)
	return out
}

// of is the schema of a shape: structures by reference, the rest inline.
func (c *schemaCollector) of(id string) Schema {
	s := c.m.get(id)
	switch s.Type {
	case "structure", "union":
		return Schema{Ref: c.ref(id)}
	case "string":
		return Schema{Type: "string"}
	case "enum":
		var values []string
		for name, mem := range s.Members {
			v := name
			if raw, ok := mem.Traits["smithy.api#enumValue"]; ok {
				json.Unmarshal(raw, &v)
			}
			values = append(values, v)
		}
		sort.Strings(values)
		return Schema{Type: "string", Enum: values}
	case "integer", "long", "short", "byte", "intenum", "biginteger":
		return Schema{Type: "integer"}
	case "float", "double", "bigdecimal":
		return Schema{Type: "number"}
	case "boolean":
		return Schema{Type: "boolean"}
	case "timestamp":
		return Schema{Format: "timestamp"} // epoch seconds or text, by service: not checked
	case "blob":
		return Schema{Type: "string", Format: "byte"}
	case "list", "set":
		item := c.of(s.Member.Target)
		return Schema{Type: "array", Items: &item}
	case "map":
		v := c.of(s.Value.Target)
		return Schema{Type: "object", AdditionalProperties: &v}
	default: // document, and anything else: any JSON
		return Schema{}
	}
}

// ---- types.txt ----

type typeLine struct {
	service, key string
	kv           map[string]string
}

func readTypes(path string) []typeLine {
	f, err := os.Open(path)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	var out []typeLine
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			log.Fatalf("%s: %q needs a service, a type and settings", path, line)
		}
		t := typeLine{service: fields[0], key: fields[1], kv: map[string]string{}}
		for _, f := range fields[2:] {
			k, v, ok := strings.Cut(f, "=")
			if !ok {
				log.Fatalf("%s: %q: %q isn't key=value", path, line, f)
			}
			t.kv[k] = v
		}
		out = append(out, t)
	}
	return out
}

var methodKeys = []string{"list", "get", "create", "update", "delete"}

var tokenPairs = [][2]string{{"NextToken", "NextToken"}, {"nextToken", "nextToken"}, {"NextContinuationToken", "ContinuationToken"}, {"NextMarker", "Marker"}, {"Marker", "Marker"}}

func main() {
	types := readTypes("pkg/aws/console/types.txt")
	cat := Catalog{Schemas: map[string]map[string]Schema{}}
	for _, svc := range services {
		m := load(svc.dir, svc.version)
		sc := &schemaCollector{m: m, out: map[string]Schema{}}
		s := Service{Name: svc.name, Title: svc.title}
		for _, tl := range types {
			if tl.service != svc.name {
				continue
			}
			s.Types = append(s.Types, buildType(m, sc, tl))
		}
		if len(s.Types) == 0 {
			log.Fatalf("types.txt has nothing for %s", svc.name)
		}
		sc.drain()
		cat.Services = append(cat.Services, s)
		cat.Schemas[svc.name] = sc.out
	}
	for _, tl := range types {
		if !listed(tl.service) {
			log.Fatalf("types.txt: %s isn't a service gencatalog reads", tl.service)
		}
	}
	f, err := os.Create("pkg/aws/console/catalog.json")
	if err != nil {
		log.Fatal(err)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", " ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cat); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
}

func listed(service string) bool {
	for _, s := range services {
		if s.name == service {
			return true
		}
	}
	return false
}

func buildType(m *model, sc *schemaCollector, tl typeLine) Type {
	id, itemID, _ := strings.Cut(tl.kv["id"], ":")
	t := Type{Key: tl.key, Name: tl.key, Parent: tl.kv["parent"], Items: tl.kv["items"], ID: id, ItemID: itemID, Unwrap: tl.kv["unwrap"], KV: tl.kv["kv"] == "true", Methods: map[string]Method{}}
	if t.ID == "" || t.Items == "" || tl.kv["list"] == "" {
		log.Fatalf("%s %s needs list, items and id", tl.service, tl.key)
	}
	defaults := map[string]string{"list": "listbody", "get": "getbody", "delete": "delbody", "update": "updbody"}
	for _, k := range methodKeys {
		name := tl.kv[k]
		if name == "" {
			continue
		}
		op := m.op(name)
		meth := Method{Op: name}
		if op.Input != nil && op.Input.Target != "smithy.api#Unit" {
			meth.Body = short(op.Input.Target)
			sc.ref(op.Input.Target)
		}
		var out *shape
		if op.Output != nil && op.Output.Target != "smithy.api#Unit" {
			meth.Output = short(op.Output.Target)
			out = m.get(op.Output.Target)
		}
		if d := tl.kv[defaults[k]]; d != "" {
			if !json.Valid([]byte(d)) {
				log.Fatalf("%s %s: %s isn't JSON", tl.service, tl.key, d)
			}
			meth.Defaults = json.RawMessage(d)
		}
		switch k {
		case "list":
			if out == nil || out.Members[t.Items].Target == "" {
				log.Fatalf("%s %s: %s's output has no member %s", tl.service, tl.key, name, t.Items)
			}
			meth.TokenIn, meth.TokenOut = pageMembers(m, op, out, tl.kv["page"])
			if tl.service == "route53" && name == "ListResourceRecordSets" {
				// The JSON console binds the compound start key to a single token.
				meth.TokenIn, meth.TokenOut = "NextToken", "NextToken"
			}
		case "get":
			if out == nil {
				log.Fatalf("%s %s: %s has no output", tl.service, tl.key, name)
			}
			t.Schema = meth.Output
			if t.Unwrap != "" {
				w, ok := out.Members[t.Unwrap]
				if !ok {
					log.Fatalf("%s %s: %s's output has no member %s", tl.service, tl.key, name, t.Unwrap)
				}
				target := w.Target
				if list := m.get(target); list.Type == "list" {
					target = list.Member.Target
				}
				t.Schema = short(target)
				sc.ref(target)
			}
			sc.ref(op.Output.Target)
		}
		t.Methods[k] = meth
	}
	if t.Schema == "" { // no get: the list's item is the resource
		listOut := m.get(m.op(tl.kv["list"]).Output.Target)
		target := m.get(listOut.Members[t.Items].Target).Member.Target
		if m.get(target).Type == "structure" {
			t.Schema = short(target)
			sc.ref(target)
		}
	}
	return t
}

// pageMembers finds the list's paging: the input member that takes a token
// and the output member that gives the next one.
func pageMembers(m *model, op, out *shape, override string) (in, outName string) {
	input := m.get(op.Input.Target)
	if override != "" {
		o, i, _ := strings.Cut(override, ":")
		if _, ok := out.Members[o]; !ok {
			log.Fatalf("page=%s: output has no %s", override, o)
		}
		if _, ok := input.Members[i]; !ok {
			log.Fatalf("page=%s: input has no %s", override, i)
		}
		return i, o
	}
	for _, p := range tokenPairs {
		_, haveOut := out.Members[p[0]]
		_, haveIn := input.Members[p[1]]
		if haveOut && haveIn {
			return p[1], p[0]
		}
	}
	return "", ""
}
