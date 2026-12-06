package compute

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// The Compute Go descriptors omit legacy health checks and regional SSL proxies.
func (s *Service) lbCompatibilityHandler(fallback http.Handler) http.Handler {
	mux := http.NewServeMux()
	for _, name := range []string{"httpHealthChecks", "httpsHealthChecks"} {
		pattern := "/compute/v1/projects/{project}/global/" + name
		handler := func(w http.ResponseWriter, r *http.Request) { s.serveLegacyCheck(w, r, name) }
		mux.HandleFunc(pattern, handler)
		mux.HandleFunc(pattern+"/{name}", handler)
	}
	const pattern = "/compute/v1/projects/{project}/regions/{region}/targetSslProxies"
	mux.HandleFunc(pattern, s.serveRegionSSLProxy)
	mux.HandleFunc(pattern+"/{name}", s.serveRegionSSLProxy)
	mux.Handle("/", fallback)
	return mux
}

func writeLBCompatJSON(w http.ResponseWriter, value any, err error) {
	if err != nil {
		code := http.StatusInternalServerError
		switch status.Code(err) {
		case codes.NotFound:
			code = http.StatusNotFound
		case codes.AlreadyExists:
			code = http.StatusConflict
		case codes.InvalidArgument:
			code = http.StatusBadRequest
		case codes.FailedPrecondition:
			code = http.StatusPreconditionFailed
		case codes.Unimplemented:
			code = http.StatusMethodNotAllowed
		}
		iapError(w, code, status.Convert(err).Message())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if message, ok := value.(proto.Message); ok {
		if data, err := protojson.Marshal(message); err == nil {
			_, _ = w.Write(data)
			return
		}
	}
	_ = json.NewEncoder(w).Encode(value)
}

func (s *Service) serveRegionSSLProxy(w http.ResponseWriter, r *http.Request) {
	p, region, name := r.PathValue("project"), r.PathValue("region"), r.PathValue("name")
	switch {
	case r.Method == http.MethodPost && name == "":
		var proxy computepb.TargetSslProxy
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil || protojson.Unmarshal(data, &proxy) != nil {
			writeLBCompatJSON(w, nil, status.Error(codes.InvalidArgument, "Invalid target SSL proxy."))
			return
		}
		op, err := s.sslProxies.insert(p, region, &proxy)
		writeLBCompatJSON(w, op, err)
	case r.Method == http.MethodGet && name != "":
		item, err := s.sslProxies.get(p, region, name)
		writeLBCompatJSON(w, item, err)
	case r.Method == http.MethodGet:
		items, err := s.sslProxies.list(p, region)
		writeLBCompatJSON(w, &computepb.TargetSslProxyList{Kind: proto.String("compute#targetSslProxyList"), Items: items}, err)
	case r.Method == http.MethodDelete && name != "":
		op, err := s.sslProxies.delete(p, region, name)
		writeLBCompatJSON(w, op, err)
	default:
		writeLBCompatJSON(w, nil, status.Error(codes.Unimplemented, "Unsupported target SSL proxy method."))
	}
}

type legacyCheck struct {
	Kind               string  `json:"kind,omitempty"`
	Name               string  `json:"name,omitempty"`
	ID                 string  `json:"id,omitempty"`
	SelfLink           string  `json:"selfLink,omitempty"`
	Description        *string `json:"description,omitempty"`
	CreationTimestamp  string  `json:"creationTimestamp,omitempty"`
	CheckIntervalSec   *int32  `json:"checkIntervalSec,omitempty"`
	TimeoutSec         *int32  `json:"timeoutSec,omitempty"`
	HealthyThreshold   *int32  `json:"healthyThreshold,omitempty"`
	UnhealthyThreshold *int32  `json:"unhealthyThreshold,omitempty"`
	Host               *string `json:"host,omitempty"`
	RequestPath        *string `json:"requestPath,omitempty"`
	Port               *int32  `json:"port,omitempty"`
}

func (v legacyCheck) healthCheck(secure bool) *computepb.HealthCheck {
	h := &computepb.HealthCheck{
		Name: proto.String(v.Name), Description: v.Description, CheckIntervalSec: v.CheckIntervalSec,
		TimeoutSec: v.TimeoutSec, HealthyThreshold: v.HealthyThreshold, UnhealthyThreshold: v.UnhealthyThreshold,
	}
	if secure {
		h.HttpsHealthCheck = &computepb.HTTPSHealthCheck{Host: v.Host, RequestPath: v.RequestPath, Port: v.Port}
	} else {
		h.HttpHealthCheck = &computepb.HTTPHealthCheck{Host: v.Host, RequestPath: v.RequestPath, Port: v.Port}
	}
	return h
}

func legacyCheckView(h *computepb.HealthCheck) legacyCheck {
	v := legacyCheck{
		Name: h.GetName(), ID: strconv.FormatUint(h.GetId(), 10), SelfLink: h.GetSelfLink(), Kind: h.GetKind(),
		Description: h.Description, CreationTimestamp: h.GetCreationTimestamp(), CheckIntervalSec: h.CheckIntervalSec,
		TimeoutSec: h.TimeoutSec, HealthyThreshold: h.HealthyThreshold, UnhealthyThreshold: h.UnhealthyThreshold,
	}
	if block := h.GetHttpsHealthCheck(); block != nil {
		v.Host, v.RequestPath, v.Port = block.Host, block.RequestPath, block.Port
	} else {
		block := h.GetHttpHealthCheck()
		v.Host, v.RequestPath, v.Port = block.Host, block.RequestPath, block.Port
	}
	return v
}

func (s *Service) classicChecks(collectionName string) collection[*computepb.HealthCheck] {
	kind := "compute#httpHealthCheck"
	if collectionName == "httpsHealthChecks" {
		kind = "compute#httpsHealthCheck"
	}
	return collection[*computepb.HealthCheck]{s, collectionName, kind, "legacy health check", func() *computepb.HealthCheck { return &computepb.HealthCheck{} }, prepareHealthCheck}
}

func (s *Service) serveLegacyCheck(w http.ResponseWriter, r *http.Request, collectionName string) {
	c := s.classicChecks(collectionName)
	p, name := r.PathValue("project"), r.PathValue("name")
	switch {
	case (r.Method == http.MethodPost && name == "") || ((r.Method == http.MethodPut || r.Method == http.MethodPatch) && name != ""):
		var check legacyCheck
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&check); err != nil {
			writeLBCompatJSON(w, nil, status.Error(codes.InvalidArgument, "Invalid health check."))
			return
		}
		if name != "" {
			check.Name = name
		}
		h := check.healthCheck(collectionName == "httpsHealthChecks")
		if name == "" {
			op, err := c.insert(p, "", h)
			writeLBCompatJSON(w, op, err)
		} else {
			op, err := c.update(p, "", name, h, r.Method == http.MethodPatch)
			writeLBCompatJSON(w, op, err)
		}
	case r.Method == http.MethodGet && name != "":
		h, err := c.get(p, "", name)
		if err != nil {
			writeLBCompatJSON(w, nil, err)
			return
		}
		writeLBCompatJSON(w, legacyCheckView(h), nil)
	case r.Method == http.MethodGet:
		items, err := c.list(p, "")
		view := make([]legacyCheck, 0, len(items))
		for _, h := range items {
			view = append(view, legacyCheckView(h))
		}
		writeLBCompatJSON(w, map[string]any{"kind": c.kind + "List", "items": view}, err)
	case r.Method == http.MethodDelete && name != "":
		op, err := c.delete(p, "", name)
		writeLBCompatJSON(w, op, err)
	default:
		writeLBCompatJSON(w, nil, status.Error(codes.Unimplemented, "Unsupported health check method."))
	}
}
