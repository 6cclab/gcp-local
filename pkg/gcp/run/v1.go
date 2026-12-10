package run

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	runv1 "google.golang.org/api/run/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const servicesV1 = "/apis/serving.knative.dev/v1/namespaces/"

func (s *Service) serveV1(w http.ResponseWriter, r *http.Request) {
	namespace, suffix, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, servicesV1), "/")
	resource, id, _ := strings.Cut(suffix, "/")
	project, ok := gcplocal.ResolveProject(s.stateDir, namespace)
	if !ok || resource != "services" {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	region := r.URL.Query().Get("location")
	if region == "" {
		host := requestHost(r.Host)
		region, _ = strings.CutSuffix(host, "-run.googleapis.com")
		if !locationPattern.MatchString(region) {
			region = ""
		}
	}
	list, err := s.ListServices(ctx, &runpb.ListServicesRequest{Parent: "projects/" + project + "/locations/-"})
	if err != nil {
		domainError(w, 500, "InternalError", err.Error())
		return
	}
	var cur *runpb.Service
	var items []*runv1.Service
	for _, svc := range list.Services {
		n, _ := parseServiceName(svc.Name)
		if region != "" && n.Location != region {
			continue
		}
		items = append(items, toV1(svc, namespace))
		if n.ID == id {
			cur = svc
		}
	}
	if r.Method == http.MethodGet {
		if id == "" {
			jsonResponse(w, 200, &runv1.ListServicesResponse{ApiVersion: "serving.knative.dev/v1", Kind: "ServiceList", Items: items})
		} else if cur == nil {
			domainError(w, 404, "NotFound", "Service "+id+" was not found.")
		} else {
			jsonResponse(w, 200, toV1(cur, namespace))
		}
		return
	}
	if r.Method == http.MethodDelete {
		if cur == nil {
			domainError(w, 404, "NotFound", "Service "+id+" was not found.")
			return
		}
		if _, err := s.DeleteService(ctx, &runpb.DeleteServiceRequest{Name: cur.Name}); err != nil {
			v1Error(w, err)
			return
		}
		jsonResponse(w, 200, &runv1.Status{Status: "Success", Details: &runv1.StatusDetails{Name: id, Kind: "services", Uid: cur.Uid}})
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		domainError(w, 405, "MethodNotAllowed", "Method not allowed.")
		return
	}
	var in runv1.Service
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&in) != nil || in.Metadata == nil || in.Spec == nil || in.Spec.Template == nil || in.Spec.Template.Spec == nil {
		domainError(w, 400, "BadRequest", "A service needs metadata and spec.template.spec.")
		return
	}
	if region == "" {
		region = in.Metadata.Labels["cloud.googleapis.com/location"]
	}
	if cur != nil {
		n, _ := parseServiceName(cur.Name)
		region = n.Location
	}
	if region == "" && len(in.Spec.Template.Spec.Containers) != 0 {
		host, _, _ := strings.Cut(in.Spec.Template.Spec.Containers[0].Image, "/")
		region, _ = strings.CutSuffix(host, "-docker.pkg.dev")
	}
	if !locationPattern.MatchString(region) {
		region = "us-central1"
	}
	parent := "projects/" + project + "/locations/" + region
	service, err := fromV1(&in)
	if err != nil {
		domainError(w, 400, "BadRequest", err.Error())
		return
	}
	dry := r.URL.Query().Get("dryRun") != ""
	if r.Method == http.MethodPost {
		_, err = s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: in.Metadata.Name, Service: service, ValidateOnly: dry})
	} else if cur == nil {
		err = status.Error(codes.NotFound, "Service "+id+" was not found.")
	} else {
		service.Name = cur.Name
		_, err = s.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: service, ValidateOnly: dry})
	}
	if err != nil {
		v1Error(w, err)
		return
	}
	if !dry {
		service, err = s.GetService(ctx, &runpb.GetServiceRequest{Name: parent + "/services/" + in.Metadata.Name})
		if err != nil {
			domainError(w, 500, "InternalError", err.Error())
			return
		}
	}
	jsonResponse(w, 200, toV1(service, namespace))
}

// v1Error answers an error from the v2 service in the v1 API's form.
func v1Error(w http.ResponseWriter, err error) {
	httpCode := 400
	switch status.Code(err) {
	case codes.NotFound:
		httpCode = 404
	case codes.AlreadyExists, codes.Aborted:
		httpCode = 409
	}
	domainError(w, httpCode, status.Code(err).String(), status.Convert(err).Message())
}

