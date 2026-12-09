// Package iac renders the Terraform/OpenTofu override that points a config's
// AWS provider at aws-local. The command that runs Terraform with it is
// `stackyard aws terraform`.
//
// The endpoint itself comes from AWS_ENDPOINT_URL, which the provider reads
// for every service, so the override names no endpoints: listing the
// provider's ~330 endpoint settings sets aliases side by side, which the
// provider warns about once per pair. An empty endpoints block clears any
// endpoints the config sets, since an override's nested block replaces the
// original's.
package iac

import (
	"encoding/json"
	"fmt"
	"strings"
)

// OverrideFile is the override file name. Terraform and OpenTofu merge any
// *_override.tf file into the configuration.
const OverrideFile = "aws_local_override.tf"

// StateFile is where local runs keep state, through the local backend the
// override forces. It never shares a file with the real state.
const StateFile = "aws-local.tfstate"

// Header starts every override aws-local writes, so a file of the same name
// written by someone else is never overwritten.
const Header = "# Written by aws-local"

// UsesAWS reports whether a `providers schema -json` document has the AWS
// provider (hashicorp/aws, from any registry).
func UsesAWS(schemaJSON []byte) (bool, error) {
	var doc struct {
		ProviderSchemas map[string]json.RawMessage `json:"provider_schemas"`
	}
	if err := json.Unmarshal(schemaJSON, &doc); err != nil {
		return false, fmt.Errorf("parse provider schema: %w", err)
	}
	for source := range doc.ProviderSchemas {
		if strings.HasSuffix(source, "/hashicorp/aws") {
			return true, nil
		}
	}
	return false, nil
}

// settings are what the override sets on the provider: a placeholder key
// (so your own credentials are never sent), no instance metadata lookups,
// and path-style S3 URLs, since bucket.localhost doesn't resolve everywhere.
var settings = [][2]string{
	{"access_key", `"test"`},
	{"secret_key", `"test"`},
	{"token", "null"},
	{"profile", "null"},
	{"skip_credentials_validation", "true"},
	{"skip_metadata_api_check", "true"},
	{"skip_region_validation", "true"},
	{"s3_use_path_style", "true"},
}

// Override renders the override file. Without the AWS provider (as before
// `init` has installed it), it only forces the local backend.
func Override(usesAWS bool) []byte {
	var b strings.Builder
	b.WriteString(Header + ` for the length of one Terraform command, then removed.
# It keeps state in a local file and sends every AWS API call to aws-local.

terraform {
  backend "local" {
    path = "` + StateFile + `"
  }
}
`)
	if usesAWS {
		width := 0
		for _, s := range settings {
			width = max(width, len(s[0]))
		}
		b.WriteString("\nprovider \"aws\" {\n")
		for _, s := range settings {
			fmt.Fprintf(&b, "  %-*s = %s\n", width, s[0], s[1])
		}
		b.WriteString("\n  endpoints {}\n}\n")
	}
	return []byte(b.String())
}
