package s3

import (
	"context"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// S3's newer features, each in its own file: Intelligent-Tiering and restores
// (tiering.go), directory buckets (directory.go), Multi-Region Access Points
// (mrap.go), Object Lambda (objectlambda.go) and Batch Operations (batch.go).
// This file holds what they share: their database tables and S3 Control
// routing.

var advancedSteps = []string{
	`ALTER TABLE s3_objects ADD COLUMN accessed INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE s3_objects ADD COLUMN restore_ready INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE s3_objects ADD COLUMN restore_expiry INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE s3_buckets ADD COLUMN kind TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE s3_mraps (
		name TEXT NOT NULL, account TEXT NOT NULL, alias TEXT NOT NULL UNIQUE,
		created INTEGER NOT NULL, block TEXT NOT NULL, regions TEXT NOT NULL,
		policy TEXT NOT NULL, deleted INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (name, account)
	)`,
	`CREATE TABLE s3_mrap_ops (
		token TEXT PRIMARY KEY, account TEXT NOT NULL, operation TEXT NOT NULL,
		created INTEGER NOT NULL, name TEXT NOT NULL, block TEXT NOT NULL,
		regions TEXT NOT NULL, policy TEXT NOT NULL
	)`,
	`CREATE TABLE s3_object_lambdas (
		name TEXT NOT NULL, account TEXT NOT NULL, region TEXT NOT NULL,
		created INTEGER NOT NULL, alias TEXT NOT NULL, configuration TEXT NOT NULL,
		policy TEXT NOT NULL DEFAULT '',
		block_public_acls INTEGER NOT NULL, ignore_public_acls INTEGER NOT NULL,
		block_public_policy INTEGER NOT NULL, restrict_public_buckets INTEGER NOT NULL,
		PRIMARY KEY (name, account, region)
	)`,
	`CREATE TABLE s3_jobs (
		id TEXT PRIMARY KEY, account TEXT NOT NULL, region TEXT NOT NULL,
		created INTEGER NOT NULL, state_since INTEGER NOT NULL, active_since INTEGER NOT NULL DEFAULT 0,
		terminated INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '',
		priority INTEGER NOT NULL, confirmation INTEGER NOT NULL, description TEXT NOT NULL,
		role_arn TEXT NOT NULL, operation_xml TEXT NOT NULL, manifest_xml TEXT NOT NULL, report_xml TEXT NOT NULL,
		kind TEXT NOT NULL, tasks TEXT NOT NULL DEFAULT '[]', results TEXT NOT NULL DEFAULT '[]',
		failure_code TEXT NOT NULL DEFAULT '', failure_reason TEXT NOT NULL DEFAULT '',
		token TEXT NOT NULL DEFAULT '', tags TEXT NOT NULL DEFAULT '{}'
	)`,
	`CREATE INDEX s3_jobs_account ON s3_jobs (account, region, id)`,
}

// controlAdvanced serves the S3 Control APIs of the newer features. It
// reports whether the path was one of them.
func (s *Service) controlAdvanced(w http.ResponseWriter, r *http.Request, rest string) bool {
	var serve func(w http.ResponseWriter, r *http.Request, rest, account string) error
	switch {
	case strings.HasPrefix(rest, "async-requests/mrap/"), strings.HasPrefix(rest, "mrap/"):
		serve = s.controlMRAP
	case rest == "accesspointforobjectlambda", strings.HasPrefix(rest, "accesspointforobjectlambda/"):
		serve = s.controlObjectLambda
	case rest == "jobs", strings.HasPrefix(rest, "jobs/"):
		serve = s.controlJobs
	default:
		return false
	}
	account := r.Header.Get("X-Amz-Account-Id")
	caller := protocol.CallerFrom(r.Context())
	err := error(nil)
	switch {
	case !awslocal.ValidAccount(account):
		err = invalidArgument("The account ID must be a 12-digit AWS account ID.")
	case account != caller.Account:
		err = s3Errorf(403, "AccessDenied", "Access Denied")
	default:
		err = serve(w, r, rest, account)
	}
	if err != nil {
		writeControlError(w, err)
	}
	return true
}

// tickAdvanced runs the timed work of the newer features.
func (s *Service) tickAdvanced(ctx context.Context) {
	s.tickMRAPs(ctx)
	s.tickJobs(ctx)
}
