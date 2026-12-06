package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

type bulkRestoreRequest struct {
	MatchGlob             string    `json:"matchGlob,omitempty"`
	MatchGlobs            []string  `json:"matchGlobs,omitempty"`
	SoftDeletedAfterTime  time.Time `json:"softDeletedAfterTime,omitzero"`
	SoftDeletedBeforeTime time.Time `json:"softDeletedBeforeTime,omitzero"`
	CreatedAfterTime      time.Time `json:"createdAfterTime,omitzero"`
	CreatedBeforeTime     time.Time `json:"createdBeforeTime,omitzero"`
	AllowOverwrite        bool      `json:"allowOverwrite"`
	CopySourceACL         bool      `json:"copySourceAcl"`
}

func compileRestoreGlob(glob string) (*regexp.Regexp, error) {
	var pattern strings.Builder
	pattern.WriteByte('^')
	depth := 0
	for i := 0; i < len(glob); i++ {
		switch glob[i] {
		case '*':
			switch {
			case strings.HasPrefix(glob[i:], "**/"):
				pattern.WriteString("(?:.*/)?")
				i += 2
			case strings.HasPrefix(glob[i:], "**"):
				pattern.WriteString("(?s:.*)")
				i++
			default:
				pattern.WriteString("[^/]*")
			}
		case '?':
			pattern.WriteString("[^/]")
		case '{':
			pattern.WriteString("(?:")
			depth++
		case ',':
			if depth > 0 {
				pattern.WriteByte('|')
			} else {
				pattern.WriteByte(',')
			}
		case '}':
			pattern.WriteByte(')')
			depth--
		case '[':
			end := strings.IndexByte(glob[i+1:], ']')
			if end < 0 {
				return nil, badRequest("invalid", "Invalid match glob.")
			}
			end += i + 1
			class := glob[i+1 : end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			pattern.WriteString("[" + class + "]")
			i = end
		case '\\':
			i++
			if i == len(glob) {
				return nil, badRequest("invalid", "Invalid match glob.")
			}
			pattern.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		default:
			pattern.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		}
	}
	pattern.WriteByte('$')
	return regexp.Compile(pattern.String())
}

func (r bulkRestoreRequest) globs() ([]*regexp.Regexp, error) {
	var patterns []*regexp.Regexp
	globs := r.MatchGlobs
	if r.MatchGlob != "" {
		globs = append(append([]string(nil), globs...), r.MatchGlob)
	}
	for _, glob := range globs {
		p, err := compileRestoreGlob(glob)
		if err != nil {
			return nil, badRequest("invalid", "Invalid match glob.")
		}
		patterns = append(patterns, p)
	}
	return patterns, nil
}

func withinRestoreRange(value, after, before time.Time) bool {
	return (after.IsZero() || value.After(after)) && (before.IsZero() || value.Before(before))
}

func (r bulkRestoreRequest) matches(o *objectRecord, globs []*regexp.Regexp) bool {
	if o.SoftDeleted == nil ||
		!withinRestoreRange(*o.SoftDeleted, r.SoftDeletedAfterTime, r.SoftDeletedBeforeTime) ||
		!withinRestoreRange(o.Created, r.CreatedAfterTime, r.CreatedBeforeTime) {
		return false
	}
	for _, glob := range globs {
		if glob.MatchString(o.Name) {
			return true
		}
	}
	return len(globs) == 0
}

type bulkRestoreMetadata struct {
	bulkRestoreRequest
	Succeeded int64 `json:"succeededCount,string"`
	Skipped   int64 `json:"skippedCount,string"`
	Failed    int64 `json:"failedCount,string"`
}

type bulkRestoreOperation struct {
	Kind     string              `json:"kind"`
	Name     string              `json:"name"`
	Metadata bulkRestoreMetadata `json:"metadata"`
	Done     bool                `json:"done"`
	Error    map[string]any      `json:"error,omitempty"`
	Response *struct{}           `json:"response,omitempty"`
}

func (s *Service) startBulkRestore(w http.ResponseWriter, r *http.Request, bucket string) error {
	var request bulkRestoreRequest
	if err := decodeJSON(r, &request); err != nil {
		return err
	}
	if _, err := request.globs(); err != nil {
		return err
	}
	for _, bounds := range [][2]time.Time{{request.CreatedAfterTime, request.CreatedBeforeTime}, {request.SoftDeletedAfterTime, request.SoftDeletedBeforeTime}} {
		if !bounds[0].IsZero() && !bounds[1].IsZero() && !bounds[0].Before(bounds[1]) {
			return badRequest("invalid", "The start time must precede the end time.")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return err
	}
	rules, err := s.rulesLocked(db, bucket)
	if err != nil {
		return err
	}
	if rules.SoftDelete == 0 {
		return badRequest("SoftDeletePolicyRequired", "The bucket must have a soft delete policy.")
	}
	id := randomID()
	op := bulkRestoreOperation{Kind: "storage#operation", Name: "b/" + bucket + "/operations/" + id, Metadata: bulkRestoreMetadata{bulkRestoreRequest: request}}
	if _, err := db.Exec(`INSERT INTO bulk_restore_operations(bucket,id,spec) VALUES(?,?,?)`, bucket, id, string(mustJSON(op))); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, op)
}

func (s *Service) serveBucketOperations(w http.ResponseWriter, r *http.Request, bucket string, path []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return err
	}
	switch {
	case len(path) == 0 && r.Method == http.MethodGet:
		rows, err := db.Query(`SELECT spec FROM bulk_restore_operations WHERE bucket=? ORDER BY id`, bucket)
		if err != nil {
			return err
		}
		defer rows.Close()
		ops := []json.RawMessage{}
		for rows.Next() {
			var spec string
			if err := rows.Scan(&spec); err != nil {
				return err
			}
			ops = append(ops, json.RawMessage(spec))
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, map[string]any{"kind": "storage#operations", "operations": ops})
	case len(path) == 1 && r.Method == http.MethodGet, len(path) == 2 && r.Method == http.MethodPost:
		var spec string
		if err := db.QueryRow(`SELECT spec FROM bulk_restore_operations WHERE bucket=? AND id=?`, bucket, path[0]).Scan(&spec); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return notFound("No such operation.")
			}
			return err
		}
		if len(path) == 1 {
			return writeJSON(w, http.StatusOK, json.RawMessage(spec))
		}
		var op bulkRestoreOperation
		if err := json.Unmarshal([]byte(spec), &op); err != nil {
			return err
		}
		if !op.Done {
			op.Done = true
			op.Error = map[string]any{"code": 1, "message": "Operation cancelled."}
			if _, err := db.Exec(`UPDATE bulk_restore_operations SET spec=? WHERE id=?`, string(mustJSON(op)), path[0]); err != nil {
				return err
			}
		}
		return writeJSON(w, http.StatusOK, struct{}{})
	default:
		return methodNotAllowed()
	}
}

