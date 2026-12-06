// Command genroles writes pkg/gcp/iamcheck/roles.json: the predefined roles of
// the services gcp-local enforces IAM for, and their permissions, read from
// Google's role reference (https://cloud.google.com/iam/docs/roles-permissions/SERVICE).
// Each role keeps the permissions of those services and of project
// lookups; the rest (monitoring.*, the services' console helpers) can't be
// asked for here. Run it from the repository root:
//
//	go run ./pkg/gcp/iamcheck/genroles
package main

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// pages are the reference pages, one per service.
var pages = []string{"storage", "secretmanager", "cloudkms", "cloudtasks", "iam", "pubsub", "resourcemanager", "container", "cloudsql", "run", "bigquery", "logging", "cloudfunctions"}

// keep are the permission prefixes gcp-local can check.
var keep = []string{"logging.buckets.write", "logging.logEntries.route", "bigquery.tables.updateData", "storage.", "secretmanager.", "cloudkms.", "cloudtasks.", "iam.serviceAccounts.",
	"cloudsql.instances.connect", "cloudsql.instances.get", "cloudsql.instances.login", "iam.serviceAccountKeys.", "iam.roles.", "iam.denypolicies.", "pubsub.", "resourcemanager.projects.", "run.routes.invoke", "cloudfunctions.functions.invoke", "resourcemanager.folders.", "resourcemanager.organizations."}

const out = "pkg/gcp/iamcheck/roles.json"

// File is roles.json.
type File struct {
	Source  string              `json:"source"`
	Fetched string              `json:"fetched"`
	Roles   map[string][]string `json:"roles"`
}

func main() {
	f := File{Source: "https://cloud.google.com/iam/docs/roles-permissions/{" + strings.Join(pages, ",") + "}",
		Fetched: time.Now().UTC().Format("2006-01-02"), Roles: map[string][]string{}}
	for _, page := range pages {
		body, err := fetch("https://cloud.google.com/iam/docs/roles-permissions/" + page)
		if err != nil {
			log.Fatal(err)
		}
		roles := Parse(body)
		if len(roles) == 0 {
			log.Fatalf("%s: no roles found; the page's layout may have changed", page)
		}
		for r, ps := range roles {
			// The Container page contributes only the cluster lookup permission.
			// Other service permissions come from their own reference pages.
			if page == "container" {
				ps = slices.DeleteFunc(ps, func(p string) bool { return p != "container.clusters.get" })
			}
			if ps = Keep(ps); len(ps) > 0 {
				merged := append(f.Roles[r], ps...)
				slices.Sort(merged)
				f.Roles[r] = slices.Compact(merged)
			}
		}
	}
	data, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(out, append(data, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("wrote %s: %d roles\n", out, len(f.Roles))
}

func fetch(url string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	// The pages list roles in full only for a browser.
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; gcp-local genroles)")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", url, res.Status)
	}
	b, err := io.ReadAll(res.Body)
	return string(b), err
}

var (
	roleTitle = regexp.MustCompile(`<h4 class="role-title[^"]*" id="([^"]+)"`)
	code      = regexp.MustCompile(`(?s)<code[^>]*>(.*?)</code>`)
	tag       = regexp.MustCompile(`<[^>]+>`)
)

// Parse reads a reference page: each role is an <h4 id="ROLE"> followed by
// a cell of <code> permissions (with <wbr> breaks inside long names).
func Parse(page string) map[string][]string {
	roles := map[string][]string{}
	for _, m := range roleTitle.FindAllStringSubmatchIndex(page, -1) {
		id := page[m[2]:m[3]]
		start := strings.Index(page[m[1]:], `<td class="role-permissions">`)
		if start < 0 {
			continue
		}
		cell := page[m[1]+start:]
		if end := strings.Index(cell, "</td>"); end >= 0 {
			cell = cell[:end]
		}
		seen := map[string]bool{}
		for _, c := range code.FindAllStringSubmatch(cell, -1) {
			if p := html.UnescapeString(tag.ReplaceAllString(c[1], "")); p != "" && !seen[p] {
				seen[p] = true
				roles["roles/"+id] = append(roles["roles/"+id], p)
			}
		}
	}
	return roles
}

// Keep keeps the permissions gcp-local can check, sorted.
func Keep(ps []string) []string {
	var out []string
	for _, p := range ps {
		if p == "container.clusters.get" {
			out = append(out, p)
			continue
		}
		for _, k := range keep {
			if strings.HasPrefix(p, k) {
				out = append(out, p)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}
