package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The Tasks, Scheduler and KMS examples grew with the gaps closed in them: a
// queue that logs every attempt, a job on the cron.yaml schedule syntax, and
// a raw key, an import job, an import-only key and an Autokey key handle.
// They add to the shared examples list's entries, so they're counted and
// checked here.
func init() {
	for i := range examples {
		ex := &examples[i]
		switch ex.dir {
		case "tasks":
			ex.resources++ // the audit queue
		case "scheduler":
			ex.resources++ // the second-Monday job
			base := ex.afterApply
			ex.afterApply = func(t *testing.T, port int, output func(string) string) {
				base(t, port, output)
				checkLegacySchedule(t, port)
			}
		case "kms":
			ex.resources += 7 // raw key, import job, import-only key, folder, project, Autokey config, key handle
			// The Autokey folder sits under the organization gcp-local's config names.
			ex.config = map[string]any{"organization": map[string]string{"id": "123456789012", "display_name": "example.com"}}
			base := ex.afterApply
			ex.afterApply = func(t *testing.T, port int, output func(string) string) {
				base(t, port, output)
				checkKMSGaps(t, port, output)
			}
		}
	}
}

func gapsGetJSON(t *testing.T, url string, into any) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("GET %s: %d", url, res.StatusCode)
	}
	if err := json.NewDecoder(res.Body).Decode(into); err != nil {
		t.Fatal(err)
	}
}

// checkLegacySchedule: "2nd monday of month 09:00" in Lisbon next runs on a
// Monday between the 8th and the 14th, at 09:00 there.
func checkLegacySchedule(t *testing.T, base int) {
	var job struct{ ScheduleTime string }
	gapsGetJSON(t, fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/jobs/second-monday-review", base+10), &job)
	next, err := time.Parse(time.RFC3339Nano, job.ScheduleTime)
	if err != nil {
		t.Fatalf("schedule time %q: %v", job.ScheduleTime, err)
	}
	lisbon, _ := time.LoadLocation("Europe/Lisbon")
	local := next.In(lisbon)
	if local.Weekday() != time.Monday || local.Day() < 8 || local.Day() > 14 || local.Hour() != 9 || local.Minute() != 0 {
		t.Errorf("next run %s isn't the second Monday at 09:00 in Lisbon", local)
	}
}

func checkKMSGaps(t *testing.T, base int, output func(string) string) {
	api := fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/keyRings/app", base+11)
	var job struct {
		State     string
		PublicKey struct{ Pem string }
	}
	gapsGetJSON(t, api+"/importJobs/migration", &job)
	if job.State != "ACTIVE" || !strings.Contains(job.PublicKey.Pem, "BEGIN PUBLIC KEY") {
		t.Errorf("import job: %+v", job)
	}
	res, err := http.Post(api+"/cryptoKeys/raw-gcm/cryptoKeyVersions/1:rawEncrypt", "application/json", strings.NewReader(`{"plaintext":"c2VjcmV0"}`))
	if err != nil {
		t.Fatal(err)
	}
	var enc struct{ Ciphertext, InitializationVector string }
	json.NewDecoder(res.Body).Decode(&enc)
	res.Body.Close()
	if res.StatusCode != 200 || enc.Ciphertext == "" || enc.InitializationVector == "" {
		t.Errorf("rawEncrypt: %d %+v", res.StatusCode, enc)
	}
	want := "projects/my-project/locations/europe-west1/keyRings/autokey/cryptoKeys/bucket-key"
	if got := output("bucket_key"); got != want {
		t.Errorf("key handle's key: %s, want %s", got, want)
	}
	var key struct{ Purpose, Primary any }
	gapsGetJSON(t, fmt.Sprintf("http://localhost:%d/v1/%s", base+11, want), &key)
	if key.Purpose != "ENCRYPT_DECRYPT" {
		t.Errorf("autokey key: %+v", key)
	}
}
