package cloudformation

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) provider(parent *record, id, kind string, capabilities []string) (providers.Provider, bool) {
	switch kind {
	case "AWS::CloudFormation::Stack":
		return s.nested(parent, id, capabilities), true
	case "AWS::CloudFormation::WaitConditionHandle":
		return s.waitHandle(), true
	case "AWS::CloudFormation::WaitCondition":
		return s.waitCondition(), true
	case "AWS::CloudFormation::CustomResource":
		return s.custom(parent, id, kind), true
	case macroKind:
		return macroProvider(), true
	}
	if strings.HasPrefix(kind, "Custom::") {
		return s.custom(parent, id, kind), true
	}
	return providers.Lookup(kind)
}

func (s *Service) nested(parent *record, id string, capabilities []string) providers.Provider {
	parentID, root := parent.View.StackId, parent.View.RootId
	if root == "" {
		root = parentID
	}
	prepare := func(ctx context.Context, p providers.Object, old revision) (revision, *template.Template, error) {
		in := &stackInput{TemplateURL: template.String(p["TemplateURL"]), Capabilities: capabilities}
		if slices.Contains(parent.TemplateAncestors, in.TemplateURL) {
			return revision{}, nil, fmt.Errorf("circular nested stack template URL %s", in.TemplateURL)
		}
		if values, ok := p["Parameters"].(providers.Object); ok {
			for _, key := range template.Keys(values) {
				in.Parameters = append(in.Parameters, parameter{ParameterKey: key, ParameterValue: template.String(values[key])})
			}
		}
		if tags, ok := p["Tags"].([]any); ok {
			for _, v := range tags {
				if item, ok := v.(providers.Object); ok {
					in.Tags = append(in.Tags, tag{template.String(item["Key"]), template.String(item["Value"])})
				}
			}
		}
		return s.prepare(ctx, in, old)
	}
	asState := func(r *record) providers.State {
		attrs := providers.Object{}
		for _, o := range r.View.Outputs {
			attrs["Outputs."+o.OutputKey] = o.OutputValue
		}
		return providers.State{Name: r.View.StackName, Value: template.Value{Ref: r.View.StackId, Attributes: attrs}}
	}
	return providers.Provider{
		Create: func(ctx context.Context, _ providers.Client, name string, p providers.Object) (providers.State, error) {
			next, t, err := prepare(ctx, p, revision{})
			if err != nil {
				return providers.State{}, err
			}
			if len(name) > 128 {
				name = name[:115] + "-" + s.token()[:12]
			}
			c := protocol.CallerFrom(ctx)
			r := s.newRecord(c, name)
			r.View.ParentId, r.View.RootId = parentID, root
			r.TemplateAncestors = append(slices.Clone(parent.TemplateAncestors), template.String(p["TemplateURL"]))
			r.View.TimeoutInMinutes, _ = strconv.Atoi(template.String(p["TimeoutInMinutes"]))
			r.Revision = next
			s.setView(r, t)
			s.status(r, "CREATE_IN_PROGRESS", "User Initiated", "")
			if err := s.persist(c, r); err != nil {
				return providers.State{}, err
			}
			s.runRecord(job{action: "CREATE", id: r.View.StackId, caller: c, ctx: ctx, next: next}, r)
			if r.View.StackStatus != "CREATE_COMPLETE" {
				return asState(r), fmt.Errorf("embedded stack %s was not successfully created: %s", r.View.StackId, r.View.StackStatusReason)
			}
			return asState(r), nil
		},
		Update: func(ctx context.Context, _ providers.Client, existing providers.State, _, p providers.Object) (providers.State, error) {
			c := protocol.CallerFrom(ctx)
			r, err := s.find(c, existing.Ref)
			if err != nil {
				return existing, err
			}
			next, _, err := prepare(ctx, p, r.Revision)
			if err != nil {
				return existing, err
			}
			if equalRevision(r.Revision, next) {
				return existing, nil
			}
			r.TemplateAncestors = append(slices.Clone(parent.TemplateAncestors), template.String(p["TemplateURL"]))
			s.status(r, "UPDATE_IN_PROGRESS", "User Initiated", "")
			if err := s.persist(c, r); err != nil {
				return existing, err
			}
			s.runRecord(job{action: "UPDATE", id: r.View.StackId, caller: c, ctx: ctx, next: next}, r)
			if r.View.StackStatus != "UPDATE_COMPLETE" {
				return existing, fmt.Errorf("embedded stack %s update failed: %s", r.View.StackId, r.View.StackStatusReason)
			}
			return asState(r), nil
		},
		Read: func(ctx context.Context, _ providers.Client, existing providers.State, p providers.Object) (providers.Object, error) {
			_, err := s.find(protocol.CallerFrom(ctx), existing.Ref)
			return p, err
		},
		Delete: func(ctx context.Context, _ providers.Client, existing providers.State, _ providers.Object) error {
			c := protocol.CallerFrom(ctx)
			r, err := s.find(c, existing.Ref)
			if err != nil {
				return err
			}
			if r.View.StackStatus == "DELETE_COMPLETE" {
				return nil
			}
			s.status(r, "DELETE_IN_PROGRESS", "User Initiated", "")
			if err := s.persist(c, r); err != nil {
				return err
			}
			s.runRecord(job{action: "DELETE", id: r.View.StackId, caller: c, ctx: ctx}, r)
			if r.View.StackStatus != "DELETE_COMPLETE" {
				return fmt.Errorf("embedded stack %s deletion failed: %s", r.View.StackId, r.View.StackStatusReason)
			}
			return nil
		},
	}
}

