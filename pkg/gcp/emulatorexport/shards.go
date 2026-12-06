// Package emulatorexport moves Firestore emulator exports between the
// emulator and gcp-local storage. The export files use LevelDB journals.
package emulatorexport

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/syndtr/goleveldb/leveldb/journal"
	"google.golang.org/protobuf/encoding/protowire"
)

// Rewrite copies a snapshot and changes each entity key's project and
// database. The emulator restores the database recorded in the key even
// when the import request specifies a different target database.
func Rewrite(root, project, database string, keep func(kind, namespace string) bool) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "output-") {
			return err
		}
		return rewriteShard(path, project, database, keep)
	})
}

func rewriteShard(path, project, database string, keep func(string, string) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := os.CreateTemp(filepath.Dir(path), "shard-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	// Production exports pad the end of a block with zeros, which the
	// reader reports as a dropped "zero header" block. Skip that padding
	// and fail on any other corruption.
	var drops dropper
	r := journal.NewReader(f, &drops, false, true)
	w := journal.NewWriter(out)
	for {
		record, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		data, err := io.ReadAll(record)
		if err != nil {
			return err
		}
		if drops.err != nil {
			return drops.err
		}
		data, selected, err := rewriteEntity(data, project, database, keep)
		if err != nil {
			return err
		}
		if !selected {
			continue
		}
		writer, err := w.Next()
		if err != nil {
			return err
		}
		if _, err := writer.Write(data); err != nil {
			return err
		}
	}
	if drops.err != nil {
		return drops.err
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(out.Name(), path)
}

// dropper keeps the first dropped block that is not zero padding.
type dropper struct{ err error }

func (d *dropper) Drop(err error) {
	var corrupt *journal.ErrCorrupted
	if d.err == nil && !(errors.As(err, &corrupt) && corrupt.Reason == "zero header") {
		d.err = err
	}
}

// Legacy onestore EntityProto.key is field 13. Its Reference carries app
// (13), path (14), namespace (20), and database ID (23).
func rewriteEntity(data []byte, project, database string, keep func(string, string) bool) ([]byte, bool, error) {
	for i := 0; i < len(data); {
		num, typ, n := protowire.ConsumeTag(data[i:])
		if n < 0 {
			return nil, false, protowire.ParseError(n)
		}
		if num == 13 && typ == protowire.BytesType {
			key, size := protowire.ConsumeBytes(data[i+n:])
			if size < 0 {
				return nil, false, protowire.ParseError(size)
			}
			key, selected, err := rewriteKey(key, project, database, keep)
			if err != nil || !selected {
				return nil, false, err
			}
			result := append([]byte(nil), data[:i+n]...)
			result = protowire.AppendBytes(result, key)
			result = append(result, data[i+n+size:]...)
			return result, true, nil
		}
		size := protowire.ConsumeFieldValue(num, typ, data[i+n:])
		if size < 0 {
			return nil, false, protowire.ParseError(size)
		}
		i += n + size
	}
	return data, keep == nil, nil
}

func rewriteKey(key []byte, project, database string, keep func(string, string) bool) ([]byte, bool, error) {
	var out []byte
	var kind, namespace string
	for len(key) > 0 {
		num, typ, n := protowire.ConsumeTag(key)
		if n < 0 {
			return nil, false, protowire.ParseError(n)
		}
		sz := protowire.ConsumeFieldValue(num, typ, key[n:])
		if sz < 0 {
			return nil, false, protowire.ParseError(sz)
		}
		value := key[n : n+sz]
		switch {
		case project != "" && num == 13 && typ == protowire.BytesType:
			app, _ := protowire.ConsumeString(value)
			prefix, _, hasPrefix := strings.Cut(app, "~")
			if hasPrefix {
				project = prefix + "~" + project
			}
			out = protowire.AppendString(protowire.AppendTag(out, num, typ), project)
		case project != "" && num == 23:
			// Write the destination database after all original fields.
		default:
			out = append(out, key[:n+sz]...)
			if keep != nil && typ == protowire.BytesType {
				switch num {
				case 14:
					path, _ := protowire.ConsumeBytes(value)
					kind = entityKind(path)
				case 20:
					namespace, _ = protowire.ConsumeString(value)
				}
			}
		}
		key = key[n+sz:]
	}
	if project != "" && database != "" && database != "(default)" {
		out = protowire.AppendString(protowire.AppendTag(out, 23, protowire.BytesType), database)
	}
	return out, keep == nil || keep(kind, namespace), nil
}

func entityKind(path []byte) string {
	var kind string
	for len(path) > 0 {
		num, typ, n := protowire.ConsumeTag(path)
		if n < 0 || num != 1 || typ != protowire.StartGroupType {
			break
		}
		element, size := protowire.ConsumeGroup(num, path[n:])
		if size < 0 {
			break
		}
		field, wire, start := protowire.ConsumeTag(element)
		if start > 0 && field == 2 && wire == protowire.BytesType {
			kind, _ = protowire.ConsumeString(element[start:])
		}
		path = path[n+size:]
	}
	return kind
}
