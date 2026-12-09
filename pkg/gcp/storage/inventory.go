package storage

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

type inventoryDate struct{ Year, Month, Day int }

func (d inventoryDate) time() time.Time {
	if d.Year == 0 {
		return time.Time{}
	}
	return time.Date(d.Year, time.Month(d.Month), d.Day, 0, 0, 0, 0, time.UTC)
}

type inventoryConfig struct {
	Name      string `json:"name"`
	Frequency struct {
		Frequency          string
		StartDate, EndDate inventoryDate
	} `json:"frequencyOptions"`
	CSV *struct {
		Delimiter, RecordSeparator string
		HeaderRequired             bool
	} `json:"csvOptions"`
	Parquet json.RawMessage `json:"parquetOptions"`
	Report  struct {
		MetadataFields            []string
		StorageFilters            struct{ Bucket string }
		StorageDestinationOptions struct{ Bucket, DestinationPath string }
	} `json:"objectMetadataReportOptions"`
}

func (c inventoryConfig) interval() time.Duration {
	if c.Frequency.Frequency == "WEEKLY" {
		return 7 * 24 * time.Hour
	}
	return 24 * time.Hour
}

func (c inventoryConfig) next(now time.Time) time.Time {
	start := c.Frequency.StartDate.time()
	if start.After(now) {
		return start
	}
	if start.IsZero() {
		return now.Add(c.interval())
	}
	return start.Add((now.Sub(start)/c.interval() + 1) * c.interval())
}

func validateInventory(fields map[string]json.RawMessage) (inventoryConfig, error) {
	var c inventoryConfig
	if err := json.Unmarshal(mustJSON(fields), &c); err != nil {
		return c, badRequest("invalid", "Invalid inventory report configuration.")
	}
	if c.Parquet != nil {
		return c, notImplemented("Parquet inventory reports")
	}
	if c.CSV == nil {
		return c, badRequest("required", "CSV options are required.")
	}
	if c.Report.StorageFilters.Bucket == "" || c.Report.StorageDestinationOptions.Bucket == "" {
		return c, badRequest("required", "Inventory report source and destination buckets are required.")
	}
	if c.Frequency.Frequency != "" && c.Frequency.Frequency != "DAILY" && c.Frequency.Frequency != "WEEKLY" {
		return c, badRequest("invalid", "Inventory frequency must be DAILY or WEEKLY.")
	}
	if d := c.CSV.Delimiter; d != "" && (utf8.RuneCountInString(d) != 1 || strings.ContainsAny(d, "\r\n\"\x00")) {
		return c, badRequest("invalid", "Invalid CSV delimiter.")
	}
	if sep := c.CSV.RecordSeparator; sep != "" && sep != "\n" && sep != "\r\n" {
		return c, badRequest("invalid", "Invalid CSV record separator.")
	}
	return c, nil
}

func (s *Service) serveInventory(w http.ResponseWriter, r *http.Request, segs []string) error {
	if len(segs) < 5 || len(segs) > 6 || segs[0] != "projects" || segs[2] != "locations" || segs[4] != "reportConfigs" {
		return notFound("Not found.")
	}
	project := segs[1]
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return badRequest("invalid", "Invalid project.")
	}
	prefix := strings.Join(segs[:5], "/") + "/"
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return err
	}
	if len(segs) == 5 {
		switch r.Method {
		case http.MethodGet:
			rows, err := db.Query(`SELECT spec FROM inventory_configs WHERE substr(name,1,length(?))=? ORDER BY name`, prefix, prefix)
			if err != nil {
				return err
			}
			defer rows.Close()
			configs := []json.RawMessage{}
			for rows.Next() {
				var spec string
				if err := rows.Scan(&spec); err != nil {
					return err
				}
				configs = append(configs, json.RawMessage(spec))
			}
			if err := rows.Err(); err != nil {
				return err
			}
			return writeJSON(w, http.StatusOK, map[string]any{"reportConfigs": configs})
		case http.MethodPost:
			var fields map[string]json.RawMessage
			if err := decodeJSON(r, &fields); err != nil {
				return err
			}
			id := randomID()
			name := prefix + id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
			return s.saveInventory(w, db, name, nil, fields)
		default:
			return methodNotAllowed()
		}
	}
	name := prefix + segs[5]
	var spec string
	err = db.QueryRow(`SELECT spec FROM inventory_configs WHERE name=?`, name).Scan(&spec)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound("Inventory report configuration not found.")
	}
	if err != nil {
		return err
	}
	switch r.Method {
	case http.MethodGet:
		return writeJSON(w, http.StatusOK, json.RawMessage(spec))
	case http.MethodPatch:
		var fields, old map[string]json.RawMessage
		if err := decodeJSON(r, &fields); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(spec), &old); err != nil {
			return err
		}
		return s.saveInventory(w, db, name, old, fields)
	case http.MethodDelete:
		if _, err := db.Exec(`DELETE FROM inventory_configs WHERE name=?`, name); err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, struct{}{})
	default:
		return methodNotAllowed()
	}
}