func fromV1(in *runv1.Service) (*runpb.Service, error) {
	out := &runpb.Service{Labels: in.Metadata.Labels, Annotations: in.Metadata.Annotations}
	switch out.Annotations["run.googleapis.com/ingress"] {
	case "internal":
		out.Ingress = runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_ONLY
	case "internal-and-cloud-load-balancing":
		out.Ingress = runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER
	}
	out.InvokerIamDisabled = out.Annotations["run.googleapis.com/invoker-iam-disabled"] == "true"
	t := in.Spec.Template
	out.Template = &runpb.RevisionTemplate{ServiceAccount: t.Spec.ServiceAccountName, MaxInstanceRequestConcurrency: int32(t.Spec.ContainerConcurrency)}
	if t.Spec.TimeoutSeconds != 0 {
		out.Template.Timeout = durationpb.New(time.Duration(t.Spec.TimeoutSeconds) * time.Second)
	}
	if t.Metadata != nil {
		out.Template.Labels, out.Template.Annotations, out.Template.Revision = t.Metadata.Labels, t.Metadata.Annotations, t.Metadata.Name
		minimum, _ := strconv.Atoi(t.Metadata.Annotations["autoscaling.knative.dev/minScale"])
		maximum, _ := strconv.Atoi(t.Metadata.Annotations["autoscaling.knative.dev/maxScale"])
		out.Template.Scaling = &runpb.RevisionScaling{MinInstanceCount: int32(minimum), MaxInstanceCount: int32(maximum)}
	}
	dependencies := map[string][]string{}
	json.Unmarshal([]byte(out.Template.Annotations["run.googleapis.com/container-dependencies"]), &dependencies)
	for _, c := range t.Spec.Containers {
		raw, err := json.Marshal(c)
		if err != nil {
			return nil, err
		}
		dst := &runpb.Container{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, dst); err != nil {
			return nil, err
		}
		dst.DependsOn = dependencies[dst.Name]
		for i, e := range c.Env {
			if e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil || i >= len(dst.Env) {
				continue
			}
			ref := e.ValueFrom.SecretKeyRef
			dst.Env[i].Values = &runpb.EnvVar_ValueSource{ValueSource: &runpb.EnvVarSource{
				SecretKeyRef: &runpb.SecretKeySelector{Secret: ref.Name, Version: ref.Key},
			}}
		}
		out.Template.Containers = append(out.Template.Containers, dst)
	}
	for _, t := range in.Spec.Traffic {
		target := &runpb.TrafficTarget{Type: byRevision, Revision: t.RevisionName, Percent: int32(t.Percent), Tag: t.Tag}
		if t.LatestRevision || t.RevisionName == "" {
			target.Type, target.Revision = latest, ""
		}
		out.Traffic = append(out.Traffic, target)
	}
	return out, nil
}

func toV1(svc *runpb.Service, namespace string) *runv1.Service {
	id := shortRevision(svc.Name)
	out := &runv1.Service{
		ApiVersion: "serving.knative.dev/v1", Kind: "Service",
		Metadata: &runv1.ObjectMeta{Name: id, Namespace: namespace, Generation: svc.Generation, Uid: svc.Uid,
			Labels: svc.Labels, Annotations: svc.Annotations, ResourceVersion: strconv.FormatInt(svc.Generation, 10)},
		Spec: &runv1.ServiceSpec{Template: &runv1.RevisionTemplate{
			Metadata: &runv1.ObjectMeta{Labels: svc.Template.Labels, Annotations: svc.Template.Annotations, Name: svc.Template.Revision},
			Spec: &runv1.RevisionSpec{ServiceAccountName: svc.Template.ServiceAccount,
				ContainerConcurrency: int64(svc.Template.MaxInstanceRequestConcurrency), TimeoutSeconds: svc.Template.Timeout.GetSeconds()},
		}},
		Status: &runv1.ServiceStatus{Url: svc.Uri, Address: &runv1.Addressable{Url: svc.Uri}, ObservedGeneration: svc.ObservedGeneration,
			LatestReadyRevisionName: shortRevision(svc.LatestReadyRevision), LatestCreatedRevisionName: shortRevision(svc.LatestCreatedRevision)},
	}
	for _, c := range svc.Template.Containers {
		var dst runv1.Container
		raw, _ := protojson.Marshal(c)
		json.Unmarshal(raw, &dst)
		for i, e := range c.Env {
			if ref := e.GetValueSource().GetSecretKeyRef(); ref != nil && i < len(dst.Env) {
				dst.Env[i].ValueFrom = &runv1.EnvVarSource{SecretKeyRef: &runv1.SecretKeySelector{Name: ref.Secret, Key: ref.Version}}
			}
		}
		out.Spec.Template.Spec.Containers = append(out.Spec.Template.Spec.Containers, &dst)
	}
	for _, t := range svc.Traffic {
		out.Spec.Traffic = append(out.Spec.Traffic, &runv1.TrafficTarget{RevisionName: t.Revision, LatestRevision: t.Type == latest, Percent: int64(t.Percent), Tag: t.Tag})
	}
	for _, t := range svc.TrafficStatuses {
		out.Status.Traffic = append(out.Status.Traffic, &runv1.TrafficTarget{RevisionName: t.Revision, LatestRevision: t.Type == latest, Percent: int64(t.Percent), Tag: t.Tag, Url: t.Uri})
	}
	for _, c := range append([]*runpb.Condition{svc.TerminalCondition}, svc.Conditions...) {
		if c == nil {
			continue
		}
		state, reason := "Unknown", ""
		switch c.State {
		case runpb.Condition_CONDITION_SUCCEEDED:
			state = "True"
		case runpb.Condition_CONDITION_FAILED:
			state = "False"
			if c.Type == "Ready" {
				reason = "RevisionFailed" // Knative's reason when the latest revision didn't become ready
			}
		}
		out.Status.Conditions = append(out.Status.Conditions, &runv1.GoogleCloudRunV1Condition{Type: c.Type, Status: state, Reason: reason, Message: c.Message})
	}
	return out
}
