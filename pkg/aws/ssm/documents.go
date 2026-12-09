package ssm

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"sigs.k8s.io/yaml"
)

const documents = "document"

type documentRecord struct {
	Versions    []documentVersion
	Default     string
	Shares      map[string]string
	LastVersion int
}

type documentVersion struct {
	DocumentDescription
	Content     string
	Attachments []AttachmentsSource
}

type documentBody struct {
	SchemaVersion string
	Description   string
	AssumeRole    string
	SessionType   string
	Parameters    map[string]struct {
		Type        string
		Description string
		Default     any
	}
	MainSteps []documentStep
	Outputs   []string
}

type documentStep struct {
	Name           string
	Action         string
	Inputs         map[string]any
	NextStep       string
	IsEnd          bool
	OnFailure      string
	TimeoutSeconds int
	Outputs        []struct{ Name, Selector, Type string }
}

var docName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,128}$`)

var builtins = map[string]struct{ kind, content string }{
	"AWS-RunShellScript":             {"Command", `{"schemaVersion":"2.2","parameters":{"commands":{"type":"StringList"},"workingDirectory":{"type":"String","default":""},"executionTimeout":{"type":"String","default":"3600"}},"mainSteps":[{"name":"awsrunShellScript","action":"aws:runShellScript","inputs":{"runCommand":"{{ commands }}","workingDirectory":"{{ workingDirectory }}","timeoutSeconds":"{{ executionTimeout }}"}}]}`},
	"AWS-RunPowerShellScript":        {"Command", `{"schemaVersion":"2.2","parameters":{"commands":{"type":"StringList"},"workingDirectory":{"type":"String","default":""},"executionTimeout":{"type":"String","default":"3600"}},"mainSteps":[{"name":"awsrunPowerShellScript","action":"aws:runPowerShellScript"}]}`},
	"AWS-RunPatchBaseline":           {"Command", `{"schemaVersion":"2.2","mainSteps":[{"name":"PatchLinux","action":"aws:runPatchBaseline"}]}`},
	"AWS-GatherSoftwareInventory":    {"Command", `{"schemaVersion":"2.2","mainSteps":[{"name":"awssoftwareInventory","action":"aws:softwareInventory"}]}`},
	"AWS-StartPortForwardingSession": {"Session", `{"schemaVersion":"1.0","sessionType":"Port","parameters":{"portNumber":{"type":"String","default":"80"},"localPortNumber":{"type":"String","default":"0"}}}`},
	"AWS-StartInteractiveCommand":    {"Session", `{"schemaVersion":"1.0","sessionType":"InteractiveCommands","parameters":{"command":{"type":"String"}}}`},
	"AWS-StartSSHSession":            {"Session", `{"schemaVersion":"1.0","sessionType":"Port","parameters":{"portNumber":{"type":"String","default":"22"}}}`},
	"SSM-SessionManagerRunShell":     {"Session", `{"schemaVersion":"1.0","sessionType":"Standard_Stream"}`},
}

func newDocumentVersion(in CreateDocumentInput, owner, version string, date *Time) (documentVersion, error) {
	if in.DocumentFormat == "" {
		in.DocumentFormat = "JSON"
	}
	if in.DocumentType == "" {
		in.DocumentType = "Command"
	}
	var body documentBody
	var err error
	switch in.DocumentFormat {
	case "JSON":
		err = json.Unmarshal([]byte(in.Content), &body)
	case "YAML":
		err = yaml.Unmarshal([]byte(in.Content), &body)
	default:
		return documentVersion{}, ssmerr("InvalidDocumentContent", "Invalid document format %s.", in.DocumentFormat)
	}
	if err != nil {
		return documentVersion{}, ssmerr("InvalidDocumentContent", "Invalid document content: %v", err)
	}
	if body.SchemaVersion == "" {
		return documentVersion{}, ssmerr("InvalidDocumentContent", "The document must contain a schemaVersion.")
	}
	if err := checkTags(in.Tags); err != nil {
		return documentVersion{}, err
	}
	d := documentVersion{Content: in.Content, Attachments: in.Attachments, DocumentDescription: DocumentDescription{
		Name: in.Name, Owner: owner, DocumentVersion: version, CreatedDate: date, Status: "Active",
		Sha1: fmt.Sprintf("%x", sha1.Sum([]byte(in.Content))),
		Hash: fmt.Sprintf("%x", sha256.Sum256([]byte(in.Content))), HashType: "Sha256", PlatformTypes: []string{"Linux"},
		Description: body.Description, SchemaVersion: body.SchemaVersion, DocumentType: in.DocumentType,
		DocumentFormat: in.DocumentFormat, VersionName: in.VersionName, DisplayName: in.DisplayName,
		TargetType: in.TargetType, Tags: in.Tags, Requires: in.Requires,
	}}
	for name, p := range body.Parameters {
		param := DocumentParameter{Name: name, Type: p.Type, Description: p.Description}
		if p.Default != nil {
			param.DefaultValue = fmt.Sprint(p.Default)
		}
		d.Parameters = append(d.Parameters, param)
	}
	sort.Slice(d.Parameters, func(i, j int) bool { return d.Parameters[i].Name < d.Parameters[j].Name })
	return d, nil
}

func (s *Service) lookupDocument(ctx context.Context, name string) (documentRecord, error) {
	if b, ok := builtins[name]; ok {
		v, err := newDocumentVersion(CreateDocumentInput{Name: name, Content: b.content, DocumentType: b.kind}, "Amazon", "1", nil)
		return documentRecord{Versions: []documentVersion{v}, Default: "1"}, err
	}
	r, err := readResource[documentRecord](s, ctx, documents, name)
	if missing(err) {
		err = ssmerr("InvalidDocument", "The specified document %s does not exist.", name)
	}
	return r, err
}

func (r documentRecord) selectVersion(version, versionName string) (documentVersion, error) {
	latest := r.Versions[len(r.Versions)-1].DocumentVersion
	switch version {
	case "", "$DEFAULT":
		version = r.Default
	case "$LATEST":
		version = latest
	}
	for _, d := range r.Versions {
		if versionName != "" && d.VersionName == versionName || versionName == "" && d.DocumentVersion == version {
			d.DefaultVersion, d.LatestVersion = r.Default, latest
			d.Tags = r.Versions[len(r.Versions)-1].Tags
			return d, nil
		}
	}
	return documentVersion{}, ssmerr("InvalidDocumentVersion", "The specified document version does not exist.")
}

func (s *Service) document(ctx context.Context, name, version, versionName string) (documentVersion, error) {
	r, err := s.lookupDocument(ctx, name)
	if err != nil {
		return documentVersion{}, err
	}
	return r.selectVersion(version, versionName)
}

func (s *Service) editableDocument(ctx context.Context, name string) (documentRecord, error) {
	if _, ok := builtins[name]; ok {
		return documentRecord{}, ssmerr("InvalidDocumentOperation", "AWS-owned documents cannot be modified.")
	}
	return s.lookupDocument(ctx, name)
}

func (s *Service) registerDocuments() {
	registerSSM(s, "CreateDocument", serial(s, s.createDocument))
	registerSSM(s, "UpdateDocument", serial(s, s.updateDocument))
	registerSSM(s, "UpdateDocumentDefaultVersion", serial(s, s.updateDefaultDocument))
	registerSSM(s, "DeleteDocument", serial(s, s.deleteDocument))
	registerSSM(s, "ModifyDocumentPermission", serial(s, s.modifyDocumentPermission))
	registerSSM(s, "DescribeDocumentPermission", s.describeDocumentPermission)
	registerSSM(s, "ListDocuments", s.listDocuments)
	registerSSM(s, "ListDocumentVersions", s.listDocumentVersions)
	registerSSM(s, "DescribeDocument", func(ctx context.Context, in *DescribeDocumentInput) (*DescribeDocumentOutput, error) {
		d, err := s.document(ctx, in.Name, in.DocumentVersion, in.VersionName)
		return &DescribeDocumentOutput{Document: &d.DocumentDescription}, err
	})
	registerSSM(s, "GetDocument", s.getDocument)
}

func (s *Service) createDocument(ctx context.Context, in *CreateDocumentInput) (*CreateDocumentOutput, error) {
	_, builtin := builtins[in.Name]
	if builtin || !docName.MatchString(in.Name) || strings.HasPrefix(in.Name, "AWS-") || strings.HasPrefix(in.Name, "Amazon") {
		return nil, ssmerr("InvalidDocument", "The document name is invalid.")
	}
	_, err := readResource[documentRecord](s, ctx, documents, in.Name)
	if err == nil {
		return nil, ssmerr("DocumentAlreadyExists", "The specified document already exists.")
	}
	if !missing(err) {
		return nil, err
	}
	d, err := newDocumentVersion(*in, protocol.CallerFrom(ctx).Account, "1", stamp(s.now()))
	if err != nil {
		return nil, err
	}
	d.DefaultVersion, d.LatestVersion = "1", "1"
	r := documentRecord{Versions: []documentVersion{d}, Default: "1"}
	return &CreateDocumentOutput{DocumentDescription: &d.DocumentDescription}, s.save(ctx, documents, in.Name, r)
}

func (s *Service) updateDocument(ctx context.Context, in *UpdateDocumentInput) (*UpdateDocumentOutput, error) {
	r, err := s.editableDocument(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	last := r.Versions[len(r.Versions)-1]
	if in.DocumentVersion != "" && in.DocumentVersion != "$LATEST" && in.DocumentVersion != last.DocumentVersion {
		return nil, ssmerr("InvalidDocumentVersion", "Only the latest document version can be updated.")
	}
	for _, v := range r.Versions {
		if v.Content == in.Content {
			return nil, ssmerr("DuplicateDocumentContent", "The content of the document is the same as an existing version.")
		}
		if in.VersionName != "" && in.VersionName == v.VersionName {
			return nil, ssmerr("DuplicateDocumentVersionName", "The document version name already exists.")
		}
	}
	n, _ := strconv.Atoi(last.DocumentVersion)
	n = max(n, r.LastVersion)
	r.LastVersion = n + 1
	if in.DocumentFormat == "" {
		in.DocumentFormat = last.DocumentFormat
	}
	if in.TargetType == "" {
		in.TargetType = last.TargetType
	}
	if in.Attachments == nil {
		in.Attachments = last.Attachments
	}
	d, err := newDocumentVersion(CreateDocumentInput{Content: in.Content, Attachments: in.Attachments, Name: in.Name, DisplayName: in.DisplayName, VersionName: in.VersionName,
		DocumentType: last.DocumentType, DocumentFormat: in.DocumentFormat, TargetType: in.TargetType, Tags: last.Tags, Requires: last.Requires}, last.Owner, strconv.Itoa(n+1), stamp(s.now()))
	if err != nil {
		return nil, err
	}
	d.DefaultVersion, d.LatestVersion = r.Default, d.DocumentVersion
	r.Versions = append(r.Versions, d)
	return &UpdateDocumentOutput{DocumentDescription: &d.DocumentDescription}, s.save(ctx, documents, in.Name, r)
}

func (s *Service) updateDefaultDocument(ctx context.Context, in *UpdateDocumentDefaultVersionInput) (*UpdateDocumentDefaultVersionOutput, error) {
	r, err := s.editableDocument(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	d, err := r.selectVersion(in.DocumentVersion, "")
	if err != nil {
		return nil, err
	}
	r.Default = d.DocumentVersion
	return &UpdateDocumentDefaultVersionOutput{Description: &DocumentDefaultVersionDescription{Name: in.Name, DefaultVersion: r.Default, DefaultVersionName: d.VersionName}}, s.save(ctx, documents, in.Name, r)
}

func (s *Service) deleteDocument(ctx context.Context, in *DeleteDocumentInput) (*DeleteDocumentOutput, error) {
	r, err := s.editableDocument(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	if in.DocumentVersion == "" && in.VersionName == "" {
		return nil, s.remove(ctx, documents, in.Name)
	}
	d, err := r.selectVersion(in.DocumentVersion, in.VersionName)
	if err != nil {
		return nil, err
	}
	if d.DocumentVersion == r.Default {
		return nil, ssmerr("InvalidDocumentOperation", "The default document version cannot be deleted.")
	}
	r.Versions = slices.DeleteFunc(r.Versions, func(v documentVersion) bool { return v.DocumentVersion == d.DocumentVersion })
	r.Versions[len(r.Versions)-1].Tags = d.Tags
	return nil, s.save(ctx, documents, in.Name, r)
}

func (s *Service) getDocument(ctx context.Context, in *GetDocumentInput) (*GetDocumentOutput, error) {
	d, err := s.document(ctx, in.Name, in.DocumentVersion, in.VersionName)
	if err != nil {
		return nil, err
	}
	content, format := d.Content, d.DocumentFormat
	if in.DocumentFormat != "" && in.DocumentFormat != format {
		switch in.DocumentFormat {
		case "JSON":
			b, e := yaml.YAMLToJSON([]byte(content))
			content, err = string(b), e
		case "YAML":
			b, e := yaml.JSONToYAML([]byte(content))
			content, err = string(b), e
		default:
			return nil, ssmerr("InvalidDocumentContent", "Invalid document format %s.", in.DocumentFormat)
		}
		format = in.DocumentFormat
	}
	return &GetDocumentOutput{Name: d.Name, Content: content, DocumentFormat: format, DocumentType: d.DocumentType, DisplayName: d.DisplayName,
		Status: d.Status, CreatedDate: d.CreatedDate, DocumentVersion: d.DocumentVersion, VersionName: d.VersionName, Requires: d.Requires}, err
}

func (s *Service) listDocuments(ctx context.Context, in *ListDocumentsInput) (*ListDocumentsOutput, error) {
	records, err := listResources[documentRecord](s, ctx, documents)
	if err != nil {
		return nil, err
	}
	for name := range builtins {
		r, err := s.lookupDocument(ctx, name)
		if err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	var ids []DocumentIdentifier
	for _, r := range records {
		d, _ := r.selectVersion("", "")
		filters := append([]DocumentKeyValuesFilter(nil), in.Filters...)
		for _, f := range in.DocumentFilterList {
			filters = append(filters, DocumentKeyValuesFilter{Key: f.Key, Values: []string{f.Value}})
		}
		if !slices.ContainsFunc(filters, func(f DocumentKeyValuesFilter) bool {
			switch strings.ToLower(f.Key) {
			case "name":
				return !slices.ContainsFunc(f.Values, func(v string) bool { return strings.HasPrefix(d.Name, v) })
			case "owner":
				return !slices.ContainsFunc(f.Values, func(v string) bool { return v == d.Owner || v == "Self" && d.Owner == protocol.CallerFrom(ctx).Account })
			case "documenttype":
				return !slices.Contains(f.Values, d.DocumentType)
			case "documentformat":
				return !slices.Contains(f.Values, d.DocumentFormat)
			case "targettype":
				return !slices.Contains(f.Values, d.TargetType)
			case "platformtypes":
				return !slices.ContainsFunc(d.PlatformTypes, func(p string) bool { return slices.Contains(f.Values, p) })
			}
			if key, ok := strings.CutPrefix(f.Key, "tag:"); ok {
				return !slices.ContainsFunc(d.Tags, func(tag Tag) bool { return tag.Key == key && slices.Contains(f.Values, tag.Value) })
			}
			return false
		}) {
			ids = append(ids, DocumentIdentifier{Name: d.Name, Owner: d.Owner, CreatedDate: d.CreatedDate, DisplayName: d.DisplayName, VersionName: d.VersionName, DocumentVersion: d.DocumentVersion,
				DocumentType: d.DocumentType, DocumentFormat: d.DocumentFormat, SchemaVersion: d.SchemaVersion, TargetType: d.TargetType, PlatformTypes: d.PlatformTypes, Tags: d.Tags, Requires: d.Requires})
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].Name < ids[j].Name })
	items, next, err := page(ids, in.MaxResults, in.NextToken)
	return &ListDocumentsOutput{DocumentIdentifiers: items, NextToken: next}, err
}

func (s *Service) listDocumentVersions(ctx context.Context, in *ListDocumentVersionsInput) (*ListDocumentVersionsOutput, error) {
	r, err := s.lookupDocument(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	var versions []DocumentVersionInfo
	for _, d := range r.Versions {
		versions = append(versions, DocumentVersionInfo{Name: d.Name, DisplayName: d.DisplayName, DocumentVersion: d.DocumentVersion, VersionName: d.VersionName,
			CreatedDate: d.CreatedDate, DocumentFormat: d.DocumentFormat, Status: d.Status, IsDefaultVersion: pointer(d.DocumentVersion == r.Default)})
	}
	items, next, err := page(versions, in.MaxResults, in.NextToken)
	return &ListDocumentVersionsOutput{DocumentVersions: items, NextToken: next}, err
}

func (s *Service) modifyDocumentPermission(ctx context.Context, in *ModifyDocumentPermissionInput) (*ModifyDocumentPermissionOutput, error) {
	r, err := s.editableDocument(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	if in.PermissionType != "Share" {
		return nil, ssmerr("InvalidPermissionType", "The permission type must be Share.")
	}
	d, err := r.selectVersion(in.SharedDocumentVersion, "")
	if err != nil {
		return nil, err
	}
	if r.Shares == nil {
		r.Shares = map[string]string{}
	}
	for _, id := range in.AccountIdsToRemove {
		delete(r.Shares, id)
	}
	for _, id := range in.AccountIdsToAdd {
		r.Shares[id] = d.DocumentVersion
	}
	return nil, s.save(ctx, documents, in.Name, r)
}

func (s *Service) describeDocumentPermission(ctx context.Context, in *DescribeDocumentPermissionInput) (*DescribeDocumentPermissionOutput, error) {
	r, err := s.lookupDocument(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	if in.PermissionType != "Share" {
		return nil, ssmerr("InvalidPermissionType", "The permission type must be Share.")
	}
	var ids []string
	for id := range r.Shares {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	ids, next, err := page(ids, in.MaxResults, in.NextToken)
	out := &DescribeDocumentPermissionOutput{AccountIds: ids, NextToken: next}
	for _, id := range ids {
		out.AccountSharingInfoList = append(out.AccountSharingInfoList, AccountSharingInfo{AccountId: id, SharedDocumentVersion: r.Shares[id]})
	}
	return out, err
}
