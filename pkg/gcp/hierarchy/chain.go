// Package hierarchy emulates the Resource Manager hierarchy above projects:
// one organization (from the config), folders under it, and Cloud Identity
// groups, with the IAM policies of organizations and folders. The IAM guard
// reads it through iamcheck.Hierarchy, so a binding on a folder or the
// organization, or one naming a group, grants access below it.
package hierarchy

import (
	"slices"
	"strings"
)

// MaxFolderDepth is how many folders can sit on top of each other: a folder
// at the limit can't have a child folder.
const MaxFolderDepth = 10

// Chain returns the resources above start, nearest first: for a project in
// folders/2 inside folders/1 inside organizations/9 it returns
// ["folders/2", "folders/1", "organizations/9"]. parent gives a resource's
// parent, or "" when it has none. A loop in the data ends the walk instead
// of repeating it.
func Chain(start string, parent func(string) string) []string {
	var chain []string
	seen := map[string]bool{start: true}
	for p := parent(start); p != "" && !seen[p]; p = parent(p) {
		seen[p] = true
		chain = append(chain, p)
	}
	return chain
}

// FolderDepth is how many folders there are from name up to the top,
// counting name itself when it is a folder: 1 for a folder directly under
// the organization.
func FolderDepth(name string, parent func(string) string) int {
	n := 0
	if strings.HasPrefix(name, "folders/") {
		n++
	}
	for _, a := range Chain(name, parent) {
		if strings.HasPrefix(a, "folders/") {
			n++
		}
	}
	return n
}

// Closure returns the groups member belongs to, directly or through groups
// that contain other groups, sorted. member is an email as a group lists it
// and groupsOf returns the emails of the groups that list one directly. All
// emails compare in lower case.
func Closure(member string, groupsOf func(member string) []string) []string {
	member = strings.ToLower(member)
	seen := map[string]bool{member: true}
	queue := []string{member}
	var out []string
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, g := range groupsOf(next) {
			g = strings.ToLower(g)
			if !seen[g] {
				seen[g] = true
				out = append(out, g)
				queue = append(queue, g)
			}
		}
	}
	slices.Sort(out)
	return out
}
