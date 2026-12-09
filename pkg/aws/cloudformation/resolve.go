package cloudformation

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// parsed is a template as the stack stores it: the body the caller sent, the
// body after its transforms ran (empty when it has none) and the result.
type parsed struct {
	Body, Processed string
	Template        *template.Template
}

// parse reads a template and runs its transforms. The values are the stack's
// parameter values, which Fn::ForEach collections and policies can read.
func (s *Service) parse(ctx context.Context, body, location string, values map[string]string, stackName string) (parsed, error) {
	body, err := s.templateBody(ctx, body, location)
	if err != nil {
		return parsed{}, err
	}
	return s.parseBody(ctx, body, values, stackName)
}

func (s *Service) parseBody(ctx context.Context, body string, values map[string]string, stackName string) (parsed, error) {
	c := protocol.CallerFrom(ctx)
	processed, err := template.Transform(body, template.TransformOptions{
		Fetch:  func(location string) (string, error) { return s.includeSnippet(ctx, location) },
		Values: values,
		SSM:    func(name string) (string, error) { return s.ssm(ctx, name, false) },
		Pseudo: template.Object{"AWS::AccountId": c.Account, "AWS::Region": c.Region, "AWS::StackName": stackName},
		Macro:  func(name string, call template.MacroCall) (any, error) { return s.macro(ctx, name, call) },
	})
	if err != nil {
		return parsed{}, invalid("%s", err)
	}
	source := body
	if processed != "" {
		source = processed
	}
	t, err := template.Parse(source)
	if err != nil {
		return parsed{}, invalid("%s", err)
	}
	return parsed{body, processed, t}, nil
}

// includeSnippet reads the object an AWS::Include location (s3://bucket/key) names.
func (s *Service) includeSnippet(ctx context.Context, location string) (string, error) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(location, "s3://"), "/")
	if bucket == "" || key == "" {
		return "", fmt.Errorf("%s isn't of the form s3://bucket/key", location)
	}
	return s.readObject(ctx, bucket, key, "")
}

func (s *Service) readObject(ctx context.Context, bucket, key, version string) (string, error) {
	out, err := s.client.Call(ctx, "s3", "GetObject", providers.Object{"Bucket": bucket, "Key": key, "VersionId": version})
	if err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(template.String(out["Body"]))
	return string(data), err
}

func (s *Service) templateBody(ctx context.Context, body, location string) (string, error) {
	if body != "" && location != "" || body == "" && location == "" {
		return "", invalid("Specify exactly one of TemplateBody and TemplateURL")
	}
	if body != "" {
		return body, nil
	}
	bucket, key, version, err := s.localObject(location)
	if err != nil {
		return "", err
	}
	object, err := s.readObject(ctx, bucket, key, version)
	if err != nil {
		return "", invalid("Could not read template from S3: %s", err)
	}
	return object, nil
}

// localObject names the local S3 object an https URL points at, in any of
// the forms S3 serves: path style, virtual-hosted style and the edge's host.
func (s *Service) localObject(location string) (bucket, key, version string, err error) {
	u, err := url.Parse(location)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" {
		return "", "", "", invalid("Invalid TemplateURL")
	}
	host := strings.ToLower(u.Hostname())
	path := strings.TrimPrefix(u.Path, "/")
	key = path
	edge := ""
	if s.endpoint != nil {
		if endpoint, err := url.Parse(s.endpoint()); err == nil {
			edge = strings.ToLower(endpoint.Hostname())
		}
	}
	switch {
	case strings.HasSuffix(host, ".s3.amazonaws.com"):
		bucket = strings.TrimSuffix(host, ".s3.amazonaws.com")
	case host == "s3.amazonaws.com", host == edge, host == "localhost", host == "127.0.0.1", host == "::1", host == "s3.localhost":
		bucket, key, _ = strings.Cut(path, "/")
	case strings.HasSuffix(host, ".s3.localhost"):
		bucket = strings.TrimSuffix(host, ".s3.localhost")
	case edge != "" && strings.HasSuffix(host, "."+edge):
		bucket = strings.TrimSuffix(strings.TrimSuffix(host, "."+edge), ".s3")
	}
	if bucket == "" || key == "" {
		return "", "", "", invalid("TemplateURL must reference a local S3 object")
	}
	return bucket, key, u.Query().Get("versionId"), nil
}

func (s *Service) ssm(ctx context.Context, key string, decrypt bool) (string, error) {
	out, err := s.client.Call(ctx, "ssm", "GetParameter", providers.Object{"Name": key, "WithDecryption": decrypt})
	if err != nil {
		return "", err
	}
	v, _ := out["Parameter"].(providers.Object)
	return template.String(v["Value"]), nil
}