type signalLocation struct{ bucket, key, url string }

func (s *Service) signalURL(ctx context.Context, timeout time.Duration, versioned, fromContainer bool) (signalLocation, error) {
	c := protocol.CallerFrom(ctx)
	loc := signalLocation{bucket: "aws-local-cfn-response-" + c.Account + "-" + c.Region, key: s.token()}
	if versioned {
		loc.bucket = "aws-local-cfn-wait-" + c.Account + "-" + c.Region
	}
	if _, err := s.client.Call(ctx, "s3", "CreateBucket", providers.Object{"Bucket": loc.bucket}); err != nil {
		code := protocol.AsError(err).Code
		if code != "BucketAlreadyOwnedByYou" {
			return loc, err
		}
	}
	if versioned {
		in := providers.Object{"Bucket": loc.bucket, "VersioningConfiguration": providers.Object{"Status": "Enabled"}}
		if _, err := s.client.Call(ctx, "s3", "PutBucketVersioning", in); err != nil {
			return loc, err
		}
	}
	endpoint := ""
	if s.endpoint != nil {
		endpoint = s.endpoint()
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return loc, fmt.Errorf("CloudFormation response URL requires an edge endpoint")
	}
	if fromContainer && s.containerCallbacks {
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			if port := u.Port(); port != "" {
				u.Host = net.JoinHostPort("host.docker.internal", port)
			} else {
				u.Host = "host.docker.internal"
			}
		}
	}
	u.Path = "/" + loc.bucket + "/" + loc.key
	q := u.Query()
	q.Set("X-Amz-Expires", strconv.FormatInt(int64(timeout/time.Second), 10))
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), nil)
	if err != nil {
		return loc, err
	}
	loc.url, _, err = v4.NewSigner().PresignHTTP(ctx, aws.Credentials{AccessKeyID: c.Account, SecretAccessKey: s.token()}, req, "UNSIGNED-PAYLOAD", "s3", c.Region, s.now())
	return loc, err
}

type signal struct {
	Status, Reason, PhysicalResourceId, UniqueId string
	Data                                         any
}

func (s *Service) waitSignal(ctx context.Context, loc signalLocation, timeout time.Duration) (signal, error) {
	deadline := s.now().Add(timeout)
	for {
		s.mu.Lock()
		tick := s.tick
		s.mu.Unlock()
		out, err := s.client.Call(ctx, "s3", "GetObject", providers.Object{"Bucket": loc.bucket, "Key": loc.key})
		if err == nil {
			raw, err := base64.StdEncoding.DecodeString(template.String(out["Body"]))
			if err != nil {
				return signal{}, err
			}
			var reply signal
			if err := json.Unmarshal(raw, &reply); err != nil {
				return signal{}, err
			}
			if reply.Status != "SUCCESS" {
				return reply, fmt.Errorf("received %s response: %s", reply.Status, reply.Reason)
			}
			return reply, nil
		}
		if !missing(err) {
			return signal{}, err
		}
		if !s.now().Before(deadline) {
			return signal{}, fmt.Errorf("timed out waiting for a response")
		}
		select {
		case <-ctx.Done():
			return signal{}, ctx.Err()
		case <-tick:
		}
	}
}