func (s *Service) saveInventory(w http.ResponseWriter, db *sql.DB, name string, old, patch map[string]json.RawMessage) error {
	fields := nonNilRaw(mergeExtra(old, patch))
	c, err := validateInventory(fields)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	fields["name"] = mustJSON(name)
	fields["updateTime"] = mustJSON(now)
	if old == nil {
		fields["createTime"] = mustJSON(now)
	} else {
		fields["createTime"] = old["createTime"]
	}
	_, err = db.Exec(`INSERT INTO inventory_configs(name,spec,next_at) VALUES(?,?,?) ON CONFLICT(name)
		DO UPDATE SET spec=excluded.spec,next_at=excluded.next_at`, name, string(mustJSON(fields)), micros(c.next(now)))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, fields)
}

type dueInventory struct {
	db   *sql.DB
	spec string
	at   int64
}

func (s *Service) dueInventories(now time.Time) ([]dueInventory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []dueInventory
	for _, db := range s.dbs {
		rows, err := db.Query(`SELECT spec,next_at FROM inventory_configs WHERE next_at<=? ORDER BY next_at,name`, micros(now))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			d := dueInventory{db: db}
			if err := rows.Scan(&d.spec, &d.at); err != nil {
				rows.Close()
				return nil, err
			}
			due = append(due, d)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return due, nil
}

func (s *Service) writeDueInventories() error {
	now := s.now().UTC()
	due, err := s.dueInventories(now)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range due {
		if err := s.writeInventory(d, now); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) writeInventory(d dueInventory, now time.Time) error {
	var c inventoryConfig
	if err := json.Unmarshal([]byte(d.spec), &c); err != nil {
		return err
	}
	at := fromMicros(d.at)
	end := c.Frequency.EndDate.time()
	if !end.IsZero() && at.After(end) {
		_, err := d.db.Exec(`UPDATE inventory_configs SET next_at=? WHERE name=? AND spec=? AND next_at=?`, micros(time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)), c.Name, d.spec, d.at)
		return err
	}
	source := c.Report.StorageFilters.Bucket
	b, err := s.GetBucket(source, conditions{})
	if err != nil {
		return err
	}
	objects, err := s.ListObjects(source, "", true)
	if err != nil {
		return err
	}
	fields := c.Report.MetadataFields
	if len(fields) == 0 {
		fields = []string{"project", "bucket", "name", "location", "size", "timeCreated", "updated", "storageClass", "generation"}
	}
	var data, record bytes.Buffer
	writer := csv.NewWriter(&record)
	if c.CSV.Delimiter != "" {
		writer.Comma, _ = utf8.DecodeRuneInString(c.CSV.Delimiter)
	}
	write := func(row []string) error {
		record.Reset()
		if err := writer.Write(row); err != nil {
			return err
		}
		writer.Flush()
		if err := writer.Error(); err != nil {
			return err
		}
		data.Write(bytes.TrimSuffix(record.Bytes(), []byte("\n")))
		data.WriteString(firstNonEmpty(c.CSV.RecordSeparator, "\n"))
		return nil
	}
	if c.CSV.HeaderRequired {
		if err := write(fields); err != nil {
			return err
		}
	}
	for _, obj := range objects {
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal(mustJSON(renderObject(obj, "", false)), &metadata); err != nil {
			return err
		}
		metadata["project"] = mustJSON(b.Project)
		metadata["location"] = mustJSON(b.Location)
		values := make([]string, len(fields))
		for i, field := range fields {
			if v := metadata[field]; v != nil && json.Unmarshal(v, &values[i]) != nil {
				values[i] = string(v)
			}
		}
		if err := write(values); err != nil {
			return err
		}
	}
	id := path.Base(c.Name)
	stamp := at.Format("2006-01-02T15:04")
	destination := c.Report.StorageDestinationOptions
	prefix := strings.NewReplacer("{report-config-id}", id, "{datetime}", stamp).Replace(destination.DestinationPath)
	name := path.Join(prefix, id+"_"+stamp+"_0.csv")
	if err := s.WriteObject(destination.Bucket, name, "text/csv", &data); err != nil {
		return err
	}
	next := at.Add((now.Sub(at)/c.interval() + 1) * c.interval())
	_, err = d.db.Exec(`UPDATE inventory_configs SET next_at=? WHERE name=? AND spec=? AND next_at=?`, micros(next), c.Name, d.spec, d.at)
	return err
}