type pendingRestore struct {
	db         *sql.DB
	bucket, id string
	op         bulkRestoreOperation
}

func (s *Service) pendingRestores() ([]pendingRestore, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pending []pendingRestore
	for _, db := range s.dbs {
		rows, err := db.Query(`SELECT o.bucket,o.id,o.spec FROM bulk_restore_operations o JOIN buckets b ON b.name=o.bucket WHERE b.soft_deleted_at IS NULL AND json_extract(o.spec,'$.done')=0 ORDER BY o.id`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			p := pendingRestore{db: db}
			var spec string
			if err := rows.Scan(&p.bucket, &p.id, &spec); err != nil {
				rows.Close()
				return nil, err
			}
			if err := json.Unmarshal([]byte(spec), &p.op); err != nil {
				rows.Close()
				return nil, err
			}
			pending = append(pending, p)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return pending, nil
}

func (s *Service) runBulkRestore(p pendingRestore) error {
	objects, err := s.ListSoftDeleted(p.bucket, "")
	if err != nil {
		return err
	}
	meta := &p.op.Metadata
	globs, err := meta.globs()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := len(objects) - 1; i >= 0; i-- {
		o := objects[i]
		if seen[o.Name] || !meta.matches(o, globs) {
			meta.Skipped++
			continue
		}
		seen[o.Name] = true
		var done bool
		if err := p.db.QueryRow(`SELECT json_extract(spec,'$.done') FROM bulk_restore_operations WHERE id=?`, p.id).Scan(&done); err != nil || done {
			return err
		}
		var cond conditions
		if !meta.AllowOverwrite {
			zero := int64(0)
			cond.IfGenerationMatch = &zero
		}
		if _, err := s.RestoreObject(p.bucket, o.Name, o.Generation, cond, meta.CopySourceACL); err != nil {
			if !meta.AllowOverwrite && asAPIError(err).Code == http.StatusPreconditionFailed {
				meta.Skipped++
			} else {
				meta.Failed++
			}
		} else {
			meta.Succeeded++
		}
	}
	p.op.Done = true
	p.op.Response = &struct{}{}
	_, err = p.db.Exec(`UPDATE bulk_restore_operations SET spec=? WHERE id=? AND json_extract(spec,'$.done')=0`, string(mustJSON(p.op)), p.id)
	return err
}

func (s *Service) Tick() error {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	s.mu.Lock()
	err := s.purgeExpiredBucketsLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	pending, err := s.pendingRestores()
	if err != nil {
		return err
	}
	for _, p := range pending {
		if err := s.runBulkRestore(p); err != nil && !isNotFound(err) {
			return err
		}
	}
	return s.writeDueInventories()
}