func (s *Service) custom(r *record, id, kind string) providers.Provider {
	stackID := r.View.StackId
	invoke := func(ctx context.Context, request, physical string, old, p providers.Object) (providers.State, error) {
		serviceToken := template.String(p["ServiceToken"])
		token, err := url.Parse(serviceToken)
		if err != nil || token.Scheme != "arn" {
			return providers.State{}, fmt.Errorf("invalid custom resource ServiceToken")
		}
		seconds := 3600
		if configured, ok := p["ServiceTimeout"]; ok {
			seconds, err = strconv.Atoi(template.String(configured))
			if err != nil || seconds < 1 || seconds > 3600 {
				return providers.State{}, fmt.Errorf("ServiceTimeout must be between 1 and 3600 seconds")
			}
		}
		timeout := time.Duration(seconds) * time.Second
		ctx, stop := s.clockDeadline(ctx, s.now().Add(timeout))
		defer stop()
		loc, err := s.signalURL(ctx, timeout, false, strings.HasPrefix(serviceToken, "arn:aws:lambda:"))
		if err != nil {
			return providers.State{}, err
		}
		defer func() {
			_, _ = s.client.Call(context.WithoutCancel(ctx), "s3", "DeleteObject", providers.Object{"Bucket": loc.bucket, "Key": loc.key})
		}()
		body := providers.Object{"RequestType": request, "ResponseURL": loc.url, "StackId": stackID, "RequestId": s.token(), "ResourceType": kind, "LogicalResourceId": id, "ResourceProperties": p}
		if physical != "" {
			body["PhysicalResourceId"] = physical
		}
		if request == "Update" {
			body["OldResourceProperties"] = old
		}
		if strings.HasPrefix(serviceToken, "arn:aws:lambda:") {
			out, err := s.client.Call(ctx, "lambda", "Invoke", providers.Object{"FunctionName": serviceToken, "Payload": body})
			if err != nil {
				return providers.State{}, err
			}
			if out["FunctionError"] != nil {
				return providers.State{}, fmt.Errorf("custom resource Lambda returned %s", out["FunctionError"])
			}
		} else if strings.HasPrefix(serviceToken, "arn:aws:sns:") {
			message, err := json.Marshal(body)
			if err != nil {
				return providers.State{}, err
			}
			if _, err := s.client.Call(ctx, "sns", "Publish", providers.Object{"TopicArn": serviceToken, "Message": string(message)}); err != nil {
				return providers.State{}, err
			}
		} else {
			return providers.State{}, fmt.Errorf("custom resource ServiceToken must name a Lambda function or SNS topic")
		}
		reply, err := s.waitSignal(ctx, loc, timeout)
		ref := reply.PhysicalResourceId
		if ref == "" {
			ref = physical
		}
		if ref == "" && err == nil {
			return providers.State{}, fmt.Errorf("custom resource did not return a PhysicalResourceId")
		}
		attrs, _ := reply.Data.(providers.Object)
		return providers.State{Name: id, Value: template.Value{Ref: ref, Attributes: attrs}}, err
	}
	return providers.Provider{
		ReplaceOn: []string{"ServiceToken"},
		Create: func(ctx context.Context, _ providers.Client, _ string, p providers.Object) (providers.State, error) {
			return invoke(ctx, "Create", "", nil, p)
		},
		Update: func(ctx context.Context, _ providers.Client, state providers.State, old, p providers.Object) (providers.State, error) {
			return invoke(ctx, "Update", state.Ref, old, p)
		},
		Delete: func(ctx context.Context, _ providers.Client, state providers.State, p providers.Object) error {
			_, err := invoke(ctx, "Delete", state.Ref, nil, p)
			return err
		},
	}
}

