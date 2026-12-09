package cloudformation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// The type registry. ListTypes and DescribeType describe the resource types
// aws-local creates, which come from the provider table. RegisterType and
// ActivateType store a type, its versions and its configuration; hooks are
// stored the same way and never run.

type registeredType struct {
	Type, TypeName, Arn, DefaultVersionId string
	Versions                              []typeVersion
	Description                           string
	Activated                             bool
	PublicTypeArn, PublisherId            string
	LoggingConfig                         *loggingConfig
	ExecutionRoleArn                      string
	Configurations                        map[string]typeConfiguration
}

type typeVersion struct {
	VersionId, Arn, SchemaHandlerPackage string
	Created                              time.Time
}

type typeConfiguration struct {
	Arn, Alias, Configuration string
	LastUpdated               time.Time
}

type registration struct {
	Token, Type, TypeName, TypeArn, VersionArn string
	Created                                    time.Time
}

type registryDoc struct {
	Types         []*registeredType
	Registrations []*registration
}

type loggingConfig struct{ LogRoleArn, LogGroupName string }

func (s *Service) loadRegistry(c protocol.Caller) (*registryDoc, error) {
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	var data []byte
	doc := &registryDoc{}
	err = db.QueryRow(`SELECT data FROM cfn_registry WHERE region=?`, c.Region).Scan(&data)
	if err != nil {
		if missing(err) {
			return doc, nil
		}
		return nil, err
	}
	return doc, json.Unmarshal(data, doc)
}

