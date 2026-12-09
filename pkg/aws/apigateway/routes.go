package apigateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type route struct {
	method, path, op string
	status           int
}

// routes is the control plane, as the apigateway model has it. Labels in
// braces are the model's member names, and arrive in the operation's input
// with the query and body members.
var routes = []route{
	{"GET", "/account", "GetAccount", 200},
	{"PATCH", "/account", "UpdateAccount", 200},

	{"POST", "/apikeys", "CreateApiKey", 201},
	{"GET", "/apikeys", "GetApiKeys", 200},
	{"GET", "/apikeys/{apiKey}", "GetApiKey", 200},
	{"PATCH", "/apikeys/{apiKey}", "UpdateApiKey", 200},
	{"DELETE", "/apikeys/{apiKey}", "DeleteApiKey", 202},

	{"POST", "/restapis", "CreateRestApi", 201},
	{"GET", "/restapis", "GetRestApis", 200},
	{"GET", "/restapis/{restApiId}", "GetRestApi", 200},
	{"PATCH", "/restapis/{restApiId}", "UpdateRestApi", 200},
	{"PUT", "/restapis/{restApiId}", "PutRestApi", 200},
	{"DELETE", "/restapis/{restApiId}", "DeleteRestApi", 202},

	{"GET", "/restapis/{restApiId}/resources", "GetResources", 200},
	{"POST", "/restapis/{restApiId}/resources/{parentId}", "CreateResource", 201},
	{"GET", "/restapis/{restApiId}/resources/{resourceId}", "GetResource", 200},
	{"PATCH", "/restapis/{restApiId}/resources/{resourceId}", "UpdateResource", 200},
	{"DELETE", "/restapis/{restApiId}/resources/{resourceId}", "DeleteResource", 202},

	{"PUT", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}", "PutMethod", 201},
	{"GET", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}", "GetMethod", 200},
	{"PATCH", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}", "UpdateMethod", 200},
	{"DELETE", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}", "DeleteMethod", 204},
	{"PUT", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/responses/{statusCode}", "PutMethodResponse", 201},
	{"GET", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/responses/{statusCode}", "GetMethodResponse", 200},
	{"PATCH", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/responses/{statusCode}", "UpdateMethodResponse", 200},
	{"DELETE", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/responses/{statusCode}", "DeleteMethodResponse", 204},
	{"PUT", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/integration", "PutIntegration", 201},
	{"GET", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/integration", "GetIntegration", 200},
	{"PATCH", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/integration", "UpdateIntegration", 200},
	{"DELETE", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/integration", "DeleteIntegration", 204},
	{"PUT", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/integration/responses/{statusCode}", "PutIntegrationResponse", 201},
	{"GET", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/integration/responses/{statusCode}", "GetIntegrationResponse", 200},
	{"PATCH", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/integration/responses/{statusCode}", "UpdateIntegrationResponse", 200},
	{"DELETE", "/restapis/{restApiId}/resources/{resourceId}/methods/{httpMethod}/integration/responses/{statusCode}", "DeleteIntegrationResponse", 204},

	{"POST", "/restapis/{restApiId}/deployments", "CreateDeployment", 201},
	{"GET", "/restapis/{restApiId}/deployments", "GetDeployments", 200},
	{"GET", "/restapis/{restApiId}/deployments/{deploymentId}", "GetDeployment", 200},
	{"PATCH", "/restapis/{restApiId}/deployments/{deploymentId}", "UpdateDeployment", 200},
	{"DELETE", "/restapis/{restApiId}/deployments/{deploymentId}", "DeleteDeployment", 202},

	{"POST", "/restapis/{restApiId}/stages", "CreateStage", 201},
	{"GET", "/restapis/{restApiId}/stages", "GetStages", 200},
	{"GET", "/restapis/{restApiId}/stages/{stageName}", "GetStage", 200},
	{"PATCH", "/restapis/{restApiId}/stages/{stageName}", "UpdateStage", 200},
	{"DELETE", "/restapis/{restApiId}/stages/{stageName}", "DeleteStage", 202},
	{"DELETE", "/restapis/{restApiId}/stages/{stageName}/cache/data", "FlushStageCache", 202},
	{"DELETE", "/restapis/{restApiId}/stages/{stageName}/cache/authorizers", "FlushStageAuthorizersCache", 202},
	{"GET", "/restapis/{restApiId}/stages/{stageName}/exports/{exportType}", "GetExport", 200},
	{"GET", "/restapis/{restApiId}/stages/{stageName}/sdks/{sdkType}", "GetSdk", 200},

	{"POST", "/restapis/{restApiId}/authorizers", "CreateAuthorizer", 201},
	{"GET", "/restapis/{restApiId}/authorizers", "GetAuthorizers", 200},
	{"GET", "/restapis/{restApiId}/authorizers/{authorizerId}", "GetAuthorizer", 200},
	{"PATCH", "/restapis/{restApiId}/authorizers/{authorizerId}", "UpdateAuthorizer", 200},
	{"DELETE", "/restapis/{restApiId}/authorizers/{authorizerId}", "DeleteAuthorizer", 202},

	{"POST", "/restapis/{restApiId}/models", "CreateModel", 201},
	{"GET", "/restapis/{restApiId}/models", "GetModels", 200},
	{"GET", "/restapis/{restApiId}/models/{modelName}", "GetModel", 200},
	{"PATCH", "/restapis/{restApiId}/models/{modelName}", "UpdateModel", 200},
	{"DELETE", "/restapis/{restApiId}/models/{modelName}", "DeleteModel", 202},

	{"POST", "/restapis/{restApiId}/requestvalidators", "CreateRequestValidator", 201},
	{"GET", "/restapis/{restApiId}/requestvalidators", "GetRequestValidators", 200},
	{"GET", "/restapis/{restApiId}/requestvalidators/{requestValidatorId}", "GetRequestValidator", 200},
	{"PATCH", "/restapis/{restApiId}/requestvalidators/{requestValidatorId}", "UpdateRequestValidator", 200},
	{"DELETE", "/restapis/{restApiId}/requestvalidators/{requestValidatorId}", "DeleteRequestValidator", 202},

	{"GET", "/restapis/{restApiId}/gatewayresponses", "GetGatewayResponses", 200},
	{"PUT", "/restapis/{restApiId}/gatewayresponses/{responseType}", "PutGatewayResponse", 201},
	{"GET", "/restapis/{restApiId}/gatewayresponses/{responseType}", "GetGatewayResponse", 200},
	{"PATCH", "/restapis/{restApiId}/gatewayresponses/{responseType}", "UpdateGatewayResponse", 200},
	{"DELETE", "/restapis/{restApiId}/gatewayresponses/{responseType}", "DeleteGatewayResponse", 202},

	{"POST", "/restapis/{restApiId}/documentation/parts", "CreateDocumentationPart", 201},
	{"GET", "/restapis/{restApiId}/documentation/parts", "GetDocumentationParts", 200},
	{"GET", "/restapis/{restApiId}/documentation/parts/{documentationPartId}", "GetDocumentationPart", 200},
	{"PATCH", "/restapis/{restApiId}/documentation/parts/{documentationPartId}", "UpdateDocumentationPart", 200},
	{"DELETE", "/restapis/{restApiId}/documentation/parts/{documentationPartId}", "DeleteDocumentationPart", 202},
	{"POST", "/restapis/{restApiId}/documentation/versions", "CreateDocumentationVersion", 201},
	{"GET", "/restapis/{restApiId}/documentation/versions", "GetDocumentationVersions", 200},
	{"GET", "/restapis/{restApiId}/documentation/versions/{documentationVersion}", "GetDocumentationVersion", 200},
	{"PATCH", "/restapis/{restApiId}/documentation/versions/{documentationVersion}", "UpdateDocumentationVersion", 200},
	{"DELETE", "/restapis/{restApiId}/documentation/versions/{documentationVersion}", "DeleteDocumentationVersion", 202},

	{"POST", "/usageplans", "CreateUsagePlan", 201},
	{"GET", "/usageplans", "GetUsagePlans", 200},
	{"GET", "/usageplans/{usagePlanId}", "GetUsagePlan", 200},
	{"PATCH", "/usageplans/{usagePlanId}", "UpdateUsagePlan", 200},
	{"DELETE", "/usageplans/{usagePlanId}", "DeleteUsagePlan", 202},
	{"POST", "/usageplans/{usagePlanId}/keys", "CreateUsagePlanKey", 201},
	{"GET", "/usageplans/{usagePlanId}/keys", "GetUsagePlanKeys", 200},
	{"GET", "/usageplans/{usagePlanId}/keys/{keyId}", "GetUsagePlanKey", 200},
	{"DELETE", "/usageplans/{usagePlanId}/keys/{keyId}", "DeleteUsagePlanKey", 202},

	{"GET", "/usageplans/{usagePlanId}/usage", "GetUsage", 200},

	{"POST", "/vpclinks", "CreateVpcLink", 202},
	{"GET", "/vpclinks", "GetVpcLinks", 200},
	{"GET", "/vpclinks/{vpcLinkId}", "GetVpcLink", 200},
	{"PATCH", "/vpclinks/{vpcLinkId}", "UpdateVpcLink", 200},
	{"DELETE", "/vpclinks/{vpcLinkId}", "DeleteVpcLink", 202},

	{"POST", "/clientcertificates", "GenerateClientCertificate", 201},
	{"GET", "/clientcertificates", "GetClientCertificates", 200},
	{"GET", "/clientcertificates/{clientCertificateId}", "GetClientCertificate", 200},
	{"PATCH", "/clientcertificates/{clientCertificateId}", "UpdateClientCertificate", 200},
	{"DELETE", "/clientcertificates/{clientCertificateId}", "DeleteClientCertificate", 202},

	{"POST", "/domainnames", "CreateDomainName", 201},
	{"GET", "/domainnames", "GetDomainNames", 200},
	{"GET", "/domainnames/{domainName}", "GetDomainName", 200},
	{"PATCH", "/domainnames/{domainName}", "UpdateDomainName", 200},
	{"DELETE", "/domainnames/{domainName}", "DeleteDomainName", 202},
	{"POST", "/domainnames/{domainName}/basepathmappings", "CreateBasePathMapping", 201},
	{"GET", "/domainnames/{domainName}/basepathmappings", "GetBasePathMappings", 200},
	{"GET", "/domainnames/{domainName}/basepathmappings/{basePath}", "GetBasePathMapping", 200},
	{"PATCH", "/domainnames/{domainName}/basepathmappings/{basePath}", "UpdateBasePathMapping", 200},
	{"DELETE", "/domainnames/{domainName}/basepathmappings/{basePath}", "DeleteBasePathMapping", 202},

	{"PUT", "/tags/{resourceArn}", "TagResource", 204},
	{"GET", "/tags/{resourceArn}", "GetTags", 200},
	{"DELETE", "/tags/{resourceArn}", "UntagResource", 204},
}

// importRoute is POST /restapis?mode=import: the body is an OpenAPI document.
var importRoute = route{"POST", "/restapis", "ImportRestApi", 201}

// blobBody lists the operations whose body is a document, not JSON members.
var blobBody = map[string]bool{"ImportRestApi": true, "PutRestApi": true}

func matchRoute(method string, segs []string, query url.Values) (route, doc, bool) {
	if method == "POST" && len(segs) == 1 && segs[0] == "restapis" && query.Get("mode") == "import" {
		return importRoute, doc{}, true
	}
	for _, r := range routes {
		if r.method != method {
			continue
		}
		pattern := strings.Split(strings.TrimPrefix(r.path, "/"), "/")
		if len(pattern) != len(segs) {
			continue
		}
		labels := doc{}
		ok := true
		for i, p := range pattern {
			if strings.HasPrefix(p, "{") {
				labels[p[1:len(p)-1]] = segs[i]
			} else if p != segs[i] {
				ok = false
				break
			}
		}
		if ok {
			return r, labels, true
		}
	}
	return route{}, nil, false
}

// Handler serves the control plane.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(s.serveControl)
}

func (s *Service) serveControl(w http.ResponseWriter, r *http.Request) {
	var segs []string
	for _, raw := range strings.Split(strings.Trim(r.URL.EscapedPath(), "/"), "/") {
		seg, err := url.PathUnescape(raw)
		if err != nil {
			seg = raw
		}
		segs = append(segs, seg)
	}
	query := r.URL.Query()
	rt, labels, ok := matchRoute(r.Method, segs, query)
	if !ok {
		writeError(w, notFound("aws-local doesn't emulate API Gateway %s %s.", r.Method, r.URL.Path))
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeError(w, badRequest("Couldn't read the request body: %v", err))
		return
	}
	fields := doc{}
	switch {
	case blobBody[rt.op]:
		fields["body"] = string(body)
	case len(strings.TrimSpace(string(body))) > 0:
		if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
			writeError(w, badRequest("Invalid request body"))
			return
		}
	}
	if rt.op == "PutIntegration" {
		// The body names the integration's HTTP method "httpMethod", as the
		// path names the method's: the model calls it integrationHttpMethod.
		if v, ok := fields["httpMethod"]; ok {
			fields["integrationHttpMethod"] = v
		}
	}
	for name, values := range query {
		switch name {
		case "embed", "tagKeys":
			list := make([]any, 0, len(values))
			for _, v := range values {
				for _, part := range strings.Split(v, ",") {
					list = append(list, part)
				}
			}
			fields[name] = list
		case "limit":
			fields[name] = num(doc{"v": values[0]}, "v")
		case "name":
			fields["nameQuery"] = values[0] // the model's nameQuery is sent as ?name=
		case "includeValue", "includeValues", "failonwarnings":
			fields[name] = values[0] == "true"
		default:
			fields[name] = values[0]
		}
	}
	for k, v := range labels {
		fields[k] = v
	}
	if accept := r.Header.Get("Accept"); accept != "" && rt.op == "GetExport" {
		fields["accepts"] = accept
	}
	op, _ := s.table.Op(rt.op)
	in := op.NewInput().(*input)
	in.fields = fields
	result, err := op.Call(r.Context(), in)
	if err != nil {
		writeError(w, err)
		return
	}
	out := *result.(*doc)
	w.Header().Set("X-Amzn-Requestid", protocol.RequestID())
	if rt.op == "GetExport" || rt.op == "GetSdk" {
		w.Header().Set("Content-Type", str(out, "contentType"))
		if cd := str(out, "contentDisposition"); cd != "" {
			w.Header().Set("Content-Disposition", cd)
		}
		w.WriteHeader(200)
		io.WriteString(w, str(out, "body"))
		return
	}
	if (rt.status == 202 || rt.status == 204) && len(out) == 0 {
		w.WriteHeader(rt.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rt.status)
	json.NewEncoder(w).Encode(out)
}

func writeError(w http.ResponseWriter, err error) {
	e := protocol.AsError(err)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-Requestid", protocol.RequestID())
	w.Header().Set("X-Amzn-Errortype", e.Code)
	w.WriteHeader(e.Status)
	json.NewEncoder(w).Encode(doc{"message": e.Message})
}