func (s *Service) waitHandle() providers.Provider {
	return providers.Provider{
		Create: func(ctx context.Context, _ providers.Client, _ string, _ providers.Object) (providers.State, error) {
			loc, err := s.signalURL(ctx, 12*time.Hour, true, false)
			if err != nil {
				return providers.State{}, err
			}
			return providers.State{Name: loc.key, Value: template.Value{Ref: loc.url, Attributes: providers.Object{"Bucket": loc.bucket}}}, nil
		},
		Delete: func(ctx context.Context, c providers.Client, state providers.State, _ providers.Object) error {
			loc, err := parseHandle(state.Ref)
			if err != nil {
				return err
			}
			return s.eachSignalVersion(ctx, loc, func(in providers.Object) error {
				_, err := c.Call(ctx, "s3", "DeleteObject", in)
				return err
			})
		},
	}
}

func (s *Service) waitCondition() providers.Provider {
	return providers.Provider{
		Create: func(ctx context.Context, _ providers.Client, name string, p providers.Object) (providers.State, error) {
			loc, err := parseHandle(template.String(p["Handle"]))
			if err != nil {
				return providers.State{}, err
			}
			seconds, err := strconv.Atoi(template.String(p["Timeout"]))
			if err != nil || seconds < 1 || seconds > 43200 {
				return providers.State{}, fmt.Errorf("invalid WaitCondition timeout")
			}
			count := 1
			if raw := template.String(p["Count"]); raw != "" {
				count, err = strconv.Atoi(raw)
				if err != nil || count < 1 {
					return providers.State{}, fmt.Errorf("invalid WaitCondition count")
				}
			}
			signals, err := s.waitConditionSignals(ctx, loc, time.Duration(seconds)*time.Second, count)
			if err != nil {
				return providers.State{}, err
			}
			data, err := json.Marshal(signals)
			return providers.State{Name: name, Value: template.Value{Ref: name, Attributes: providers.Object{"Data": string(data)}}}, err
		},
		Delete: func(context.Context, providers.Client, providers.State, providers.Object) error { return nil },
	}
}

func parseHandle(handle string) (signalLocation, error) {
	u, err := url.Parse(handle)
	if err == nil && u.Host != "" {
		bucket, key, ok := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
		if ok && strings.HasPrefix(bucket, "aws-local-cfn-wait-") && key != "" {
			return signalLocation{bucket: bucket, key: key}, nil
		}
	}
	return signalLocation{}, fmt.Errorf("invalid WaitCondition handle")
}

func (s *Service) eachSignalVersion(ctx context.Context, loc signalLocation, visit func(providers.Object) error) error {
	in := providers.Object{"Bucket": loc.bucket, "Prefix": loc.key}
	for {
		out, err := s.client.Call(ctx, "s3", "ListObjectVersions", in)
		if err != nil {
			return err
		}
		versions, _ := out["Versions"].([]any)
		for _, value := range versions {
			version, _ := value.(providers.Object)
			if version["Key"] == loc.key {
				if err := visit(version); err != nil {
					return err
				}
			}
		}
		if out["IsTruncated"] != true {
			return nil
		}
		in["KeyMarker"], in["VersionIdMarker"] = out["NextKeyMarker"], out["NextVersionIdMarker"]
	}
}

func (s *Service) waitConditionSignals(ctx context.Context, loc signalLocation, timeout time.Duration, count int) (providers.Object, error) {
	deadline := s.now().Add(timeout)
	for {
		s.mu.Lock()
		tick := s.tick
		s.mu.Unlock()
		data := providers.Object{}
		err := s.eachSignalVersion(ctx, loc, func(in providers.Object) error {
			out, err := s.client.Call(ctx, "s3", "GetObject", in)
			if err != nil {
				return err
			}
			body, err := base64.StdEncoding.DecodeString(template.String(out["Body"]))
			if err != nil {
				return err
			}
			var response signal
			if err := json.Unmarshal(body, &response); err != nil {
				return err
			}
			if response.Status != "SUCCESS" {
				return fmt.Errorf("WaitCondition received %s: %s", response.Status, response.Reason)
			}
			if response.UniqueId == "" {
				return fmt.Errorf("WaitCondition signal requires UniqueId")
			}
			// S3 lists newest versions first. Keep the first signal for each ID.
			data[response.UniqueId] = response.Data
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(data) >= count {
			return data, nil
		}
		if !s.now().Before(deadline) {
			return nil, fmt.Errorf("WaitCondition timed out. Received %d of %d signals", len(data), count)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick:
		}
	}
}
