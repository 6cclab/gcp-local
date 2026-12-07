package firebaseauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/6cclab/stackyard/pkg/containers"
)

// The Auth emulator is part of the Firebase CLI (firebase-tools), a Node.js
// package, not a separate download. Google's standalone CLI binaries are
// x64 only, so gcp-local installs the npm package instead, in a Node image
// that runs natively on arm64 too.
//
// firebase-tools publishes no lockfile, so a plain install would resolve its
// 600-odd dependencies afresh. gcp-local embeds a lockfile made for this
// version, and `npm ci` installs exactly it, checking every package's
// integrity hash. Install scripts are skipped: only protobufjs (a version
// check) and re2 (an optional native module) have one, and the Auth emulator
// needs neither.
const (
	// ToolsVersion is the firebase-tools release the lockfile pins.
	ToolsVersion = "15.38.1"
	// DefaultImage runs npm and the emulator.
	DefaultImage = "node:22.23.5-slim"

	toolsDirName = "firebase-tools-" + ToolsVersion
	toolsMount   = "/firebase-tools"
	// installedMarker holds the SHA-256 of the lockfile an install was made
	// from; a missing or different one means install again.
	installedMarker = ".gcp-local-installed"
	cliPath         = toolsMount + "/node_modules/firebase-tools/lib/bin/firebase.js"
)

//go:embed npm/package.json npm/package-lock.json npm/firebase.json
var npmFiles embed.FS

func lockSum() string {
	lock, _ := npmFiles.ReadFile("npm/package-lock.json")
	sum := sha256.Sum256(lock)
	return hex.EncodeToString(sum[:])
}

// installed reports whether dir holds an install of the embedded lockfile.
func installed(dir string) bool {
	marker, err := os.ReadFile(filepath.Join(dir, installedMarker))
	return err == nil && string(marker) == lockSum() && installedFiles(dir)
}

// ensureTools makes sure cacheDir holds firebase-tools installed from the
// embedded lockfile, installing it in a container if not, and returns the
// install's directory. name is the install container's name.
func ensureTools(ctx context.Context, rt containers.Runtime, cacheDir, image, name string) (string, error) {
	dir := filepath.Join(cacheDir, toolsDirName)
	if installed(dir) {
		return dir, nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	for _, f := range []string{"package.json", "package-lock.json", "firebase.json"} {
		data, _ := npmFiles.ReadFile("npm/" + f)
		if err := os.WriteFile(filepath.Join(dir, f), data, 0o644); err != nil {
			return "", err
		}
	}
	var log bytes.Buffer
	code, err := rt.Run(ctx, containers.Container{
		Image: image, Name: name,
		Command: []string{"npm", "ci", "--prefix", toolsMount, "--ignore-scripts", "--omit=dev", "--no-audit", "--no-fund", "--loglevel=error"},
		Mounts:  map[string]string{dir: toolsMount},
		// The files belong to the user, and npm needs a home it can write.
		User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		Env:  map[string]string{"HOME": "/tmp", "npm_config_cache": "/tmp/npm-cache", "npm_config_update_notifier": "false"},
	}, &log)
	if err == nil && code != 0 {
		err = fmt.Errorf("npm ci exited with %d: %s", code, containers.LastLines(log.String(), 5))
	}
	if err != nil {
		return "", fmt.Errorf("firebase-tools %s couldn't be installed: %v", ToolsVersion, err)
	}
	if !installedFiles(dir) {
		return "", fmt.Errorf("firebase-tools %s installed without its CLI", ToolsVersion)
	}
	return dir, os.WriteFile(filepath.Join(dir, installedMarker), []byte(lockSum()), 0o644)
}

func installedFiles(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "node_modules", "firebase-tools", "lib", "bin", "firebase.js"))
	return err == nil
}
