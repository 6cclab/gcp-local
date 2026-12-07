package iac

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// schemaCacheFile keeps the last provider schema in the wrapper's data
// directory, after a first line with the key it was read under.
const schemaCacheFile = "provider-schema.json"

// ProviderSchema is `<bin> providers schema -json` for the configuration in
// dir, whose Terraform data directory is dataDir (relative to dir). Reading
// it starts every provider, which for the AWS provider costs about 2 CPU
// seconds, so the wrappers would pay that before each command. The schema
// only changes when init installs other providers, so it's kept in dataDir
// and read again only when the installed providers, the lock file or the
// binary change.
func ProviderSchema(bin, dir, dataDir string, env []string) ([]byte, error) {
	cache := filepath.Join(dir, dataDir, schemaCacheFile)
	key, keyErr := schemaKey(bin, dir, dataDir)
	if keyErr == nil {
		if data, err := os.ReadFile(cache); err == nil {
			if first, rest, ok := bytes.Cut(data, []byte("\n")); ok && string(first) == key {
				return rest, nil
			}
		}
	}
	var stderr bytes.Buffer
	cmd := exec.Command(bin, "providers", "schema", "-json")
	cmd.Dir, cmd.Env, cmd.Stderr = dir, env, &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, err
	}
	if keyErr == nil {
		// A cache that can't be written only costs the next command a read.
		tmp := cache + ".tmp"
		if os.WriteFile(tmp, append([]byte(key+"\n"), out...), 0o644) == nil {
			os.Rename(tmp, cache)
		}
	}
	return out, nil
}

// schemaKey sums what the schema depends on: the binary, the lock file and
// each installed provider (its path, size and time, and for a link into the
// plugin cache, the file it points to).
func schemaKey(bin, dir, dataDir string) (string, error) {
	h := sha256.New()
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", err
	}
	if err := stamp(h, path); err != nil {
		return "", err
	}
	lock, err := os.ReadFile(filepath.Join(dir, ".terraform.lock.hcl"))
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	h.Write(lock)
	providers := filepath.Join(dir, dataDir, "providers")
	err = filepath.WalkDir(providers, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "\x00%s", p)
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "->%s", target)
		}
		if d.IsDir() {
			return nil
		}
		return stamp(h, p)
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// stamp writes a file's size and time (through links) into h.
func stamp(h interface{ Write([]byte) (int, error) }, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	fmt.Fprintf(h, "|%d|%d", info.Size(), info.ModTime().UnixNano())
	return nil
}
