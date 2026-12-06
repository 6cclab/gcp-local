package bigquery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	bq "google.golang.org/api/bigquery/v2"
)

// StreamRows writes a batch to a table with a fixed schema in an existing dataset.
func (s *Service) StreamRows(ctx context.Context, table string, definition *bq.TableSchema, batch *bq.TableDataInsertAllRequest) error {
	project, path, err := tablePath(table)
	if err != nil {
		return err
	}
	parts := strings.Split(table, ".")
	links, err := s.linked(project)
	if err != nil {
		return err
	}
	for _, link := range links {
		if link.ID == parts[1] {
			return fmt.Errorf("linked datasets are read-only")
		}
	}
	em, err := s.emulatorFor(ctx, project)
	if err != nil {
		return err
	}
	em.writes.Lock()
	defer em.writes.Unlock()

	_, err = s.schemaOf(ctx, em, path)
	if errors.Is(err, ErrTableNotFound) {
		body, err := json.Marshal(&bq.Table{
			TableReference: &bq.TableReference{ProjectId: project, DatasetId: parts[1], TableId: parts[2]},
			Schema:         definition,
		})
		if err != nil {
			return err
		}
		res, err := s.forward(ctx, em, http.MethodPost, path[:strings.LastIndexByte(path, '/')], "", "", body)
		if err != nil {
			return err
		}
		if res.status >= 300 && res.status != http.StatusConflict {
			return fmt.Errorf("create table: %d %s", res.status, res.body)
		}
	} else if err != nil {
		return err
	}
	body, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	res, err := s.forward(ctx, em, http.MethodPost, path+"/insertAll", "", "", body)
	if err != nil {
		return err
	}
	var out bq.TableDataInsertAllResponse
	if res.status >= 300 {
		return fmt.Errorf("insert rows: %d %s", res.status, res.body)
	}
	if err := json.Unmarshal(res.body, &out); err != nil {
		return err
	}
	if len(out.InsertErrors) != 0 {
		return fmt.Errorf("%w: %s", ErrRowsRejected, res.body)
	}
	return nil
}
