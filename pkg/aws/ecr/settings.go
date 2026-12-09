package ecr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type policyInput struct {
	repositoryInput
	Text  string `json:"policyText"`
	Force bool   `json:"force"`
}

type policyOutput struct {
	repositoryInput
	Text string `json:"policyText"`
}

type replicationInput struct {
	Configuration document `json:"replicationConfiguration"`
}
type replicationOutput struct {
	replicationInput
	RegistryID string `json:"registryId,omitempty"`
}

type tagsInput struct {
	ARN  string   `json:"resourceArn"`
	Tags []tag    `json:"tags"`
	Keys []string `json:"tagKeys"`
}
type tagsOutput struct {
	Tags []tag `json:"tags"`
}

type scanInput struct {
	repositoryInput
	ID imageID `json:"imageId"`
}
type scanStatus struct {
	Status string `json:"status"`
}
type scanFindings struct {
	Completed protocol.Time  `json:"imageScanCompletedAt"`
	Findings  []document     `json:"findings"`
	Counts    map[string]int `json:"findingSeverityCounts"`
}
type scanOutput struct {
	scanInput
	Status   scanStatus    `json:"imageScanStatus"`
	Findings *scanFindings `json:"imageScanFindings,omitempty"`
}

func (s *Service) registerSettings() {
	register(s, "SetRepositoryPolicy", s.setRepositoryPolicy)
	register(s, "GetRepositoryPolicy", s.getRepositoryPolicy)
	register(s, "DeleteRepositoryPolicy", s.deleteRepositoryPolicy)
	register(s, "PutRegistryPolicy", s.putRegistryPolicy)
	register(s, "GetRegistryPolicy", s.getRegistryPolicy)
	register(s, "DeleteRegistryPolicy", s.deleteRegistryPolicy)
	register(s, "PutReplicationConfiguration", s.putReplication)
	register(s, "DescribeRegistry", s.describeRegistry)
	register(s, "TagResource", s.tagResource)
	register(s, "UntagResource", s.untagResource)
	register(s, "ListTagsForResource", s.listTags)
	register(s, "StartImageScan", s.startScan)
	register(s, "DescribeImageScanFindings", s.describeScan)
	s.registerCreationRules()
}

func validatePolicy(text string) error {
	var policy document
	if err := json.Unmarshal([]byte(text), &policy); err != nil || policy == nil {
		return invalid("Invalid parameter at 'policyText' failed to satisfy constraint: 'Invalid JSON'.")
	}
	return nil
}

func (s *Service) setRepositoryPolicy(ctx context.Context, in *policyInput) (*policyOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if err := validatePolicy(in.Text); err != nil {
		return nil, err
	}
	return &policyOutput{inFor(ref), in.Text}, save(db, ref.region, "repositoryPolicy", ref.name, in.Text)
}

func (s *Service) getRepositoryPolicy(ctx context.Context, in *repositoryInput) (*policyOutput, error) {
	return s.repositoryPolicy(ctx, *in, false)
}

func (s *Service) deleteRepositoryPolicy(ctx context.Context, in *repositoryInput) (*policyOutput, error) {
	return s.repositoryPolicy(ctx, *in, true)
}

func (s *Service) repositoryPolicy(ctx context.Context, in repositoryInput, deletePolicy bool) (*policyOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in)
	if err != nil {
		return nil, err
	}
	out := &policyOutput{repositoryInput: inFor(ref)}
	err = load(db, ref.region, "repositoryPolicy", ref.name, &out.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, bad("RepositoryPolicyNotFoundException", "The repository with name '%s' does not have a policy in the registry with id '%s'", ref.name, ref.account)
	}
	if err == nil && deletePolicy {
		err = remove(db, ref.region, "repositoryPolicy", ref.name)
	}
	return out, err
}

func (s *Service) putRegistryPolicy(ctx context.Context, in *policyInput) (*policyOutput, error) {
	if err := validatePolicy(in.Text); err != nil {
		return nil, err
	}
	ref, db, err := s.registryScope(ctx)
	if err != nil {
		return nil, err
	}
	return &policyOutput{inFor(ref), in.Text}, save(db, ref.region, "registryPolicy", "", in.Text)
}

func (s *Service) getRegistryPolicy(ctx context.Context, _ *empty) (*policyOutput, error) {
	return s.registryPolicy(ctx, false)
}

func (s *Service) deleteRegistryPolicy(ctx context.Context, _ *empty) (*policyOutput, error) {
	return s.registryPolicy(ctx, true)
}

func (s *Service) registryPolicy(ctx context.Context, deletePolicy bool) (*policyOutput, error) {
	ref, db, err := s.registryScope(ctx)
	if err != nil {
		return nil, err
	}
	out := &policyOutput{repositoryInput: inFor(ref)}
	err = load(db, ref.region, "registryPolicy", "", &out.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, bad("RegistryPolicyNotFoundException", "The registry with id '%s' does not have a policy.", ref.account)
	}
	if err == nil && deletePolicy {
		err = remove(db, ref.region, "registryPolicy", "")
	}
	return out, err
}

func (s *Service) registryScope(ctx context.Context) (repoRef, *sql.DB, error) {
	ref, err := scope(ctx, "")
	if err != nil {
		return ref, nil, err
	}
	db, err := s.db(ref.account)
	return ref, db, err
}

