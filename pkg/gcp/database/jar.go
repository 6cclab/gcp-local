package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// The Realtime Database emulator is a jar Google publishes for the Firebase
// CLI, which pins this version. It isn't in the Cloud SDK image, so gcp-local
// downloads it once, checks it, and mounts it into that image.
const (
	JarURL    = "https://storage.googleapis.com/firebase-preview-drop/emulator/firebase-database-emulator-v4.11.2.jar"
	JarSHA256 = "b70d99344caf17c98b6f910fa8f6edf32a7c016cb1035e8915f70d38901eb97f"
	jarName   = "firebase-database-emulator-v4.11.2.jar"
)

// fileSHA256 is the hex SHA-256 of a file.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ensureJar makes sure dir holds the emulator jar with the expected SHA-256,
// downloading it from url if not, and returns the jar's file name.
func ensureJar(ctx context.Context, client *http.Client, dir, url, sha string) (string, error) {
	path := filepath.Join(dir, jarName)
	if got, err := fileSHA256(path); err == nil && got == sha {
		return jarName, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("the Realtime Database emulator couldn't be downloaded from %s: %v", url, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the Realtime Database emulator couldn't be downloaded from %s: %s", url, res.Status)
	}
	tmp, err := os.CreateTemp(dir, jarName+".*.part")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), res.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("the Realtime Database emulator couldn't be downloaded from %s: %v", url, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		return "", fmt.Errorf("the file downloaded from %s has checksum %s, not the expected %s, so it wasn't used", url, got, sha)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", err
	}
	return jarName, os.Rename(tmp.Name(), path)
}
