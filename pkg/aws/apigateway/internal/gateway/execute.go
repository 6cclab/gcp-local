package gateway

import (
	"regexp"
	"strings"
)

// ExecuteAPIPrefix is the local path form of an execute-api URL.
const ExecuteAPIPrefix = "/_aws-local/execute-api/"

var executeAPIHost = regexp.MustCompile(`^([a-z0-9]{10})\.execute-api\.([a-z0-9-]+)\.localhost$`)

func IsExecuteAPIHost(host string) bool {
	return executeAPIHost.MatchString(host)
}

// ExecuteAPIPath separates the API identifier from the stage and route path.
// It preserves escaping if the caller supplies an escaped path.
func ExecuteAPIPath(host, path string) (apiID, region, remainder string, ok bool) {
	host, _, _ = strings.Cut(strings.ToLower(host), ":")
	if m := executeAPIHost.FindStringSubmatch(host); m != nil {
		return m[1], m[2], path, true
	}
	if localPath, found := strings.CutPrefix(path, ExecuteAPIPrefix); found {
		id, rest, _ := strings.Cut(localPath, "/")
		return id, "", "/" + rest, id != ""
	}
	return "", "", "", false
}
