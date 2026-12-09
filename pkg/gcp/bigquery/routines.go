package bigquery

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/bqsql"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/local"
	bq "google.golang.org/api/bigquery/v2"
)

func (h *handler) listRoutines() (*reply, error) {
	ctx := h.r.Context()
	dataset := "/bigquery/v2/projects/" + h.rt.project + "/datasets/" + h.rt.dataset
	exists, err := h.s.forward(ctx, h.em, http.MethodGet, dataset, "", "", nil)
	if err != nil || exists.status >= 300 {
		return exists, err
	}

	// The pinned emulator stores routines in its SQLite metadata catalog,
	// including routines created by DDL and ones from previous launches.
	file := filepath.Join(gcplocal.ProjectDir(h.s.stateDir, h.rt.project), "bigquery", "bigquery.db")
	dsn := (&url.URL{Scheme: "file", Path: file, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}).String()
	db, err := sql.Open(local.SQLiteDriver, dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT metadata FROM routines WHERE projectID=? AND datasetID=? ORDER BY id`, h.rt.project, h.rt.dataset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := map[string]json.RawMessage{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var routine bq.Routine
		if err := json.Unmarshal([]byte(raw), &routine); err != nil {
			return nil, err
		}
		if routine.RoutineReference != nil {
			byID[routine.RoutineReference.RoutineId] = json.RawMessage(raw)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	local, err := h.s.projectDB(h.rt.project)
	if err != nil {
		return nil, err
	}
	prefix := h.routineResource("")
	current, err := local.QueryContext(ctx, `SELECT name,routine FROM bigquery_routines WHERE substr(name,1,length(?))=?`, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer current.Close()
	for current.Next() {
		var name string
		var raw []byte
		if err := current.Scan(&name, &raw); err != nil {
			return nil, err
		}
		byID[strings.TrimPrefix(name, prefix)] = json.RawMessage(raw)
	}
	if err := current.Err(); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	items := make([]json.RawMessage, 0, len(ids))
	for _, id := range ids {
		items = append(items, byID[id])
	}
	page, next, err := listPage(items, h.r)
	if err != nil {
		return nil, err
	}
	return jsonReply(map[string]any{"routines": page, "nextPageToken": next})
}

const routinesMigration = `
CREATE TABLE bigquery_routines (
 name TEXT PRIMARY KEY,
 routine BLOB NOT NULL
);
`

func (h *handler) routineResource(name string) string {
	return "projects/" + h.rt.project + "/datasets/" + h.rt.dataset + "/routines/" + name
}

func (h *handler) routineRequest(id string) (*reply, error) {
	ctx := h.r.Context()
	db, err := h.s.projectDB(h.rt.project)
	if err != nil {
		return nil, err
	}
	var old bq.Routine
	if h.method != http.MethodPost {
		var raw []byte
		err := db.QueryRowContext(ctx, `SELECT routine FROM bigquery_routines WHERE name=?`, h.routineResource(id)).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return h.pass()
		}
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &old); err != nil {
			return nil, err
		}
	}
	switch h.method {
	case http.MethodGet:
		return jsonReply(old)
	case http.MethodDelete:
		stmt := "DROP " + routineSQLKind(old.RoutineType) + " IF EXISTS " + (bqsql.Table{Project: h.rt.project, Dataset: h.rt.dataset, Name: id}).SQL()
		res, err := h.runRoutineSQL(stmt)
		if err != nil || res.status >= 300 {
			return res, err
		}
		_, err = db.ExecContext(ctx, `DELETE FROM bigquery_routines WHERE name=?`, h.routineResource(id))
		if err != nil {
			return nil, err
		}
		return &reply{status: http.StatusNoContent}, iampolicy.Delete(db, h.routineResource(id))
	case http.MethodPost, http.MethodPut:
		var input bq.Routine
		if err := json.Unmarshal(h.body, &input); err != nil {
			return nil, invalid(err.Error())
		}
		if h.method == http.MethodPost && input.RoutineReference != nil {
			id = input.RoutineReference.RoutineId
		}
		if !policyID.MatchString(id) || routineSQLKind(input.RoutineType) == "" || input.Language != "SQL" || strings.TrimSpace(input.DefinitionBody) == "" {
			return nil, invalid("A valid SQL routine ID, routine type, language and definition body are required.")
		}
		input.RoutineReference = &bq.RoutineReference{ProjectId: h.rt.project, DatasetId: h.rt.dataset, RoutineId: id}
		var res *reply
		if h.method == http.MethodPost {
			var found int
			scanErr := db.QueryRowContext(ctx, `SELECT 1 FROM bigquery_routines WHERE name=?`, h.routineResource(id)).Scan(&found)
			if scanErr == nil {
				return nil, &apiError{http.StatusConflict, "duplicate", "Already Exists: Routine " + id}
			}
			if !errors.Is(scanErr, sql.ErrNoRows) {
				return nil, scanErr
			}
			h.body, _ = json.Marshal(input)
			res, err = h.pass()
		} else {
			stmt, buildErr := routineReplaceSQL(&input)
			if buildErr != nil {
				return nil, buildErr
			}
			res, err = h.runRoutineSQL(stmt)
		}
		if err != nil || res.status >= 300 {
			return res, err
		}
		input.CreationTime = old.CreationTime
		if input.CreationTime == 0 {
			input.CreationTime = h.now()
		}
		input.LastModifiedTime = h.now()
		raw, _ := json.Marshal(input)
		_, err = db.ExecContext(ctx, `INSERT INTO bigquery_routines VALUES (?,?) ON CONFLICT(name) DO UPDATE SET routine=excluded.routine`, h.routineResource(id), raw)
		if err != nil {
			return nil, err
		}
		return jsonReply(input)
	default:
		return h.pass()
	}
}

func routineSQLKind(kind string) string {
	switch kind {
	case "SCALAR_FUNCTION":
		return "FUNCTION"
	case "TABLE_VALUED_FUNCTION":
		return "TABLE FUNCTION"
	case "PROCEDURE":
		return "PROCEDURE"
	default:
		return ""
	}
}

func routineReplaceSQL(r *bq.Routine) (string, error) {
	ref := r.RoutineReference
	name := (bqsql.Table{Project: ref.ProjectId, Dataset: ref.DatasetId, Name: ref.RoutineId}).SQL()
	var args []string
	for _, arg := range r.Arguments {
		if !policyID.MatchString(arg.Name) || arg.DataType == nil || !policyID.MatchString(arg.DataType.TypeKind) {
			return "", invalid("Routine updates require named arguments with scalar SQL types.")
		}
		args = append(args, bqsql.Quote(arg.Name)+" "+arg.DataType.TypeKind)
	}
	stmt := "CREATE OR REPLACE " + routineSQLKind(r.RoutineType) + " " + name + "(" + strings.Join(args, ",") + ")"
	if r.ReturnType != nil {
		if !policyID.MatchString(r.ReturnType.TypeKind) {
			return "", invalid("Invalid routine return type.")
		}
		stmt += " RETURNS " + r.ReturnType.TypeKind
	}
	if r.RoutineType == "PROCEDURE" {
		return stmt + " " + r.DefinitionBody, nil
	}
	return stmt + " AS (" + r.DefinitionBody + ")", nil
}

func (h *handler) runRoutineSQL(query string) (*reply, error) {
	body, _ := json.Marshal(map[string]any{"query": query, "useLegacySql": false})
	return h.s.forward(h.r.Context(), h.em, http.MethodPost, "/bigquery/v2/projects/"+h.rt.project+"/queries", "", "", body)
}
