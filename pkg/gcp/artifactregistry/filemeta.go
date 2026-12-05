package artifactregistry

import "database/sql"

// setFileMeta keeps what a format derived from a file's content (a deb's
// control file, an rpm's header) for building its indexes.
func setFileMeta(db *sql.DB, repo string, f fileRow, meta string) error {
	_, err := db.Exec(`UPDATE ar_files SET meta = ? WHERE repo = ? AND package = ? AND version = ? AND name = ?`, meta, repo, f.Pkg, f.Version, f.Name)
	return err
}

type metaFile struct {
	fileRow
	Meta string
}

// filesWithMeta lists a repository's files, without content, with the
// meta their format kept.
func filesWithMeta(db *sql.DB, repo string) ([]metaFile, error) {
	rows, err := db.Query(`SELECT `+fileCols+`, meta FROM ar_files WHERE repo = ? ORDER BY package, version, name`, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []metaFile
	for rows.Next() {
		var f fileRow
		var c, u, fe, meta string
		if err := rows.Scan(&f.Pkg, &f.Version, &f.Name, &f.SHA256, &f.Size, &c, &u, &fe, &f.Annotations, &meta); err != nil {
			return nil, err
		}
		f.Created, f.Updated = ptime(c), ptime(u)
		if fe != "" {
			f.Fetched = ptime(fe)
		}
		out = append(out, metaFile{f, meta})
	}
	return out, rows.Err()
}
