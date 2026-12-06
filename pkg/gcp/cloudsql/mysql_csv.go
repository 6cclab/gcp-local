package cloudsql

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/go-sql-driver/mysql"
)

func (s *Service) mysqlCSV(ctx context.Context, project string, r *row, database string, cfg spec, in io.Reader, out io.Writer) error {
	s.mu.Lock()
	rn := s.runs[key(project, r.name)]
	s.mu.Unlock()
	if rn == nil {
		return errors.New("instance is unavailable")
	}
	select {
	case <-rn.ready:
		if rn.err != nil {
			return rn.err
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	dsn := mysql.NewConfig()
	dsn.User, dsn.Passwd, dsn.DBName = adminUser, r.adminPassword, database
	dsn.Net, dsn.Addr, dsn.TLS = "tcp", rn.addr, rn.backendTLS
	dsn.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return rn.dial(ctx) }
	conn, err := mysql.NewConnector(dsn)
	if err != nil {
		return err
	}
	db := sql.OpenDB(conn)
	defer db.Close()
	if in == nil {
		query := str(cfg, "csvExportOptions", "selectQuery")
		if query == "" {
			table := str(cfg, "csvExportOptions", "table")
			if table == "" {
				return invalid("CSV export requires a SELECT query or table.")
			}
			query = "SELECT * FROM " + qualifiedName(table, ident)
		}
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			return err
		}
		values, dest := make([]sql.RawBytes, len(columns)), make([]any, len(columns))
		record := make([]string, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		writer := csv.NewWriter(out)
		for rows.Next() {
			if err = rows.Scan(dest...); err != nil {
				return err
			}
			for i, v := range values {
				record[i] = string(v)
			}
			if err = writer.Write(record); err != nil {
				return err
			}
		}
		writer.Flush()
		return errors.Join(rows.Err(), writer.Error())
	}
	table := str(cfg, "csvImportOptions", "table")
	if table == "" {
		return invalid("CSV import requires csvImportOptions.table.")
	}
	target := qualifiedName(table, ident)
	columns := stringsFrom(path(cfg, "csvImportOptions", "columns"))
	for i, col := range columns {
		columns[i] = ident(col)
	}
	if len(columns) > 0 {
		target += " (" + strings.Join(columns, ",") + ")"
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	reader := csv.NewReader(in)
	if len(columns) > 0 {
		reader.FieldsPerRecord = len(columns)
	}
	var stmt *sql.Stmt
	for {
		record, err := reader.Read()
		if err == io.EOF {
			return tx.Commit()
		}
		if err != nil {
			return err
		}
		if stmt == nil {
			values := strings.TrimSuffix(strings.Repeat("?,", len(record)), ",")
			stmt, err = tx.PrepareContext(ctx, fmt.Sprintf("INSERT INTO %s VALUES (%s)", target, values))
			if err != nil {
				return err
			}
			defer stmt.Close()
		}
		values := make([]any, len(record))
		for i, v := range record {
			values[i] = v
		}
		if _, err = stmt.ExecContext(ctx, values...); err != nil {
			return err
		}
	}
}
