package ssm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const resourceMigration = `CREATE TABLE ssm_resources (
	region TEXT NOT NULL, kind TEXT NOT NULL, id TEXT NOT NULL, body BLOB NOT NULL,
	PRIMARY KEY(region, kind, id)
)`

func (s *Service) save(ctx context.Context, kind, id string, value any) error {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return err
	}
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO ssm_resources VALUES (?, ?, ?, ?)
		ON CONFLICT(region, kind, id) DO UPDATE SET body=excluded.body`, c.Region, kind, id, body)
	return err
}

func (s *Service) remove(ctx context.Context, kind, id string) error {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM ssm_resources WHERE region=? AND kind=? AND id=?`, c.Region, kind, id)
	return err
}

func readResource[T any](s *Service, ctx context.Context, kind, id string) (T, error) {
	var result T
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return result, err
	}
	var body []byte
	if err := db.QueryRowContext(ctx, `SELECT body FROM ssm_resources WHERE region=? AND kind=? AND id=?`, c.Region, kind, id).Scan(&body); err != nil {
		return result, err
	}
	return result, json.Unmarshal(body, &result)
}

func listResources[T any](s *Service, ctx context.Context, kind string) ([]T, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT body FROM ssm_resources WHERE region=? AND kind=? ORDER BY id`, c.Region, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []T
	for rows.Next() {
		var value T
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &value); err != nil {
			return nil, err
		}
		result = append(result, value)
	}
	return result, rows.Err()
}

func missing(err error) bool { return errors.Is(err, sql.ErrNoRows) }

func stamp(t time.Time) *Time { return &Time{Time: t} }

func pointer[T any](v T) *T { return &v }

func page[T any](items []T, limit int, token string) ([]T, string, error) {
	offset := 0
	if token != "" {
		var err error
		offset, err = strconv.Atoi(token)
		if err != nil || offset < 0 || offset > len(items) {
			return nil, "", ssmerr("InvalidNextToken", "The next token is invalid.")
		}
	}
	if limit > 0 && limit < len(items)-offset {
		return items[offset : offset+limit], strconv.Itoa(offset + limit), nil
	}
	return items[offset:], "", nil
}

func registerSSM[I, O any](s *Service, name string, h func(context.Context, *I) (*O, error)) {
	protocol.Register(s.table, name, h)
}

func serial[I, O any](s *Service, h func(context.Context, *I) (*O, error)) func(context.Context, *I) (*O, error) {
	return func(ctx context.Context, in *I) (*O, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return h(ctx, in)
	}
}

func (s *Service) changeResourceTags(ctx context.Context, kind, id string, change func([]Tag) ([]Tag, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "Document":
		r, err := s.editableDocument(ctx, id)
		if err != nil {
			return err
		}
		latest := &r.Versions[len(r.Versions)-1]
		latest.Tags, err = change(latest.Tags)
		if err != nil {
			return err
		}
		return s.save(ctx, documents, id, r)
	case "Association":
		r, err := s.association(ctx, id, "", "")
		if err != nil {
			return err
		}
		r.Tags, err = change(r.Tags)
		if err != nil {
			return err
		}
		return s.save(ctx, associations, id, r)
	default:
		return s.withParam(ctx, kind, id, func(r *paramRec) error {
			tags, err := change(r.Tags)
			if err == nil {
				r.Tags = tags
			}
			return err
		})
	}
}

func (s *Service) resourceTags(ctx context.Context, kind, id string) ([]Tag, error) {
	switch kind {
	case "Document":
		r, err := s.lookupDocument(ctx, id)
		if err != nil {
			var api *protocol.Error
			if errors.As(err, &api) && api.Code == "InvalidDocument" {
				err = ssmerr("InvalidResourceId", "The specified document does not exist.")
			}
			return nil, err
		}
		return r.Versions[len(r.Versions)-1].Tags, nil
	case "Association":
		r, err := s.association(ctx, id, "", "")
		return r.Tags, err
	default:
		db, c, err := s.db(ctx)
		if err != nil {
			return nil, err
		}
		ref, err := resourceName(c, kind, id)
		if err != nil {
			return nil, err
		}
		r, err := findParam(ctx, db, c.Region, ref)
		if err != nil {
			return nil, ssmerr("InvalidResourceId", "The resource ID isn't valid. Verify that you entered the correct ID and try again.")
		}
		return r.Tags, nil
	}
}