func (s *Service) putReplication(ctx context.Context, in *replicationInput) (*replicationOutput, error) {
	ref, db, err := s.registryScope(ctx)
	if err != nil {
		return nil, err
	}
	if in.Configuration == nil {
		return nil, invalid("replicationConfiguration is required.")
	}
	config, err := decodeReplication(in.Configuration)
	if err != nil {
		return nil, err
	}
	if err := validateReplication(config); err != nil {
		return nil, err
	}
	// Only images pushed from now on are replicated, as in AWS.
	if err := save(db, ref.region, "replicationSince", "", s.now().UnixMilli()); err != nil {
		return nil, err
	}
	return &replicationOutput{replicationInput: *in}, save(db, ref.region, "replication", "", in.Configuration)
}

func (s *Service) describeRegistry(ctx context.Context, _ *empty) (*replicationOutput, error) {
	ref, db, err := s.registryScope(ctx)
	if err != nil {
		return nil, err
	}
	out := &replicationOutput{RegistryID: ref.account}
	err = load(db, ref.region, "replication", "", &out.Configuration)
	if errors.Is(err, sql.ErrNoRows) {
		out.Configuration = document{"rules": []document{}}
		err = nil
	}
	return out, err
}

func validateTags(tags []tag) error {
	if len(tags) > 50 {
		return bad("TooManyTagsException", "A repository can have up to 50 tags.")
	}
	seen := map[string]bool{}
	for _, tag := range tags {
		if tag.Key == "" || len(tag.Key) > 128 || len(tag.Value) > 256 || strings.HasPrefix(strings.ToLower(tag.Key), "aws:") || seen[tag.Key] {
			return bad("InvalidTagParameterException", "Invalid tag key '%s'.", tag.Key)
		}
		seen[tag.Key] = true
	}
	return nil
}

func parseRepoARN(arn string) (repoRef, error) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) == 6 && parts[0] == "arn" && parts[1] == "aws" && parts[2] == "ecr" &&
		awslocal.ValidRegion(parts[3]) && awslocal.ValidAccount(parts[4]) {
		if name, ok := strings.CutPrefix(parts[5], "repository/"); ok && validRepository(name) {
			return repoRef{parts[4], parts[3], name}, nil
		}
	}
	return repoRef{}, invalid("Invalid resource ARN '%s'.", arn)
}

func (s *Service) readTags(arn string) (*sql.DB, repoRef, []tag, error) {
	ref, err := parseRepoARN(arn)
	if err != nil {
		return nil, ref, nil, err
	}
	db, err := s.db(ref.account)
	if err != nil {
		return nil, ref, nil, err
	}
	if _, err := repository(db, ref); err != nil {
		return nil, ref, nil, err
	}
	var tags []tag
	err = load(db, ref.region, "tags", ref.name, &tags)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if tags == nil {
		tags = []tag{}
	}
	return db, ref, tags, err
}

func (s *Service) tagResource(_ context.Context, in *tagsInput) (*empty, error) {
	if err := validateTags(in.Tags); err != nil {
		return nil, err
	}
	return s.updateTags(in.ARN, in.Tags, nil)
}

func (s *Service) untagResource(_ context.Context, in *tagsInput) (*empty, error) {
	return s.updateTags(in.ARN, nil, in.Keys)
}

func (s *Service) updateTags(arn string, added []tag, removed []string) (*empty, error) {
	db, ref, current, err := s.readTags(arn)
	if err != nil {
		return nil, err
	}
	tags := mergeTags(current, added, removed)
	if err := validateTags(tags); err != nil {
		return nil, err
	}
	return &empty{}, save(db, ref.region, "tags", ref.name, tags)
}

func (s *Service) listTags(_ context.Context, in *tagsInput) (*tagsOutput, error) {
	_, _, tags, err := s.readTags(in.ARN)
	return &tagsOutput{tags}, err
}

func (s *Service) startScan(ctx context.Context, in *scanInput) (*scanOutput, error) {
	return s.scan(ctx, in, true)
}

func (s *Service) describeScan(ctx context.Context, in *scanInput) (*scanOutput, error) {
	return s.scan(ctx, in, false)
}

func (s *Service) scan(ctx context.Context, in *scanInput, start bool) (*scanOutput, error) {
	db, ref, repo, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	image, err := findImage(db, ref, in.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, imageNotFound(ref, in.ID)
	}
	if err != nil {
		return nil, err
	}
	key := ref.name + "@" + image.Digest
	out := &scanOutput{scanInput{inFor(ref), imageID{image.Digest, in.ID.Tag}}, scanStatus{"COMPLETE"}, nil}
	var completed protocol.Time
	if start {
		completed = protocol.At(s.now())
		return out, save(db, ref.region, "scan", key, completed)
	}
	err = load(db, ref.region, "scan", key, &completed)
	if errors.Is(err, sql.ErrNoRows) {
		if scanOnPush, _ := repo.Scanning["scanOnPush"].(bool); !scanOnPush {
			return nil, bad("ScanNotFoundException", "No scan was found for image '%s'.", image.Digest)
		}
		completed, err = protocol.At(image.Created), nil
	}
	if err != nil {
		return nil, err
	}
	out.Findings = &scanFindings{completed, []document{}, map[string]int{}}
	return out, nil
}