func (s *Service) dynamic(ctx context.Context, kind, key string) (string, error) {
	switch kind {
	case "ssm", "ssm-secure":
		return s.ssm(ctx, key, kind == "ssm-secure")
	case "secretsmanager":
		id, selector, hasSelector := strings.Cut(key, ":SecretString")
		in := providers.Object{"SecretId": id}
		var field, stage, version string
		if hasSelector && selector != "" {
			if !strings.HasPrefix(selector, ":") {
				return "", fmt.Errorf("invalid Secrets Manager reference")
			}
			parts := strings.Split(strings.TrimPrefix(selector, ":"), ":")
			if len(parts) > 3 {
				return "", fmt.Errorf("invalid Secrets Manager reference")
			}
			field = parts[0]
			if len(parts) > 1 {
				stage = parts[1]
			}
			if len(parts) > 2 {
				version = parts[2]
			}
		}
		if stage != "" {
			in["VersionStage"] = stage
		}
		if version != "" {
			in["VersionId"] = version
		}
		out, err := s.client.Call(ctx, "secretsmanager", "GetSecretValue", in)
		if err != nil {
			return "", err
		}
		value := template.String(out["SecretString"])
		if field == "" {
			return value, nil
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(value), &fields); err != nil {
			return "", err
		}
		if v, ok := fields[field]; ok {
			return template.String(v), nil
		}
		return "", fmt.Errorf("Secrets Manager reference field %s does not exist", field)
	default:
		return "", fmt.Errorf("unsupported dynamic reference type %s", kind)
	}
}

type export struct{ ExportingStackId, Name, Value string }
type exportsResult struct{ Exports []export }
type importsResult struct{ Imports []string }
type importsInput struct{ ExportName string }

func (s *Service) registerExports() {
	protocol.Register(s.table, "ListExports", s.listExports)
	protocol.Register(s.table, "ListImports", s.listImports)
}

func exports(records []*record, except string) map[string]export {
	result := map[string]export{}
	for _, r := range records {
		if r.View.StackId == except || r.View.StackStatus == "DELETE_COMPLETE" {
			continue
		}
		for _, o := range r.View.Outputs {
			if o.ExportName != "" {
				result[o.ExportName] = export{r.View.StackId, o.ExportName, o.OutputValue}
			}
		}
	}
	return result
}

func importers(records []*record, name, except string) []string {
	var result []string
	for _, r := range records {
		if r.View.StackId == except || r.View.StackStatus == "DELETE_COMPLETE" {
			continue
		}
		if _, ok := r.Revision.Imports[name]; ok {
			result = append(result, r.View.StackName)
		}
	}
	return result
}

func checkExports(records []*record, r *record, outputs []output) error {
	others := exports(records, r.View.StackId)
	next := map[string]string{}
	for _, o := range outputs {
		if o.ExportName == "" {
			continue
		}
		if existing, ok := others[o.ExportName]; ok {
			return invalid("Export %s is already exported by stack %s", o.ExportName, existing.ExportingStackId)
		}
		if _, ok := next[o.ExportName]; ok {
			return invalid("Duplicate export name %s", o.ExportName)
		}
		next[o.ExportName] = o.OutputValue
	}
	for _, o := range r.View.Outputs {
		if o.ExportName == "" {
			continue
		}
		if value, ok := next[o.ExportName]; ok && value == o.OutputValue {
			continue
		}
		if users := importers(records, o.ExportName, r.View.StackId); len(users) > 0 {
			return invalid("Export %s cannot be deleted or updated as it is in use by %s", o.ExportName, strings.Join(users, ", "))
		}
	}
	return nil
}

func (s *Service) listExports(ctx context.Context, _ *struct{}) (*exportsResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, err := s.records(protocol.CallerFrom(ctx))
	if err != nil {
		return nil, err
	}
	out := &exportsResult{}
	all := exports(rs, "")
	for _, name := range template.Keys(all) {
		out.Exports = append(out.Exports, all[name])
	}
	return out, nil
}

func (s *Service) listImports(ctx context.Context, in *importsInput) (*importsResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, err := s.records(protocol.CallerFrom(ctx))
	if err != nil {
		return nil, err
	}
	if _, ok := exports(rs, "")[in.ExportName]; !ok {
		return nil, invalid("Export %s does not exist", in.ExportName)
	}
	return &importsResult{importers(rs, in.ExportName, "")}, nil
}
