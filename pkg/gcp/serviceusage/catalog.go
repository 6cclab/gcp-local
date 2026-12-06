package serviceusage

import (
	"database/sql"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Names are listed without the googleapis.com suffix.
const available = "aiplatform alloydb analyticshub apigateway apptopology artifactregistry bigtable bigquery bigqueryconnection bigquerydatapolicy bigquerydatatransfer bigquerymigration bigqueryreservation bigquerystorage certificatemanager cloudapis cloudbilling cloudbuild clouddeploy clouderrorreporting cloudfunctions cloudkms cloudresourcemanager cloudscheduler cloudtasks cloudtrace compute container containerregistry dataform dataplex dataproc datastore dns eventarc eventarcpublishing firebase firebaseappcheck firebasedatabase firebaseextensions firebasehosting firebaserules firebasestorage firestore iam iamcredentials identitytoolkit logging managedkafka monitoring networkconnectivity orgpolicy pubsub redis run runtimeconfig secretmanager securetoken servicedirectory servicemanagement servicenetworking serviceusage spanner sql-component sqladmin storage storage-api storage-component sts telemetry vpcaccess workflows workflowexecutions"

// https://cloud.google.com/service-usage/docs/enabled-service
const defaultServices = "analyticshub apptopology bigquery bigqueryconnection bigquerydatapolicy bigquerydatatransfer bigquerymigration bigqueryreservation bigquerystorage cloudapis cloudtrace dataform dataplex datastore logging monitoring servicemanagement serviceusage sql-component storage storage-api storage-component telemetry"

const apiSuffix = ".googleapis.com"

var dependencies = map[string][]string{
	"run":                {"artifactregistry", "containerregistry"},
	"cloudfunctions":     {"cloudbuild", "run", "artifactregistry"},
	"container":          {"compute"},
	"dataproc":           {"compute"},
	"eventarcpublishing": {"eventarc"},
	"workflowexecutions": {"workflows"},
	"bigquerystorage":    {"bigquery"},
}

func dependencyClosure(names []string, reverse bool) []string {
	seen := make(map[string]bool)
	var visit func(string)
	visit = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		short, ok := strings.CutSuffix(name, apiSuffix)
		if !ok {
			return
		}
		if !reverse {
			for _, dep := range dependencies[short] {
				visit(dep + apiSuffix)
			}
			return
		}
		for candidate, deps := range dependencies {
			if slices.Contains(deps, short) {
				visit(candidate + apiSuffix)
			}
		}
	}
	for _, name := range names {
		visit(name)
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (s *Service) setServicesLocked(project string, names []string, enabled bool) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, name := range names {
		if _, err := tx.Exec(`INSERT INTO su_services (name, enabled) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET enabled = excluded.enabled`, name, enabled); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) listStates(db *sql.DB) (map[string]bool, error) {
	states := make(map[string]bool)
	for _, name := range strings.Fields(available) {
		states[name+apiSuffix] = false
	}
	for _, name := range strings.Fields(defaultServices) {
		states[name+apiSuffix] = true
	}
	rows, err := db.Query(`SELECT name, enabled FROM su_services`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var enabled bool
		if err := rows.Scan(&name, &enabled); err != nil {
			return nil, err
		}
		states[name] = enabled
	}
	return states, rows.Err()
}

func (s *Service) disableLocked(project, name string, cascade bool) error {
	var enabled []string
	for _, dependent := range dependencyClosure([]string{name}, true) {
		if dependent == name {
			continue
		}
		on, err := s.stateLocked(project, dependent)
		if err != nil {
			return err
		}
		if on {
			enabled = append(enabled, dependent)
		}
	}
	if len(enabled) > 0 && !cascade {
		return status.Errorf(codes.FailedPrecondition, "The service %s is depended on by the following active service(s): %s. Please remove the active dependent services or provide the disable_dependent_services flag to disable them.", name, strings.Join(enabled, ", "))
	}
	return s.setServicesLocked(project, append(enabled, name), false)
}
