package gateway

import (
	"net/http"
	"regexp"
	"strings"
)

// ExecuteAPIPrefix is the local path form of an execute-api URL.
const ExecuteAPIPrefix = "/_aws-local/execute-api/"

// APIIDHeader is the header a request to a VPC endpoint's own DNS name sends
// to say which private API it is for.
const APIIDHeader = "X-Apigw-Api-Id"

var (
	// ID.execute-api.REGION.localhost, or ID-vpce-X.execute-api.REGION.localhost
	// for a private API reached through the VPC endpoint vpce-X.
	executeAPIHost = regexp.MustCompile(`^([a-z0-9]{10})(?:-(vpce-[a-z0-9]+))?\.execute-api\.([a-z0-9-]+)\.localhost$`)
	// vpce-X.execute-api.REGION.vpce.localhost is the VPC endpoint's own name;
	// the API comes from the x-apigw-api-id header.
	vpceHost = regexp.MustCompile(`^(vpce-[a-z0-9]+)\.execute-api\.([a-z0-9-]+)\.vpce\.localhost$`)
)

func IsExecuteAPIHost(host string) bool {
	return executeAPIHost.MatchString(host) || vpceHost.MatchString(host)
}

// Endpoint is what a request to execute-api names.
type Endpoint struct {
	APIID, Region string
	// Remainder is the request path after the API: the stage and the route.
	Remainder string
	// VPCE is the VPC endpoint the request names, if any.
	VPCE string
	// ViaVPCEndpoint is true when the request is the kind a VPC endpoint
	// sends: a VPC endpoint host or the x-apigw-api-id header.
	ViaVPCEndpoint bool
}

// ExecuteAPIPath separates the API identifier from the stage and route path.
// It preserves escaping if the caller supplies an escaped path.
func ExecuteAPIPath(host, path string) (apiID, region, remainder string, ok bool) {
	e, ok := ExecuteAPIRequest(host, path, nil)
	return e.APIID, e.Region, e.Remainder, ok
}

// ExecuteAPIRequest reads the API, region, VPC endpoint and path out of a
// request's host, path and headers, in any of the local forms.
func ExecuteAPIRequest(host, path string, header http.Header) (Endpoint, bool) {
	host, _, _ = strings.Cut(strings.ToLower(host), ":")
	viaHeader := strings.ToLower(header.Get(APIIDHeader))
	if m := executeAPIHost.FindStringSubmatch(host); m != nil {
		return Endpoint{APIID: m[1], VPCE: m[2], Region: m[3], Remainder: path, ViaVPCEndpoint: m[2] != "" || viaHeader != ""}, true
	}
	if m := vpceHost.FindStringSubmatch(host); m != nil {
		return Endpoint{APIID: viaHeader, VPCE: m[1], Region: m[2], Remainder: path, ViaVPCEndpoint: true}, viaHeader != ""
	}
	if localPath, found := strings.CutPrefix(path, ExecuteAPIPrefix); found {
		id, rest, _ := strings.Cut(localPath, "/")
		return Endpoint{APIID: id, Remainder: "/" + rest, ViaVPCEndpoint: viaHeader != ""}, id != ""
	}
	return Endpoint{}, false
}
