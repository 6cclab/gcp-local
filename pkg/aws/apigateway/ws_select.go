package apigateway

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// wsRouteSelection matches the route selection expressions a WebSocket API
// can have: a member of the JSON message body, as $request.body.action.
var wsRouteSelection = regexp.MustCompile(`^\$(?:\{request\.body\.([A-Za-z0-9_.\[\]-]+)\}|request\.body\.([A-Za-z0-9_.\[\]-]+))$`)

func validWSRouteSelection(expr string) bool { return wsRouteSelection.MatchString(expr) }

// wsRouteKey evaluates a route selection expression against a message. ok is
// false when the body isn't JSON or has no such member, and the message then
// goes to the $default route.
func wsRouteKey(expr string, body []byte) (key string, ok bool) {
	m := wsRouteSelection.FindStringSubmatch(expr)
	if m == nil {
		return "", false
	}
	path := m[1] + m[2]
	var root any
	if json.Unmarshal(body, &root) != nil {
		return "", false
	}
	v, found := walkJSON(root, strings.Split(httpBodyIndex.ReplaceAllString(path, ".$1"), "."))
	if !found {
		return "", false
	}
	switch v := v.(type) {
	case string:
		return v, v != ""
	case float64, bool:
		return fmt.Sprint(v), true
	}
	return "", false
}

// validWSRouteKey says whether a route key is allowed on a WebSocket API: the
// predefined $connect, $disconnect and $default, or a name with no spaces.
func validWSRouteKey(key string) bool {
	switch key {
	case "$connect", "$disconnect", "$default":
		return true
	}
	return key != "" && len(key) <= 128 && !strings.HasPrefix(key, "$") && !strings.ContainsAny(key, " \t\r\n")
}

// selectWSRoute finds the route a message goes to: the route whose key the
// expression gives, else $default.
func selectWSRoute(routes doc, expr string, body []byte) doc {
	byKey := func(key string) doc {
		for _, id := range sortedKeys(routes) {
			if r := obj(routes, id); str(r, "routeKey") == key {
				return r
			}
		}
		return nil
	}
	if key, ok := wsRouteKey(expr, body); ok && !strings.HasPrefix(key, "$") {
		if r := byKey(key); r != nil {
			return r
		}
	}
	return byKey("$default")
}
