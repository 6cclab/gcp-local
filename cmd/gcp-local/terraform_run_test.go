package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func init() {
	for i := range examples {
		ex := &examples[i]
		if ex.dir != "run" {
			continue
		}
		ex.resources++
		ex.imports = append(ex.imports, importCheck{
			addr:  "google_cloud_run_domain_mapping.web",
			id:    "locations/europe-west1/namespaces/my-project/domainmappings/web.example.com",
			shows: []string{`"web.example.com"`},
		})
		ex.afterImports = checkRunTrafficAndDomain
	}
}

func checkRunTrafficAndDomain(t *testing.T, base int, run func(...string) string) {
	t.Helper()
	vars := []string{"-var=revision=web-next", "-var=previous_revision=web-initial"}
	run(append([]string{"apply", "-auto-approve", "-input=false"}, vars...)...)
	run(append([]string{"plan", "-detailed-exitcode", "-input=false"}, vars...)...)
	for _, host := range []string{"web.example.com", "preview---web.europe-west1.my-project.localhost"} {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://localhost:%d/", base+6), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(body), "Congratulations") {
			t.Errorf("%s: %d %.200s", host, res.StatusCode, body)
		}
	}
}
