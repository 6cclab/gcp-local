// Package gcp is `stackyard gcp`: gcp-local's commands, which run local
// emulators for Google Cloud services.
package gcp

import "github.com/spf13/cobra"

// Command is `stackyard gcp` and everything under it.
func Command() *cobra.Command { return newRootCmd() }

// ExitCode is the status stackyard exits with: a wrapped tool's, already
// reported by the tool.
func (e exitCode) ExitCode() int { return int(e) }
