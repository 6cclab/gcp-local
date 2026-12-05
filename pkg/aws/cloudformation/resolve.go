package cloudformation

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"gcp-local/pkg/aws/cloudformation/providers"
	"gcp-local/pkg/aws/cloudformation/template"
	"gcp-local/pkg/aws/protocol"
)

func (s *Service) parse(ctx context.Context, body, location string) (string, *template.Template, error) {
	body, err := s.templateBody(ctx, body, location)
	if err != nil {
		return "", nil, err
	}
	t, err := template.Parse(body)
	if err != nil {
		return "", nil, invalid("%s", err)
	}
	return body, t, nil
}

func (s *Service) templateBody(ctx context.Context, body, location string) (string, error) {
	if body != "" && location != "" || body == "" && location == "" {
		return "", invalid("Specify exactly one of TemplateBody and TemplateURL")
	}
	if body != "" {
		return body, nil
	}
	u, err := url.Parse(location)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" {
		return "", invalid("Invalid TemplateURL")
	}
	host := strings.ToLower(u.Hostname())
	path := strings.TrimPrefix(u.Path, "/")
	bucket, key := "", path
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
		return "", invalid("TemplateURL must reference a local S3 object")
	}
	out, err := s.client.Call(ctx, "s3", "GetObject", providers.Object{"Bucket": bucket, "Key": key, "VersionId": u.Query().Get("versionId")})
	if err != nil {
		return "", invalid("Could not read template from S3: %s", err)
	}
	data, err := base64.StdEncoding.DecodeString(template.String(out["Body"]))
	return string(data), err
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
