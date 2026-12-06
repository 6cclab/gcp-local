package hierarchy

import (
	"net/http"
	"strings"
)

const (
	groupType      = "type.googleapis.com/google.apps.cloudidentity.groups.v1.Group"
	membershipType = "type.googleapis.com/google.apps.cloudidentity.groups.v1.Membership"
	emptyType      = "type.googleapis.com/google.protobuf.Empty"
)

// ServeIdentity answers the Cloud Identity groups API ("v1/groups/ID/
// memberships"), and reports false for any other path. The API isn't
// checked against IAM policies: in Google Cloud its access comes from
// Workspace admin roles, which gcp-local doesn't have.
func (h *Handler) ServeIdentity(w http.ResponseWriter, r *http.Request, rest string) bool {
	version, path, _ := strings.Cut(rest, "/")
	if version != "v1" {
		return false
	}
	head, tail, _ := strings.Cut(path, "/")
	collection, verb := cutVerb(head)
	s := h.Store
	// operation answers a change with a finished long-running operation.
	operation := func(typeURL string, response any, e *Error) {
		if e != nil {
			writeAPIError(w, e)
			return
		}
		op, err := s.Operation(typeURL, response)
		if err != nil {
			writeAPIError(w, errorf(500, "INTERNAL", "%v", err))
			return
		}
		// Cloud Identity's operations have no name. The Terraform provider
		// takes a group's ID from the operation's name when it has one.
		delete(op, "name")
		writeJSON(w, http.StatusOK, op)
	}
	switch {
	case collection == "operations" && verb == "" && tail != "" && r.Method == http.MethodGet:
		op, e := s.GetOperation("operations/" + tail)
		if e != nil {
			writeAPIError(w, e)
			return true
		}
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		w.Write(op)
		return true
	case collection != "groups":
		return false
	case tail == "" && verb == "" && r.Method == http.MethodPost:
		var g Group
		if !decode(w, r, &g) {
			return true
		}
		g, e := s.CreateGroup(g)
		operation(groupType, g, e)
	case tail == "" && verb == "" && r.Method == http.MethodGet:
		groups, e := s.ListGroups(r.URL.Query().Get("parent"))
		writeList(w, "groups", groups, e)
	case tail == "" && verb == "search" && r.Method == http.MethodGet:
		parent := ""
		if _, rest, ok := strings.Cut(r.URL.Query().Get("query"), "parent == '"); ok {
			parent, _, _ = strings.Cut(rest, "'")
		}
		groups, e := s.ListGroups(parent)
		writeList(w, "groups", groups, e)
	case tail == "" && verb == "lookup" && r.Method == http.MethodGet:
		g, e := s.LookupGroup(r.URL.Query().Get("groupKey.id"))
		if e != nil {
			writeAPIError(w, e)
			return true
		}
		writeJSON(w, http.StatusOK, map[string]string{"name": g.Name})
	case tail != "" && verb == "":
		return h.serveGroup(w, r, tail, operation)
	default:
		return false
	}
	return true
}

func (h *Handler) serveGroup(w http.ResponseWriter, r *http.Request, tail string, operation func(string, any, *Error)) bool {
	s := h.Store
	id, rest, _ := strings.Cut(tail, "/")
	name := "groups/" + id
	collection, verb := cutVerb(rest)
	switch {
	case rest == "" && r.Method == http.MethodGet:
		g, e := s.GetGroup(name)
		if e != nil {
			writeAPIError(w, e)
			return true
		}
		writeJSON(w, http.StatusOK, g)
	case rest == "" && r.Method == http.MethodPatch:
		var g Group
		if !decode(w, r, &g) {
			return true
		}
		mask := strings.Split(r.URL.Query().Get("updateMask"), ",")
		if mask[0] == "" {
			writeAPIError(w, errorf(400, "INVALID_ARGUMENT", "The update mask is empty: name the fields to change, such as displayName."))
			return true
		}
		g, e := s.UpdateGroup(name, g, mask)
		operation(groupType, g, e)
	case rest == "" && r.Method == http.MethodDelete:
		operation(emptyType, struct{}{}, s.DeleteGroup(name))
	case collection == "memberships" && verb == "" && r.Method == http.MethodPost:
		var in Membership
		if !decode(w, r, &in) {
			return true
		}
		m, e := s.CreateMembership(name, in.PreferredMemberKey, in.Roles)
		operation(membershipType, m, e)
	case collection == "memberships" && verb == "" && r.Method == http.MethodGet:
		ms, e := s.ListMemberships(name)
		writeList(w, "memberships", ms, e)
	case collection == "memberships" && verb == "lookup" && r.Method == http.MethodGet:
		m, e := s.LookupMembership(name, r.URL.Query().Get("memberKey.id"))
		if e != nil {
			writeAPIError(w, e)
			return true
		}
		writeJSON(w, http.StatusOK, map[string]string{"name": m.Name})
	case strings.HasPrefix(rest, "memberships/") && !strings.Contains(strings.TrimPrefix(rest, "memberships/"), "/") && r.Method == http.MethodGet:
		m, e := s.GetMembership(name + "/" + rest)
		if e != nil {
			writeAPIError(w, e)
			return true
		}
		writeJSON(w, http.StatusOK, m)
	case strings.HasPrefix(rest, "memberships/") && !strings.Contains(strings.TrimPrefix(rest, "memberships/"), "/") && r.Method == http.MethodDelete:
		operation(emptyType, struct{}{}, s.DeleteMembership(name+"/"+rest))
	default:
		return false
	}
	return true
}

// writeList answers a list call: {"key": [...]} (an empty array, not null).
func writeList[T any](w http.ResponseWriter, key string, items []T, e *Error) {
	if e != nil {
		writeAPIError(w, e)
		return
	}
	if items == nil {
		items = []T{}
	}
	writeJSON(w, http.StatusOK, map[string]any{key: items})
}