func (s *Service) saveRegistry(c protocol.Caller, doc *registryDoc) error {
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return err
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO cfn_registry(region,data) VALUES(?,?) ON CONFLICT(region) DO UPDATE SET data=excluded.data`, c.Region, data)
	return err
}

var typeNamePattern = regexp.MustCompile(`^[A-Za-z0-9]{2,64}::[A-Za-z0-9]{2,64}::[A-Za-z0-9]{2,64}(::MODULE)?$`)

func typeKind(kind string) string { return strings.ToLower(kind) }

func typeARN(c protocol.Caller, account bool, kind, name string) string {
	owner := ""
	if account {
		owner = c.Account
	}
	return fmt.Sprintf("arn:aws:cloudformation:%s:%s:type/%s/%s", c.Region, owner, typeKind(kind), strings.ReplaceAll(strings.TrimSuffix(name, "::MODULE"), "::", "-"))
}

func versionID(n int) string { return fmt.Sprintf("%08d", n) }

// builtInTypes are the resource types aws-local creates, as public types.
func builtInTypes(c protocol.Caller, now time.Time) []*registeredType {
	kinds := append(providers.Kinds(), "AWS::CloudFormation::Stack", "AWS::CloudFormation::WaitCondition", "AWS::CloudFormation::WaitConditionHandle", "AWS::CloudFormation::CustomResource", macroKind)
	slices.Sort(kinds)
	var out []*registeredType
	for _, kind := range kinds {
		arn := typeARN(c, false, "RESOURCE", kind)
		out = append(out, &registeredType{Type: "RESOURCE", TypeName: kind, Arn: arn, DefaultVersionId: versionID(1), Activated: true, PublisherId: "AWS",
			Description: "The " + kind + " resource type, as aws-local creates it.",
			Versions:    []typeVersion{{VersionId: versionID(1), Arn: arn + "/" + versionID(1), Created: now}}})
	}
	return out
}

type typeSummary struct {
	Type, TypeName, DefaultVersionId, TypeArn string
	LastUpdated                               protocol.Time
	Description                               string `json:",omitempty"`
	PublisherId                               string `json:",omitempty"`
	IsActivated                               bool
}

type typeFilters struct {
	Category, PublisherId, TypeNamePrefix string
}

type listTypesInput struct {
	Visibility, ProvisioningType, DeprecatedStatus, Type string
	Filters                                              *typeFilters
	MaxResults                                           int
	NextToken                                            string
}

type listTypesResult struct {
	TypeSummaries []typeSummary
	NextToken     string `json:",omitempty"`
}

func (s *Service) listTypes(ctx context.Context, in *listTypesInput) (*listTypesResult, error) {
	c := protocol.CallerFrom(ctx)
	if in.Visibility != "" && in.Visibility != "PUBLIC" && in.Visibility != "PRIVATE" {
		return nil, invalid("Visibility must be PUBLIC or PRIVATE")
	}
	if in.DeprecatedStatus == "DEPRECATED" {
		return &listTypesResult{}, nil
	}
	types := builtInTypes(c, s.now())
	if in.Visibility != "PUBLIC" {
		s.mu.Lock()
		doc, err := s.loadRegistry(c)
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		types = doc.Types
	}
	var all []typeSummary
	for _, t := range types {
		if in.Type != "" && t.Type != in.Type || in.Filters != nil && in.Filters.TypeNamePrefix != "" && !strings.HasPrefix(t.TypeName, in.Filters.TypeNamePrefix) {
			continue
		}
		if in.Filters != nil && in.Filters.PublisherId != "" && t.PublisherId != in.Filters.PublisherId {
			continue
		}
		updated := t.Versions[len(t.Versions)-1].Created
		all = append(all, typeSummary{t.Type, t.TypeName, t.DefaultVersionId, t.Arn, protocol.At(updated), t.Description, t.PublisherId, t.Activated})
	}
	items, next, err := page(all, in.NextToken, in.MaxResults)
	return &listTypesResult{items, next}, err
}

type typeIdentifier struct {
	Type, TypeName, Arn, TypeArn, VersionId, PublisherId, PublicVersionNumber string
}

// resolveType finds a registered type by ARN or by kind and name, and a
// built-in resource type the same way.
func (s *Service) resolveType(c protocol.Caller, doc *registryDoc, id typeIdentifier) (*registeredType, error) {
	arn := id.Arn
	if arn == "" {
		arn = id.TypeArn
	}
	for _, t := range append(slices.Clone(doc.Types), builtInTypes(c, s.now())...) {
		if arn != "" && (t.Arn == arn || slices.ContainsFunc(t.Versions, func(v typeVersion) bool { return v.Arn == arn })) {
			return t, nil
		}
		if arn == "" && id.TypeName == t.TypeName && (id.Type == "" || id.Type == t.Type) {
			return t, nil
		}
	}
	name := id.TypeName
	if name == "" {
		name = arn
	}
	return nil, protocol.NotFound("TypeNotFoundException", "The type '%s' cannot be found.", name)
}

type describeTypeResult struct {
	Arn, Type, TypeName, DefaultVersionId string
	IsDefaultVersion                      bool
	Description                           string `json:",omitempty"`
	Schema                                string `json:",omitempty"`
	ProvisioningType                      string `json:",omitempty"`
	DeprecatedStatus                      string
	LoggingConfig                         *loggingConfig `json:",omitempty"`
	ExecutionRoleArn                      string         `json:",omitempty"`
	Visibility                            string
	SourceUrl                             string `json:",omitempty"`
	LastUpdated, TimeCreated              protocol.Time
	ConfigurationSchema                   string `json:",omitempty"`
	PublisherId                           string `json:",omitempty"`
	OriginalTypeName                      string `json:",omitempty"`
	OriginalTypeArn                       string `json:",omitempty"`
	IsActivated                           bool
}

func (s *Service) describeType(ctx context.Context, in *typeIdentifier) (*describeTypeResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	doc, err := s.loadRegistry(c)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	t, err := s.resolveType(c, doc, *in)
	if err != nil {
		return nil, err
	}
	version := t.Versions[len(t.Versions)-1]
	wanted := in.VersionId
	if i := slices.IndexFunc(t.Versions, func(v typeVersion) bool { return v.Arn == in.Arn && in.Arn != "" }); i >= 0 {
		wanted = t.Versions[i].VersionId
	}
	if wanted == "" {
		wanted = t.DefaultVersionId
	}
	if i := slices.IndexFunc(t.Versions, func(v typeVersion) bool { return v.VersionId == wanted }); i >= 0 {
		version = t.Versions[i]
	} else {
		return nil, protocol.NotFound("TypeNotFoundException", "The type '%s' cannot be found.", t.TypeName)
	}
	out := &describeTypeResult{Arn: version.Arn, Type: t.Type, TypeName: t.TypeName, DefaultVersionId: t.DefaultVersionId, IsDefaultVersion: version.VersionId == t.DefaultVersionId,
		Description: t.Description, DeprecatedStatus: "LIVE", LoggingConfig: t.LoggingConfig, ExecutionRoleArn: t.ExecutionRoleArn, Visibility: "PRIVATE",
		LastUpdated: protocol.At(version.Created), TimeCreated: protocol.At(t.Versions[0].Created), PublisherId: t.PublisherId, IsActivated: t.Activated}
	if t.PublisherId == "AWS" {
		out.Visibility, out.ProvisioningType = "PUBLIC", "FULLY_MUTABLE"
		out.Schema = fmt.Sprintf(`{"typeName":%q,"description":%q,"properties":{},"additionalProperties":true}`, t.TypeName, t.Description)
	}
	if t.PublicTypeArn != "" {
		out.OriginalTypeArn = t.PublicTypeArn
	}
	return out, nil
}

// emptyResult is an output shape with no members, which awsQuery clients
// expect an empty result element for.
type emptyResult struct{}

type registerTypeInput struct {
	Type, TypeName, SchemaHandlerPackage, ExecutionRoleArn, ClientRequestToken string
	LoggingConfig                                                              *loggingConfig
}

type registrationToken struct{ RegistrationToken string }

func (s *Service) registerType(ctx context.Context, in *registerTypeInput) (*registrationToken, error) {
	c := protocol.CallerFrom(ctx)
	if in.Type != "RESOURCE" && in.Type != "MODULE" && in.Type != "HOOK" {
		return nil, invalid("Type must be RESOURCE, MODULE or HOOK")
	}
	if !typeNamePattern.MatchString(in.TypeName) {
		return nil, invalid("Type name '%s' isn't valid. It has three parts separated by ::, such as MyOrg::Service::Resource", in.TypeName)
	}
	if !strings.HasPrefix(in.SchemaHandlerPackage, "s3://") && !strings.HasPrefix(in.SchemaHandlerPackage, "https://") {
		return nil, invalid("SchemaHandlerPackage must be an S3 URL")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadRegistry(c)
	if err != nil {
		return nil, err
	}
	for _, r := range doc.Registrations {
		if in.ClientRequestToken != "" && r.Token == in.ClientRequestToken {
			return &registrationToken{r.Token}, nil
		}
	}
	t := slicesFind(doc.Types, func(t *registeredType) bool { return t.TypeName == in.TypeName && t.Type == in.Type })
	if t == nil {
		t = &registeredType{Type: in.Type, TypeName: in.TypeName, Arn: typeARN(c, true, in.Type, in.TypeName), DefaultVersionId: versionID(1)}
		doc.Types = append(doc.Types, t)
	}
	version := typeVersion{VersionId: versionID(len(t.Versions) + 1), SchemaHandlerPackage: in.SchemaHandlerPackage, Created: s.now()}
	version.Arn = t.Arn + "/" + version.VersionId
	t.Versions = append(t.Versions, version)
	if in.LoggingConfig != nil {
		t.LoggingConfig = in.LoggingConfig
	}
	if in.ExecutionRoleArn != "" {
		t.ExecutionRoleArn = in.ExecutionRoleArn
	}
	token := in.ClientRequestToken
	if token == "" {
		token = s.uuid()
	}
	doc.Registrations = append(doc.Registrations, &registration{Token: token, Type: in.Type, TypeName: in.TypeName, TypeArn: t.Arn, VersionArn: version.Arn, Created: s.now()})
	return &registrationToken{token}, s.saveRegistry(c, doc)
}

func slicesFind[T any](items []T, match func(T) bool) T {
	var zero T
	for _, item := range items {
		if match(item) {
			return item
		}
	}
	return zero
}

type describeRegistrationInput struct{ RegistrationToken string }
type registrationResult struct {
	ProgressStatus, Description, TypeArn, TypeVersionArn string
}

func (s *Service) describeRegistration(ctx context.Context, in *describeRegistrationInput) (*registrationResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadRegistry(c)
	if err != nil {
		return nil, err
	}
	r := slicesFind(doc.Registrations, func(r *registration) bool { return r.Token == in.RegistrationToken })
	if r == nil {
		return nil, protocol.NotFound("CFNRegistryException", "Registration %s not found", in.RegistrationToken)
	}
	return &registrationResult{"COMPLETE", "aws-local stored the type. It doesn't run its handlers.", r.TypeArn, r.VersionArn}, nil
}

type listRegistrationsInput struct {
	Type, TypeName, TypeArn, RegistrationStatusFilter, NextToken string
	MaxResults                                                   int
}
type listRegistrationsResult struct {
	RegistrationTokenList []string
	NextToken             string `json:",omitempty"`
}

func (s *Service) listRegistrations(ctx context.Context, in *listRegistrationsInput) (*listRegistrationsResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadRegistry(c)
	if err != nil {
		return nil, err
	}
	if in.TypeName == "" && in.TypeArn == "" {
		return nil, invalid("Specify TypeName or TypeArn")
	}
	tokens := []string{}
	for _, r := range doc.Registrations {
		if (in.TypeName == "" || r.TypeName == in.TypeName) && (in.TypeArn == "" || r.TypeArn == in.TypeArn) && (in.Type == "" || r.Type == in.Type) &&
			(in.RegistrationStatusFilter == "" || in.RegistrationStatusFilter == "COMPLETE") {
			tokens = append(tokens, r.Token)
		}
	}
	items, next, err := page(tokens, in.NextToken, in.MaxResults)
	return &listRegistrationsResult{items, next}, err
}

type typeVersionSummary struct {
	Type, TypeName, VersionId string
	IsDefaultVersion          bool
	Arn                       string
	TimeCreated               protocol.Time
	Description               string `json:",omitempty"`
}
type listVersionsInput struct {
	Type, TypeName, Arn, DeprecatedStatus, PublisherId, NextToken string
	MaxResults                                                    int
}
type listVersionsResult struct {
	TypeVersionSummaries []typeVersionSummary
	NextToken            string `json:",omitempty"`
}

func (s *Service) listTypeVersions(ctx context.Context, in *listVersionsInput) (*listVersionsResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	doc, err := s.loadRegistry(c)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	t, err := s.resolveType(c, doc, typeIdentifier{Type: in.Type, TypeName: in.TypeName, Arn: in.Arn})
	if err != nil {
		return nil, err
	}
	var all []typeVersionSummary
	if in.DeprecatedStatus != "DEPRECATED" {
		for _, v := range t.Versions {
			all = append(all, typeVersionSummary{t.Type, t.TypeName, v.VersionId, v.VersionId == t.DefaultVersionId, v.Arn, protocol.At(v.Created), t.Description})
		}
	}
	items, next, err := page(all, in.NextToken, in.MaxResults)
	return &listVersionsResult{items, next}, err
}

func (s *Service) mutableType(c protocol.Caller, doc *registryDoc, id typeIdentifier) (*registeredType, error) {
	t, err := s.resolveType(c, doc, id)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(doc.Types, t) {
		return nil, protocol.Errorf(http.StatusBadRequest, "CFNRegistryException", "The type '%s' is an AWS type. Only types you register or activate can change.", t.TypeName)
	}
	return t, nil
}

func (s *Service) setDefaultVersion(ctx context.Context, in *typeIdentifier) (*emptyResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadRegistry(c)
	if err != nil {
		return nil, err
	}
	t, err := s.mutableType(c, doc, *in)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(t.Versions, func(v typeVersion) bool { return v.VersionId == in.VersionId }) {
		return nil, protocol.NotFound("TypeNotFoundException", "The type '%s' version %s cannot be found.", t.TypeName, in.VersionId)
	}
	t.DefaultVersionId = in.VersionId
	return nil, s.saveRegistry(c, doc)
}

func (s *Service) deregisterType(ctx context.Context, in *typeIdentifier) (*emptyResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadRegistry(c)
	if err != nil {
		return nil, err
	}
	t, err := s.mutableType(c, doc, *in)
	if err != nil {
		return nil, err
	}
	if in.VersionId == "" || len(t.Versions) == 1 {
		doc.Types = slices.DeleteFunc(doc.Types, func(x *registeredType) bool { return x == t })
		return nil, s.saveRegistry(c, doc)
	}
	if in.VersionId == t.DefaultVersionId {
		return nil, protocol.Errorf(http.StatusBadRequest, "CFNRegistryException", "Version %s is the default version of %s. Set another default version first.", in.VersionId, t.TypeName)
	}
	t.Versions = slices.DeleteFunc(t.Versions, func(v typeVersion) bool { return v.VersionId == in.VersionId })
	return nil, s.saveRegistry(c, doc)
}

type activateTypeInput struct {
	Type, PublicTypeArn, PublisherId, TypeName, TypeNameAlias, ExecutionRoleArn, VersionBump string
	AutoUpdate                                                                               bool
	MajorVersion                                                                             int
	LoggingConfig                                                                            *loggingConfig
}
type activateTypeResult struct{ Arn string }

func (s *Service) activateType(ctx context.Context, in *activateTypeInput) (*activateTypeResult, error) {
	c := protocol.CallerFrom(ctx)
	name := in.TypeNameAlias
	if name == "" {
		name = in.TypeName
	}
	if name == "" && in.PublicTypeArn != "" {
		_, tail, _ := strings.Cut(in.PublicTypeArn, ":type/")
		_, tail, _ = strings.Cut(tail, "/")
		name = strings.ReplaceAll(tail, "-", "::")
	}
	if !typeNamePattern.MatchString(name) {
		return nil, invalid("Specify PublicTypeArn or PublisherId with TypeName, and a TypeNameAlias if you want another name. Type names look like MyOrg::Service::Resource")
	}
	kind := in.Type
	if kind == "" {
		kind = "RESOURCE"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadRegistry(c)
	if err != nil {
		return nil, err
	}
	if t := slicesFind(doc.Types, func(t *registeredType) bool { return t.TypeName == name && t.Type == kind }); t != nil {
		return &activateTypeResult{t.Arn}, nil
	}
	t := &registeredType{Type: kind, TypeName: name, Arn: typeARN(c, true, kind, name), DefaultVersionId: versionID(1), Activated: true,
		PublicTypeArn: in.PublicTypeArn, PublisherId: in.PublisherId, LoggingConfig: in.LoggingConfig, ExecutionRoleArn: in.ExecutionRoleArn}
	t.Versions = []typeVersion{{VersionId: versionID(1), Arn: t.Arn + "/" + versionID(1), Created: s.now()}}
	doc.Types = append(doc.Types, t)
	return &activateTypeResult{t.Arn}, s.saveRegistry(c, doc)
}

func (s *Service) deactivateType(ctx context.Context, in *typeIdentifier) (*emptyResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadRegistry(c)
	if err != nil {
		return nil, err
	}
	t, err := s.mutableType(c, doc, *in)
	if err != nil {
		return nil, err
	}
	if !t.Activated {
		return nil, protocol.Errorf(http.StatusBadRequest, "CFNRegistryException", "The type '%s' was registered, not activated. Use DeregisterType.", t.TypeName)
	}
	doc.Types = slices.DeleteFunc(doc.Types, func(x *registeredType) bool { return x == t })
	return nil, s.saveRegistry(c, doc)
}

type setConfigurationInput struct {
	Configuration, ConfigurationAlias, TypeArn, Type, TypeName string
}
type configurationARN struct{ ConfigurationArn string }

func (s *Service) setTypeConfiguration(ctx context.Context, in *setConfigurationInput) (*configurationARN, error) {
	c := protocol.CallerFrom(ctx)
	if !json.Valid([]byte(in.Configuration)) {
		return nil, invalid("Configuration must be a JSON document")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadRegistry(c)
	if err != nil {
		return nil, err
	}
	t, err := s.mutableType(c, doc, typeIdentifier{Type: in.Type, TypeName: in.TypeName, TypeArn: in.TypeArn})
	if err != nil {
		return nil, err
	}
	alias := in.ConfigurationAlias
	if alias == "" {
		alias = "default"
	}
	arn := fmt.Sprintf("arn:aws:cloudformation:%s:%s:type-configuration/%s/%s/%s", c.Region, c.Account, typeKind(t.Type), strings.ReplaceAll(t.TypeName, "::", "-"), alias)
	if t.Configurations == nil {
		t.Configurations = map[string]typeConfiguration{}
	}
	t.Configurations[arn] = typeConfiguration{Arn: arn, Alias: alias, Configuration: in.Configuration, LastUpdated: s.now()}
	return &configurationARN{arn}, s.saveRegistry(c, doc)
}

type typeConfigurationIdentifier struct {
	TypeArn, TypeConfigurationAlias, TypeConfigurationArn, Type, TypeName string
}
type batchDescribeInput struct {
	TypeConfigurationIdentifiers []typeConfigurationIdentifier
}
type typeConfigurationDetails struct {
	Arn, Alias, Configuration, TypeArn, TypeName string
	LastUpdated                                  protocol.Time
	IsDefaultConfiguration                       bool
}
type batchDescribeError struct {
	ErrorCode, ErrorMessage     string
	TypeConfigurationIdentifier typeConfigurationIdentifier
}
type batchDescribeResult struct {
	Errors                        []batchDescribeError
	UnprocessedTypeConfigurations []typeConfigurationIdentifier
	TypeConfigurations            []typeConfigurationDetails
}

func (s *Service) batchDescribeConfigurations(ctx context.Context, in *batchDescribeInput) (*batchDescribeResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.loadRegistry(c)
	if err != nil {
		return nil, err
	}
	out := &batchDescribeResult{}
	for _, id := range in.TypeConfigurationIdentifiers {
		found := false
		for _, t := range doc.Types {
			for _, cfg := range t.Configurations {
				if id.TypeConfigurationArn != "" && cfg.Arn == id.TypeConfigurationArn || id.TypeConfigurationArn == "" && (t.Arn == id.TypeArn || t.TypeName == id.TypeName) &&
					(id.TypeConfigurationAlias == "" || cfg.Alias == id.TypeConfigurationAlias) {
					out.TypeConfigurations = append(out.TypeConfigurations, typeConfigurationDetails{cfg.Arn, cfg.Alias, cfg.Configuration, t.Arn, t.TypeName,
						protocol.At(cfg.LastUpdated), cfg.Alias == "default"})
					found = true
				}
			}
		}
		if !found {
			out.Errors = append(out.Errors, batchDescribeError{"TypeConfigurationNotFound", "The type configuration cannot be found.", id})
		}
	}
	return out, nil
}

type hookResultsInput struct {
	TargetType, TargetId, Status, NextToken string
}
type hookResultsResult struct {
	TargetType, TargetId string
	HookResults          []struct{}
	NextToken            string `json:",omitempty"`
}

// ListHookResults has nothing to list: hooks are stored, not run.
func (s *Service) listHookResults(ctx context.Context, in *hookResultsInput) (*hookResultsResult, error) {
	return &hookResultsResult{TargetType: in.TargetType, TargetId: in.TargetId, HookResults: []struct{}{}}, nil
}

func (s *Service) registerRegistry() {
	t := s.table
	protocol.Register(t, "ListTypes", s.listTypes)
	protocol.Register(t, "DescribeType", s.describeType)
	protocol.Register(t, "RegisterType", s.registerType)
	protocol.Register(t, "DescribeTypeRegistration", s.describeRegistration)
	protocol.Register(t, "ListTypeRegistrations", s.listRegistrations)
	protocol.Register(t, "ListTypeVersions", s.listTypeVersions)
	protocol.Register(t, "SetTypeDefaultVersion", s.setDefaultVersion)
	protocol.Register(t, "DeregisterType", s.deregisterType)
	protocol.Register(t, "ActivateType", s.activateType)
	protocol.Register(t, "DeactivateType", s.deactivateType)
	protocol.Register(t, "SetTypeConfiguration", s.setTypeConfiguration)
	protocol.Register(t, "BatchDescribeTypeConfigurations", s.batchDescribeConfigurations)
	protocol.Register(t, "ListHookResults", s.listHookResults)
}
