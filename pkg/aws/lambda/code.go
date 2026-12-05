package lambda

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var privateECR = regexp.MustCompile(`(?i)^[0-9]{12}\.dkr\.ecr(?:-fips)?\.[a-z0-9-]+\.amazonaws\.com(?:\.cn)?/`)

func (s *Service) checkImageSource(ctx context.Context, image string) error {
	if !privateECR.MatchString(image) {
		return nil
	}
	if runtime, ok := s.opts.Runtime.(interface {
		HasImage(context.Context, string) bool
	}); ok && runtime.HasImage(ctx, image) {
		return nil
	}
	return invalid("Push image %s to aws-local's ECR and use its local repository URI.", image)
}

var runtimeTags = map[string]string{
	"nodejs18.x": "nodejs:18", "nodejs20.x": "nodejs:20", "nodejs22.x": "nodejs:22", "nodejs24.x": "nodejs:24", "nodejs26.x": "nodejs:26",
	"python3.9": "python:3.9", "python3.10": "python:3.10", "python3.11": "python:3.11", "python3.12": "python:3.12",
	"python3.13": "python:3.13", "python3.14": "python:3.14", "python3.15": "python:3.15",
	"java8.al2": "java:8.al2", "java11": "java:11", "java17": "java:17", "java21": "java:21", "java25": "java:25",
	"java8.al2023": "java:8.al2023", "java11.al2023": "java:11.al2023", "java17.al2023": "java:17.al2023",
	"ruby3.2": "ruby:3.2", "ruby3.3": "ruby:3.3", "ruby3.4": "ruby:3.4", "ruby4.0": "ruby:4.0",
	"dotnet6": "dotnet:6", "dotnet8": "dotnet:8", "dotnet10": "dotnet:10",
	"provided.al2": "provided:al2", "provided.al2023": "provided:al2023",
}

func runtimeImage(runtime string) (string, error) {
	tag, ok := runtimeTags[runtime]
	if !ok {
		return "", invalid("The runtime parameter of %s is not supported.", runtime)
	}
	return "public.ecr.aws/lambda/" + tag, nil
}

func (s *Service) setCode(ctx context.Context, ref functionRef, cfg, code doc) error {
	if cfg.str("PackageType") == "Image" {
		image := code.str("ImageUri")
		if image == "" {
			return invalid("ImageUri is required for an Image function.")
		}
		if err := s.checkImageSource(ctx, image); err != nil {
			return err
		}
		cfg["_image"], cfg["CodeSize"] = image, 0
		sum := sha256.Sum256([]byte(image))
		cfg["CodeSha256"] = base64.StdEncoding.EncodeToString(sum[:])
		return nil
	}
	data, err := s.readZip(ctx, ref.account, ref.region, code)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	dir := filepath.Join(s.stateDir, "lambda", ref.account, ref.region, ref.name, fmt.Sprintf("%x", sum))
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := saveZip(dir, data); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	cfg["_zip"] = dir
	cfg["CodeSha256"] = base64.StdEncoding.EncodeToString(sum[:])
	cfg["CodeSize"] = len(data)
	return nil
}

func (s *Service) readZip(ctx context.Context, account, region string, code doc) ([]byte, error) {
	var data []byte
	var err error
	switch {
	case code.str("ZipFile") != "":
		data, err = base64.StdEncoding.DecodeString(code.str("ZipFile"))
	case code.str("S3Bucket") != "" && code.str("S3Key") != "" && s.opts.Objects != nil:
		data, err = s.opts.Objects.GetObject(ctx, account, region, code.str("S3Bucket"), code.str("S3Key"), code.str("S3ObjectVersion"))
	default:
		return nil, invalid("Provide ZipFile or S3Bucket and S3Key.")
	}
	if err != nil {
		return nil, invalid("Could not read deployment package: %v", err)
	}
	return data, nil
}

func saveZip(dir string, data []byte) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".extract-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := os.Chmod(staging, 0755); err != nil {
		return err
	}
	if err := extractZip(staging, data); err != nil {
		return err
	}
	if err := os.WriteFile(dir+".zip", data, 0600); err != nil {
		return err
	}
	return os.Rename(staging, dir)
}

func extractZip(dir string, data []byte) error {
	return unpackZip(dir, data, false)
}

func unpackZip(dir string, data []byte, overlay bool) error {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return invalid("Could not unzip the uploaded file: %v", err)
	}
	var total uint64
	for _, entry := range archive.File {
		cleaned := path.Clean(entry.Name)
		if cleaned == "." || !filepath.IsLocal(cleaned) || strings.ContainsAny(entry.Name, "\\:") ||
			strings.Contains("/"+entry.Name+"/", "/../") || (!entry.Mode().IsRegular() && !entry.FileInfo().IsDir()) {
			return invalid("Invalid ZIP entry: %s", entry.Name)
		}
		if entry.UncompressedSize64 > 250<<20-total {
			return invalid("Unzipped size must be smaller than 262144000 bytes.")
		}
		total += entry.UncompressedSize64
		file := filepath.Join(dir, cleaned)
		if overlay {
			if err := prepareOverlay(dir, cleaned, entry.FileInfo().IsDir()); err != nil {
				return err
			}
		}
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(file, 0755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			return err
		}
		if err := extractFile(file, entry); err != nil {
			return err
		}
	}
	return nil
}

func extractFile(file string, entry *zip.File) error {
	in, err := entry.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644|entry.Mode().Perm()&0111)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// prepareOverlay replaces file/directory conflicts inside a private staging tree.
func prepareOverlay(dir, name string, directory bool) error {
	for _, part := range strings.Split(path.Dir(name), "/") {
		dir = filepath.Join(dir, part)
		info, err := os.Stat(dir)
		if err == nil && !info.IsDir() {
			if err := os.Remove(dir); err != nil {
				return err
			}
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	base := filepath.Join(dir, path.Base(name))
	if directory {
		info, err := os.Stat(base)
		if os.IsNotExist(err) || err == nil && info.IsDir() {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return os.RemoveAll(base)
}
