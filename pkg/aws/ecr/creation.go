package ecr

import (
	"context"
	"database/sql"
	"errors"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type templateInput struct {
	repositoryConfig
	Prefix           string   `json:"prefix"`
	AppliedFor       []string `json:"appliedFor,omitempty"`
	Description      *string  `json:"description,omitempty"`
	CustomRoleARN    *string  `json:"customRoleArn,omitempty"`
	LifecyclePolicy  *string  `json:"lifecyclePolicy,omitempty"`
	RepositoryPolicy *string  `json:"repositoryPolicy,omitempty"`
	Tags             []tag    `json:"resourceTags,omitempty"`
}

type templateData struct {
	templateInput
	Created *protocol.Time `json:"createdAt,omitempty"`
	Updated *protocol.Time `json:"updatedAt,omitempty"`
}

type templateOutput struct {
	RegistryID string       `json:"registryId"`
	Template   templateData `json:"repositoryCreationTemplate"`
}

type describeTemplatesInput struct {
	pageInput
	Prefixes []string `json:"prefixes"`
}

type describeTemplatesOutput struct {
	RegistryID string         `json:"registryId"`
	Templates  []templateData `json:"repositoryCreationTemplates"`
	NextToken  string         `json:"nextToken,omitempty"`
}

type cacheRuleInput struct {
	RegistryID       string  `json:"registryId,omitempty"`
	Prefix           string  `json:"ecrRepositoryPrefix"`
	URL              string  `json:"upstreamRegistryUrl,omitempty"`
	UpstreamRegistry string  `json:"upstreamRegistry,omitempty"`
	UpstreamPrefix   string  `json:"upstreamRepositoryPrefix,omitempty"`
	CredentialARN    *string `json:"credentialArn,omitempty"`
	CustomRoleARN    *string `json:"customRoleArn,omitempty"`
	UpstreamRoleARN  *string `json:"upstreamRoleArn,omitempty"`
}

type cacheRule struct {
	cacheRuleInput
	Created *protocol.Time `json:"createdAt,omitempty"`
	Updated *protocol.Time `json:"updatedAt,omitempty"`
}

type describeCacheInput struct {
	pageInput
	RegistryID string   `json:"registryId"`
	Prefixes   []string `json:"ecrRepositoryPrefixes"`
}

type describeCacheOutput struct {
	Rules     []cacheRule `json:"pullThroughCacheRules"`
	NextToken string      `json:"nextToken,omitempty"`
}

func (s *Service) registerCreationRules() {
	register(s, "CreateRepositoryCreationTemplate", s.createTemplate)
	register(s, "UpdateRepositoryCreationTemplate", s.updateTemplate)
	register(s, "DescribeRepositoryCreationTemplates", s.describeTemplates)
	register(s, "DeleteRepositoryCreationTemplate", s.deleteTemplate)
	register(s, "CreatePullThroughCacheRule", s.createCacheRule)
	register(s, "UpdatePullThroughCacheRule", s.updateCacheRule)
	register(s, "DescribePullThroughCacheRules", s.describeCacheRules)
	register(s, "DeletePullThroughCacheRule", s.deleteCacheRule)
}

func templateNotFound(prefix string) error {
	return bad("RepositoryCreationTemplateNotFoundException", "The repository creation template with prefix '%s' does not exist.", prefix)
}

func (s *Service) createTemplate(ctx context.Context, in *templateInput) (*templateOutput, error) {
	if (in.Prefix != "ROOT" && !repositoryPattern.MatchString(in.Prefix)) || len(in.AppliedFor) == 0 {
		return nil, invalid("Specify a valid prefix and appliedFor value.")
	}
	ref, db, err := s.registryScope(ctx)
	if err != nil {
		return nil, err
	}
	var current templateData
	err = load(db, ref.region, "template", in.Prefix, &current)
	if err == nil {
		return nil, bad("RepositoryCreationTemplateAlreadyExistsException", "The repository creation template with prefix '%s' already exists.", in.Prefix)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	data := templateData{templateInput: *in, Created: protocol.TimePtr(s.now())}
	if data.Mutability == "" {
		data.Mutability = "MUTABLE"
	}
	if data.Encryption == nil {
		data.Encryption = document{"encryptionType": "AES256"}
	}
	return &templateOutput{ref.account, data}, save(db, ref.region, "template", in.Prefix, data)
}

func (s *Service) updateTemplate(ctx context.Context, in *templateInput) (*templateOutput, error) {
	ref, db, err := s.registryScope(ctx)
	if err != nil {
		return nil, err
	}
	var current templateData
	err = load(db, ref.region, "template", in.Prefix, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, templateNotFound(in.Prefix)
	}
	if err != nil {
		return nil, err
	}
	if in.AppliedFor != nil {
		current.AppliedFor = in.AppliedFor
	}
	if in.Description != nil {
		current.Description = in.Description
	}
	if in.CustomRoleARN != nil {
		current.CustomRoleARN = in.CustomRoleARN
	}
	if in.LifecyclePolicy != nil {
		current.LifecyclePolicy = in.LifecyclePolicy
	}
	if in.RepositoryPolicy != nil {
		current.RepositoryPolicy = in.RepositoryPolicy
	}
	if in.Tags != nil {
		current.Tags = in.Tags
	}
	if in.Mutability != "" {
		current.Mutability = in.Mutability
	}
	if in.Exclusions != nil {
		current.Exclusions = in.Exclusions
	}
	if in.Encryption != nil {
		current.Encryption = in.Encryption
	}
	current.Updated = protocol.TimePtr(s.now())
	return &templateOutput{ref.account, current}, save(db, ref.region, "template", in.Prefix, current)
}

func (s *Service) describeTemplates(ctx context.Context, in *describeTemplatesInput) (*describeTemplatesOutput, error) {
	ref, db, err := s.registryScope(ctx)
	if err != nil {
		return nil, err
	}
	templates, next, err := listObjects[templateData](db, ref.region, "template", in.Prefixes, in.pageInput)
	return &describeTemplatesOutput{ref.account, templates, next}, err
}

func (s *Service) deleteTemplate(ctx context.Context, in *templateInput) (*templateOutput, error) {
	ref, db, err := s.registryScope(ctx)
	if err != nil {
		return nil, err
	}
	var data templateData
	err = load(db, ref.region, "template", in.Prefix, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, templateNotFound(in.Prefix)
	}
	if err != nil {
		return nil, err
	}
	return &templateOutput{ref.account, data}, remove(db, ref.region, "template", in.Prefix)
}

func cacheNotFound(prefix string) error {
	return bad("PullThroughCacheRuleNotFoundException", "The pull through cache rule with prefix '%s' does not exist.", prefix)
}

func (s *Service) cacheScope(ctx context.Context, account string) (repoRef, *sql.DB, error) {
	ref, err := scope(ctx, account)
	if err != nil {
		return ref, nil, err
	}
	db, err := s.db(ref.account)
	return ref, db, err
}

func (s *Service) createCacheRule(ctx context.Context, in *cacheRuleInput) (*cacheRule, error) {
	if !repositoryPattern.MatchString(in.Prefix) || in.URL == "" {
		return nil, invalid("Specify a valid repository prefix and upstream registry URL.")
	}
	ref, db, err := s.cacheScope(ctx, in.RegistryID)
	if err != nil {
		return nil, err
	}
	var data cacheRule
	err = load(db, ref.region, "cacheRule", in.Prefix, &data)
	if err == nil {
		return nil, bad("PullThroughCacheRuleAlreadyExistsException", "The pull through cache rule with prefix '%s' already exists.", in.Prefix)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	data = cacheRule{cacheRuleInput: *in, Created: protocol.TimePtr(s.now())}
	data.RegistryID = ref.account
	return &data, save(db, ref.region, "cacheRule", in.Prefix, data)
}

func (s *Service) updateCacheRule(ctx context.Context, in *cacheRuleInput) (*cacheRule, error) {
	ref, db, err := s.cacheScope(ctx, in.RegistryID)
	if err != nil {
		return nil, err
	}
	var data cacheRule
	err = load(db, ref.region, "cacheRule", in.Prefix, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, cacheNotFound(in.Prefix)
	}
	if err != nil {
		return nil, err
	}
	if in.CredentialARN != nil {
		data.CredentialARN = in.CredentialARN
	}
	if in.CustomRoleARN != nil {
		data.CustomRoleARN = in.CustomRoleARN
	}
	if in.UpstreamRoleARN != nil {
		data.UpstreamRoleARN = in.UpstreamRoleARN
	}
	data.Updated = protocol.TimePtr(s.now())
	return &data, save(db, ref.region, "cacheRule", in.Prefix, data)
}

func (s *Service) describeCacheRules(ctx context.Context, in *describeCacheInput) (*describeCacheOutput, error) {
	ref, db, err := s.cacheScope(ctx, in.RegistryID)
	if err != nil {
		return nil, err
	}
	rules, next, err := listObjects[cacheRule](db, ref.region, "cacheRule", in.Prefixes, in.pageInput)
	return &describeCacheOutput{rules, next}, err
}

func (s *Service) deleteCacheRule(ctx context.Context, in *cacheRuleInput) (*cacheRule, error) {
	ref, db, err := s.cacheScope(ctx, in.RegistryID)
	if err != nil {
		return nil, err
	}
	var data cacheRule
	err = load(db, ref.region, "cacheRule", in.Prefix, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, cacheNotFound(in.Prefix)
	}
	if err != nil {
		return nil, err
	}
	return &data, remove(db, ref.region, "cacheRule", in.Prefix)
}

func listObjects[T any](db *sql.DB, region, kind string, names []string, page pageInput) ([]T, string, error) {
	var err error
	if len(names) == 0 {
		names, err = objectNames(db, region, kind)
		if err != nil {
			return nil, "", err
		}
	}
	out := []T{}
	for _, name := range names {
		var item T
		err := load(db, region, kind, name, &item)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		out = append(out, item)
	}
	return paginate(out, page, 100, 1000)
}
