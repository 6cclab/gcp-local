package gcplocal

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// RecordSchema stores proxy-owned protobuf resources and optional snapshot data.
const RecordSchema = `
CREATE TABLE IF NOT EXISTS proxy_resources (
  name TEXT PRIMARY KEY,
  spec BLOB NOT NULL,
  data BLOB,
  expires INTEGER,
  next_run INTEGER
);
`

// Expired reports whether the clock has reached a resource's expiration.
func Expired(now time.Time, expires *timestamppb.Timestamp) bool {
	return expires != nil && !now.Before(expires.AsTime())
}

func Record(db *sql.DB, name string, msg proto.Message, data []byte, expires *timestamppb.Timestamp, replace bool) error {
	spec, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	var expiry any
	if expires != nil {
		expiry = expires.AsTime().UnixNano()
	}
	query := `INSERT INTO proxy_resources(name,spec,data,expires) VALUES(?,?,?,?) ON CONFLICT(name) DO NOTHING`
	if replace {
		query = `UPDATE proxy_resources SET spec=?, expires=? WHERE name=?`
		result, err := db.Exec(query, spec, expiry, name)
		if err != nil {
			return err
		}
		return recordAffected(result, name, codes.NotFound)
	}
	result, err := db.Exec(query, name, spec, data, expiry)
	if err != nil {
		return err
	}
	return recordAffected(result, name, codes.AlreadyExists)
}

func recordAffected(result sql.Result, name string, code codes.Code) error {
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return status.Error(code, name)
	}
	return err
}

func ReadRecord(db *sql.DB, name string, msg proto.Message, data *[]byte) error {
	var spec []byte
	var err error
	if data == nil {
		err = db.QueryRow(`SELECT spec FROM proxy_resources WHERE name=?`, name).Scan(&spec)
	} else {
		err = db.QueryRow(`SELECT spec,data FROM proxy_resources WHERE name=?`, name).Scan(&spec, data)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return status.Errorf(codes.NotFound, "Resource %s not found.", name)
	}
	if err != nil {
		return err
	}
	return proto.Unmarshal(spec, msg)
}

// DeleteRecord removes a stored resource and its policy atomically.
func DeleteRecord(db *sql.DB, name string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`DELETE FROM proxy_resources WHERE name=?`, name)
	if err != nil {
		return err
	}
	if err := recordAffected(result, name, codes.NotFound); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM iam_policies WHERE resource=?`, name); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteResourceTree removes records and policies at or below name in tx.
func DeleteResourceTree(tx *sql.Tx, name string) error {
	prefix := name + "/"
	if _, err := tx.Exec(`DELETE FROM iam_policies WHERE resource=? OR substr(resource,1,?)=?`, name, len(prefix), prefix); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM proxy_resources WHERE name=? OR substr(name,1,?)=?`, name, len(prefix), prefix)
	return err
}

func ListRecords[T proto.Message](db *sql.DB, prefix string, makeMessage func() T) ([]T, error) {
	rows, err := db.Query(`SELECT name,spec FROM proxy_resources WHERE substr(name,1,?)=? ORDER BY name`, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []T
	for rows.Next() {
		var name string
		var spec []byte
		if err := rows.Scan(&name, &spec); err != nil {
			return nil, err
		}
		if strings.Contains(name[len(prefix):], "/") {
			continue
		}
		msg := makeMessage()
		if err := proto.Unmarshal(spec, msg); err != nil {
			return nil, err
		}
		result = append(result, msg)
	}
	return result, rows.Err()
}

// PurgeExpired removes expired resources along with their IAM policies.
func PurgeExpired(db *sql.DB, now time.Time) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM iam_policies WHERE resource IN (SELECT name FROM proxy_resources WHERE expires<=?)`, now.UnixNano()); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM proxy_resources WHERE expires<=?`, now.UnixNano()); err != nil {
		return err
	}
	return tx.Commit()
}
