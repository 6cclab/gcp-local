// Package ssm emulates AWS Systems Manager over awsJson 1.1.
package ssm

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/seal"
)

// TargetPrefix is Systems Manager's X-Amz-Target prefix.
const TargetPrefix = "AmazonSSM"

// Time is an API timestamp.
type Time = protocol.Time

// DefaultKeyID is the AWS managed key SecureString parameters use when the
// request names none. aws-local keeps these under the seal key alone.
const DefaultKeyID = "alias/aws/ssm"

// KMS is what Parameter Store needs of the KMS service.
type KMS interface {
	EncryptFor(ctx context.Context, account, region, keyID string, plaintext []byte) ([]byte, error)
	DecryptFor(ctx context.Context, account, region, keyID string, blob []byte) ([]byte, error)
	CheckKey(ctx context.Context, account, region, keyID string) error
	// Ready opens the account's KMS database, which must happen before a
	// write transaction on the account's other databases calls KMS.
	Ready(account string) error
}

var steps = []string{
	`CREATE TABLE ssm_params (
		region TEXT NOT NULL,
		name TEXT NOT NULL,
		data TEXT NOT NULL,
		PRIMARY KEY (region, name)
	)`,
	resourceMigration,
	opsSchema,
	awslocal.OutboxSchema("ssm"),
}

// Service implements Systems Manager.
type Service struct {
	stateDir             string
	automation           map[string]*automationJob
	automationCall       automationCaller
	authorizeServiceRole func(context.Context, string) error
	associationScopes    map[scopeKey]bool
	mu                   sync.Mutex
	work                 sync.WaitGroup
	closed               bool
	ec2                  *ec2.Service
	manageAllowed        func(context.Context, ec2.ManagedGuest) bool
	targets              *awslocal.Targets
	jobs                 map[string]*commandJob
	objects              outputWriter
	logs                 *protocol.Table
	sessions             map[string]*liveSession
	endpoint             func() string

	dbs             *awslocal.DBs
	sealer          *seal.Sealer
	kms             KMS
	now             func() time.Time
	table           *protocol.Table
	publicParameter func(string) (string, bool)
	outbox          awslocal.OutboxStore
}

// Open opens Parameter Store's state. kms resolves custom KeyIds; nil
// accepts any key id and keeps values under the seal key alone.
func Open(stateDir string, targets *awslocal.Targets, now func() time.Time, kms KMS) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	sealer, err := seal.FromFile(filepath.Join(awslocal.GlobalDir(stateDir), "seal.key"))
	if err != nil {
		return nil, fmt.Errorf("open the seal key: %w", err)
	}
	s := &Service{stateDir: stateDir, automation: map[string]*automationJob{}, associationScopes: map[scopeKey]bool{}, targets: targets, jobs: map[string]*commandJob{}, sessions: map[string]*liveSession{}, dbs: awslocal.NewDBs(stateDir, "ssm", steps), sealer: sealer, kms: kms, now: now, table: protocol.NewTable("ssm")}
	s.outbox = awslocal.OutboxStore{DBs: s.dbs, Service: "ssm"}
	s.registerOpsItems()
	s.registerWrite()
	s.registerRead()
	s.registerLabelsAndTags()
	s.registerDocuments()
	s.registerCommands()
	s.registerInventory()
	s.registerSessions()
	s.registerAutomation()
	s.registerAssociations()
	s.registerActivations()
	if err := s.restore(); err != nil {
		_ = s.dbs.Close()
		return nil, err
	}
	return s, nil
}

// SetPublicParameterResolver adds read-only public parameters to GetParameter.
func (s *Service) SetPublicParameterResolver(resolve func(string) (string, bool)) {
	s.publicParameter = resolve
}

func (s *Service) public(name, region string) *Parameter {
	if s.publicParameter == nil {
		return nil
	}
	value, ok := s.publicParameter(name)
	if !ok {
		return nil
	}
	return &Parameter{Name: name, Value: value, Type: "String", Version: 1, DataType: "aws:ec2:image", ARN: "arn:aws:ssm:" + region + "::parameter" + name}
}

// Close closes the databases.
func (s *Service) Close() error {
	s.mu.Lock()
	s.closed = true
	for _, l := range s.sessions {
		s.setSessionStatus(l, "Terminated")
		s.endLiveSession(l, "")
	}
	s.closeCommands()
	s.closeAutomation()
	s.mu.Unlock()
	s.work.Wait()
	return s.dbs.Close()
}

func (s *Service) Tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	for id, job := range s.jobs {
		if guests, err := s.managed(job.ctx); err == nil {
			for i, g := range job.guests {
				if j := slices.IndexFunc(guests, func(v ec2.ManagedGuest) bool { return v.ID == g.ID }); j >= 0 {
					job.guests[i] = guests[j]
				} else {
					job.guests[i].Online = false
				}
			}
		}
		s.advanceCommand(id, job)
	}
	s.tickSystemsManager(ctx)
}

// Table is the Systems Manager operation table.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves Systems Manager over awsJson 1.1.
func (s *Service) Handler() http.Handler {
	h := protocol.JSONHandler(s.table, TargetPrefix, "1.1")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		ctx := context.WithValue(r.Context(), sessionEndpointKey{}, scheme+"://"+r.Host)
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}

func ssmerr(code, format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, code, format, args...)
}

func invalid(format string, args ...any) *protocol.Error {
	return ssmerr("ValidationException", format, args...)
}

func errNotFound(name string) *protocol.Error {
	return ssmerr("ParameterNotFound", "Parameter %s not found.", name)
}

func errNoVersion() *protocol.Error {
	return ssmerr("ParameterVersionNotFound", "Systems Manager can't find the specified parameter version. Verify the version or label and try again.")
}

// Tag is a Systems Manager tag.
type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

const maxVersions = 100

type version struct {
	Version        int64    `json:"version"`
	Type           string   `json:"type"`
	Value          string   `json:"value,omitempty"`  // String and StringList
	Sealed         []byte   `json:"sealed,omitempty"` // SecureString
	KeyID          string   `json:"key_id,omitempty"`
	Description    string   `json:"description,omitempty"`
	AllowedPattern string   `json:"allowed_pattern,omitempty"`
	Tier           string   `json:"tier"`
	DataType       string   `json:"data_type"`
	Modified       Time     `json:"modified"`
	User           string   `json:"user"`
	Labels         []string `json:"labels,omitempty"`
}

type paramRec struct {
	Name     string     `json:"name"`
	Tags     []Tag      `json:"tags,omitempty"`
	Versions []*version `json:"versions"` // oldest first; the last is the latest
}

func (r *paramRec) latest() *version { return r.Versions[len(r.Versions)-1] }

func (r *paramRec) view() paramView {
	v := r.latest()
	var labels []string
	for _, x := range r.Versions {
		labels = append(labels, x.Labels...)
	}
	return paramView{Name: r.Name, Type: v.Type, KeyID: v.KeyID, Tier: v.Tier, DataType: v.DataType, Labels: labels, Tags: r.Tags}
}

func (r *paramRec) find(n int64) *version {
	for _, v := range r.Versions {
		if v.Version == n {
			return v
		}
	}
	return nil
}

// byLabel is the version a label is on.
func (r *paramRec) byLabel(l string) *version {
	for _, v := range r.Versions {
		if slices.Contains(v.Labels, l) {
			return v
		}
	}
	return nil
}

// pick resolves a selector: none is the latest, a number is a version,
// anything else a label.
func (r *paramRec) pick(selector string) (*version, error) {
	switch {
	case selector == "":
		return r.latest(), nil
	default:
		var v *version
		if n, ok := parseVersion(selector); ok {
			v = r.find(n)
		} else {
			v = r.byLabel(selector)
		}
		if v == nil {
			return nil, errNoVersion()
		}
		return v, nil
	}
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func load(ctx context.Context, q querier, region, name string) (*paramRec, bool, error) {
	var data string
	err := q.QueryRowContext(ctx, `SELECT data FROM ssm_params WHERE region = ? AND name = ?`, region, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var r paramRec
	return &r, true, json.Unmarshal([]byte(data), &r)
}

// findParam finds the parameter a reference names, trying the stored name
// and, for an ARN, its slash-less form.
func findParam(ctx context.Context, q querier, region, ref string) (*paramRec, error) {
	for _, n := range nameCandidates(ref) {
		if r, ok, err := load(ctx, q, region, n); err != nil || ok {
			return r, err
		}
	}
	return nil, errNotFound(ref)
}

func save(ctx context.Context, tx *sql.Tx, region string, r *paramRec) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO ssm_params (region, name, data) VALUES (?, ?, ?)`, region, r.Name, string(data))
	return err
}

func (s *Service) tx(ctx context.Context, f func(tx *sql.Tx, c protocol.Caller) error) error {
	c := protocol.CallerFrom(ctx)
	if s.kms != nil {
		if err := s.kms.Ready(c.Account); err != nil {
			return err
		}
	}
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx, c); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Service) db(ctx context.Context) (*sql.DB, protocol.Caller, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	return db, c, err
}

// all lists the region's parameters by name.
func all(ctx context.Context, q querier, region string) ([]*paramRec, error) {
	rows, err := q.QueryContext(ctx, `SELECT data FROM ssm_params WHERE region = ? ORDER BY name`, region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*paramRec
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		r := &paramRec{}
		if err := json.Unmarshal([]byte(data), r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func sealName(c protocol.Caller, name string, ver int64) string {
	return "ssm/" + c.Account + "/" + c.Region + "/" + name + "/" + strconv.FormatInt(ver, 10)
}

func kmsErr(err error) error {
	var pe *protocol.Error
	if errors.As(err, &pe) && pe.Code == "NotFoundException" {
		return ssmerr("InvalidKeyId", "Invalid keyId: %s", pe.Message)
	}
	return err
}

func customKey(keyID string) bool { return keyID != "" && keyID != DefaultKeyID }

// protect seals a SecureString value for storage.
func (s *Service) protect(ctx context.Context, c protocol.Caller, name string, ver int64, keyID, plain string) ([]byte, error) {
	data := []byte(plain)
	if customKey(keyID) && s.kms != nil {
		blob, err := s.kms.EncryptFor(kmsContext(ctx, c, name), c.Account, c.Region, keyID, data)
		if err != nil {
			return nil, kmsErr(err)
		}
		data = blob
	}
	return s.sealer.Seal(data, sealName(c, name, ver)), nil
}

// value is what a read returns: the plain value, or for a SecureString read
// without decryption its ciphertext.
func (s *Service) value(ctx context.Context, c protocol.Caller, name string, v *version, decrypt bool) (string, error) {
	if v.Type != "SecureString" {
		return v.Value, nil
	}
	if !decrypt {
		return base64.StdEncoding.EncodeToString(v.Sealed), nil
	}
	data, err := s.sealer.Open(v.Sealed, sealName(c, name, v.Version))
	if err != nil {
		return "", err
	}
	if customKey(v.KeyID) && s.kms != nil {
		if data, err = s.kms.DecryptFor(kmsContext(ctx, c, name), c.Account, c.Region, v.KeyID, data); err != nil {
			return "", kmsErr(err)
		}
	}
	return string(data), nil
}

// Parameter is Systems Manager's Parameter shape.
type Parameter struct {
	Name             string `json:"Name"`
	Type             string `json:"Type"`
	Value            string `json:"Value"`
	Version          int64  `json:"Version"`
	Selector         string `json:"Selector,omitempty"`
	LastModifiedDate Time   `json:"LastModifiedDate"`
	ARN              string `json:"ARN"`
	DataType         string `json:"DataType"`
}

func (s *Service) parameter(ctx context.Context, c protocol.Caller, r *paramRec, v *version, selector string, decrypt bool) (*Parameter, error) {
	val, err := s.value(ctx, c, r.Name, v, decrypt)
	if err != nil {
		return nil, err
	}
	p := &Parameter{Name: r.Name, Type: v.Type, Value: val, Version: v.Version, LastModifiedDate: v.Modified,
		ARN: parameterARN(c.Region, c.Account, r.Name), DataType: v.DataType}
	if selector != "" {
		p.Selector = ":" + selector
	}
	return p, nil
}

// Tier limits on a parameter's value size.
const (
	standardMax = 4096
	advancedMax = 8192
)

type putIn struct {
	Name           string `json:"Name"`
	Description    string `json:"Description"`
	Value          string `json:"Value"`
	Type           string `json:"Type"`
	KeyId          string `json:"KeyId"`
	Overwrite      bool   `json:"Overwrite"`
	AllowedPattern string `json:"AllowedPattern"`
	Tags           []Tag  `json:"Tags"`
	Tier           string `json:"Tier"`
	Policies       string `json:"Policies"`
	DataType       string `json:"DataType"`
}

type putOut struct {
	Version int64  `json:"Version"`
	Tier    string `json:"Tier"`
}

// chooseTier settles the tier of a parameter from the request, the current
// tier and the value's size.
func chooseTier(requested, existing string, size int) (string, error) {
	switch requested {
	case "", "Standard", "Advanced", "Intelligent-Tiering":
	default:
		return "", invalid("Value '%s' at 'tier' failed to satisfy constraint: Member must satisfy enum value set: [Standard, Advanced, Intelligent-Tiering]", requested)
	}
	tier := requested
	switch {
	case tier == "" && existing != "":
		tier = existing
	case tier == "":
		tier = "Standard"
	case tier == "Intelligent-Tiering":
		tier = "Standard"
		if size > standardMax || existing == "Advanced" {
			tier = "Advanced"
		}
	}
	if existing == "Advanced" && tier == "Standard" {
		return "", invalid("This parameter uses the advanced-parameter tier. You can't downgrade a parameter from the advanced-parameter tier to the standard-parameter tier. If necessary, you can delete the advanced parameter and recreate it as a standard parameter.")
	}
	if tier == "Standard" && size > standardMax {
		return "", invalid("Standard tier parameters support a maximum parameter value of %d characters. To create a larger parameter value, upgrade the parameter to the advanced-parameter tier.", standardMax)
	}
	if size > advancedMax {
		return "", invalid("Parameter value can be at most %d characters.", advancedMax)
	}
	return tier, nil
}

func checkTags(tags []Tag) error {
	seen := map[string]bool{}
	for _, t := range tags {
		if t.Key == "" || len(t.Key) > 128 || len(t.Value) > 256 {
			return invalid("A tag key must be 1 to 128 characters and a value at most 256.")
		}
		if strings.HasPrefix(strings.ToLower(t.Key), "aws:") {
			return invalid("Tag keys starting with aws: are reserved.")
		}
		if seen[t.Key] {
			return invalid("Tag key %q is given twice.", t.Key)
		}
		seen[t.Key] = true
	}
	return nil
}

func mergeTags(have, add []Tag) ([]Tag, error) {
	if err := checkTags(add); err != nil {
		return nil, err
	}
	for _, t := range add {
		if i := slices.IndexFunc(have, func(x Tag) bool { return x.Key == t.Key }); i >= 0 {
			have[i] = t
		} else {
			have = append(have, t)
		}
	}
	if len(have) > 50 {
		return nil, ssmerr("TooManyTagsError", "A parameter can have at most 50 tags.")
	}
	return have, nil
}

func (s *Service) put(ctx context.Context, in *putIn) (*putOut, error) {
	if err := checkName(in.Name); err != nil {
		return nil, err
	}
	if in.Value == "" {
		return nil, invalid("1 validation error detected: Value '' at 'value' failed to satisfy constraint: Member must have length greater than or equal to 1")
	}
	if in.Type != "" && !slices.Contains([]string{"String", "StringList", "SecureString"}, in.Type) {
		return nil, invalid("1 validation error detected: Value '%s' at 'type' failed to satisfy constraint: Member must satisfy enum value set: [SecureString, StringList, String]", in.Type)
	}
	if len(in.Description) > 1024 {
		return nil, invalid("Description must be at most 1024 characters.")
	}
	if in.Overwrite && len(in.Tags) > 0 {
		return nil, invalid("Invalid request: tags and overwrite can't be used together. To create a parameter with tags, please remove overwrite.")
	}
	if in.KeyId != "" && in.Type != "" && in.Type != "SecureString" {
		return nil, invalid("KeyId is only for SecureString parameters.")
	}
	if err := checkTags(in.Tags); err != nil {
		return nil, err
	}
	var pattern *regexp.Regexp
	if in.AllowedPattern != "" {
		var err error
		if pattern, err = regexp.Compile(in.AllowedPattern); err != nil {
			return nil, ssmerr("InvalidAllowedPatternException", "The request doesn't meet the regular expression requirement: %v", err)
		}
		if !pattern.MatchString(in.Value) {
			return nil, ssmerr("ParameterPatternMismatchException", "Parameter value isn't valid. Parameter name: %s, allowed pattern: %s", in.Name, in.AllowedPattern)
		}
	}
	dataType := in.DataType
	if dataType == "" {
		dataType = "text"
	}
	if !slices.Contains([]string{"text", "aws:ec2:image", "aws:ssm:integration"}, dataType) {
		return nil, ssmerr("ValidationException", "The data type %q isn't valid: use text, aws:ec2:image or aws:ssm:integration.", dataType)
	}
	var out *putOut
	err := s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
		r, exists, err := load(ctx, tx, c.Region, in.Name)
		if err != nil {
			return err
		}
		if exists && !in.Overwrite {
			return ssmerr("ParameterAlreadyExists", "The parameter already exists. To overwrite this value, set the overwrite option in the request to true.")
		}
		typ := in.Type
		var prev *version
		if exists {
			prev = r.latest()
			if typ == "" {
				typ = prev.Type
			}
		} else {
			if typ == "" {
				return invalid("1 validation error detected: Value null at 'type' failed to satisfy constraint: Member must not be null")
			}
			r = &paramRec{Name: in.Name, Tags: in.Tags}
		}
		existingTier := ""
		if prev != nil {
			existingTier = prev.Tier
		}
		tier, err := chooseTier(in.Tier, existingTier, len(in.Value))
		if err != nil {
			return err
		}
		n := int64(1)
		if prev != nil {
			n = prev.Version + 1
		}
		v := &version{Version: n, Type: typ, Description: in.Description, AllowedPattern: in.AllowedPattern, Tier: tier,
			DataType: dataType, Modified: protocol.At(s.now()), User: c.Arn}
		if exists {
			// Fields an overwrite doesn't mention stay as they were.
			if in.Description == "" {
				v.Description = prev.Description
			}
			if in.AllowedPattern == "" {
				v.AllowedPattern = prev.AllowedPattern
			}
			if in.DataType == "" {
				v.DataType = prev.DataType
			}
		}
		if typ == "SecureString" {
			v.KeyID = in.KeyId
			if v.KeyID == "" && exists && prev.Type == "SecureString" {
				v.KeyID = prev.KeyID
			}
			if v.KeyID == "" {
				v.KeyID = DefaultKeyID
			}
			if customKey(v.KeyID) && s.kms != nil {
				if err := s.kms.CheckKey(ctx, c.Account, c.Region, v.KeyID); err != nil {
					return kmsErr(err)
				}
			}
			if v.Sealed, err = s.protect(ctx, c, in.Name, n, v.KeyID, in.Value); err != nil {
				return err
			}
		} else {
			v.Value = in.Value
		}
		if len(r.Versions) >= maxVersions {
			if old := r.Versions[0]; len(old.Labels) > 0 {
				return ssmerr("ParameterMaxVersionLimitExceeded", "You attempted to create a new version of %s by calling the PutParameter API with the overwrite flag. Version %d, the oldest version, can't be deleted because it has a label associated with it. Move the label to another version of the parameter, and try again.", in.Name, old.Version)
			}
			r.Versions = r.Versions[1:]
		}
		r.Versions = append(r.Versions, v)
		out = &putOut{Version: n, Tier: tier}
		return save(ctx, tx, c.Region, r)
	})
	return out, err
}

type deleteIn struct {
	Name string `json:"Name"`
}

type deleteManyIn struct {
	Names []string `json:"Names"`
}

func (s *Service) registerWrite() {
	t := s.table
	protocol.Register(t, "PutParameter", s.put)
	protocol.Register(t, "DeleteParameter", func(ctx context.Context, in *deleteIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			r, err := findParam(ctx, tx, c.Region, in.Name)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM ssm_params WHERE region = ? AND name = ?`, c.Region, r.Name)
			return err
		})
	})
	protocol.Register(t, "DeleteParameters", func(ctx context.Context, in *deleteManyIn) (*struct {
		DeletedParameters []string `json:"DeletedParameters"`
		InvalidParameters []string `json:"InvalidParameters"`
	}, error) {
		if len(in.Names) == 0 || len(in.Names) > 10 {
			return nil, invalid("Names must have 1 to 10 items.")
		}
		out := &struct {
			DeletedParameters []string `json:"DeletedParameters"`
			InvalidParameters []string `json:"InvalidParameters"`
		}{DeletedParameters: []string{}, InvalidParameters: []string{}}
		err := s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			for _, n := range in.Names {
				r, err := findParam(ctx, tx, c.Region, n)
				if err != nil {
					out.InvalidParameters = append(out.InvalidParameters, n)
					continue
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM ssm_params WHERE region = ? AND name = ?`, c.Region, r.Name); err != nil {
					return err
				}
				out.DeletedParameters = append(out.DeletedParameters, n)
			}
			return nil
		})
		return out, err
	})
}

type getIn struct {
	Name           string `json:"Name"`
	WithDecryption bool   `json:"WithDecryption"`
}

type getManyIn struct {
	Names          []string `json:"Names"`
	WithDecryption bool     `json:"WithDecryption"`
}

type byPathIn struct {
	Path             string            `json:"Path"`
	Recursive        bool              `json:"Recursive"`
	ParameterFilters []ParameterFilter `json:"ParameterFilters"`
	WithDecryption   bool              `json:"WithDecryption"`
	MaxResults       int               `json:"MaxResults"`
	NextToken        string            `json:"NextToken"`
}

// ParameterMetadata is DescribeParameters' entry.
type ParameterMetadata struct {
	Name             string `json:"Name"`
	ARN              string `json:"ARN"`
	Type             string `json:"Type"`
	KeyId            string `json:"KeyId,omitempty"`
	LastModifiedDate Time   `json:"LastModifiedDate"`
	LastModifiedUser string `json:"LastModifiedUser,omitempty"`
	Description      string `json:"Description,omitempty"`
	AllowedPattern   string `json:"AllowedPattern,omitempty"`
	Version          int64  `json:"Version"`
	Tier             string `json:"Tier"`
	DataType         string `json:"DataType"`
}

type describeIn struct {
	Filters []struct {
		Key    string   `json:"Key"`
		Values []string `json:"Values"`
	} `json:"Filters"`
	ParameterFilters []ParameterFilter `json:"ParameterFilters"`
	MaxResults       int               `json:"MaxResults"`
	NextToken        string            `json:"NextToken"`
}

// ParameterHistory is one version in GetParameterHistory.
type ParameterHistory struct {
	Name             string   `json:"Name"`
	Type             string   `json:"Type"`
	KeyId            string   `json:"KeyId,omitempty"`
	LastModifiedDate Time     `json:"LastModifiedDate"`
	LastModifiedUser string   `json:"LastModifiedUser,omitempty"`
	Description      string   `json:"Description,omitempty"`
	Value            string   `json:"Value"`
	AllowedPattern   string   `json:"AllowedPattern,omitempty"`
	Version          int64    `json:"Version"`
	Labels           []string `json:"Labels"`
	Tier             string   `json:"Tier"`
	DataType         string   `json:"DataType"`
}

func pageOf[T any](items []T, max int, token string, def, limit int) (out []T, next string, err error) {
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 || n > len(items) {
			return nil, "", ssmerr("InvalidNextToken", "The NextToken %q isn't one aws-local returned.", token)
		}
		start = n
	}
	if max == 0 {
		max = def
	}
	if max < 1 || max > limit {
		return nil, "", invalid("MaxResults must be between 1 and %d.", limit)
	}
	end := min(start+max, len(items))
	out = items[start:end]
	if out == nil {
		out = []T{}
	}
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return out, next, nil
}

func passes(r *paramRec, filters []ParameterFilter) bool {
	for _, f := range filters {
		if !matchFilter(r.view(), f) {
			return false
		}
	}
	return true
}

func checkFilters(filters []ParameterFilter) error {
	for _, f := range filters {
		if f.Key == "" || len(f.Values) == 0 {
			return invalid("A parameter filter needs a Key and Values.")
		}
		switch f.Key {
		case "Name", "Type", "KeyId", "Label", "Tier", "DataType", "Path":
		default:
			if !strings.HasPrefix(f.Key, "tag:") {
				return ssmerr("InvalidFilterKey", "The filter key %q isn't valid: use Name, Type, KeyId, Path, Label, Tier, DataType or tag:KEY.", f.Key)
			}
		}
		switch f.Option {
		case "", "Equals", "BeginsWith", "Contains", "Recursive", "OneLevel":
		default:
			return ssmerr("InvalidFilterOption", "The filter option %q isn't valid.", f.Option)
		}
	}
	return nil
}

func (s *Service) registerRead() {
	t := s.table
	protocol.Register(t, "GetParameter", func(ctx context.Context, in *getIn) (*struct {
		Parameter *Parameter `json:"Parameter"`
	}, error) {
		db, c, err := s.db(ctx)
		if err != nil {
			return nil, err
		}
		if p := s.public(in.Name, c.Region); p != nil {
			return &struct {
				Parameter *Parameter `json:"Parameter"`
			}{p}, nil
		}
		name, sel := splitSelector(in.Name)
		r, err := findParam(ctx, db, c.Region, name)
		if err != nil {
			return nil, err
		}
		v, err := r.pick(sel)
		if err != nil {
			return nil, err
		}
		p, err := s.parameter(ctx, c, r, v, sel, in.WithDecryption)
		return &struct {
			Parameter *Parameter `json:"Parameter"`
		}{p}, err
	})
	protocol.Register(t, "GetParameters", func(ctx context.Context, in *getManyIn) (*struct {
		Parameters        []*Parameter `json:"Parameters"`
		InvalidParameters []string     `json:"InvalidParameters"`
	}, error) {
		if len(in.Names) == 0 || len(in.Names) > 10 {
			return nil, invalid("Names must have 1 to 10 items.")
		}
		db, c, err := s.db(ctx)
		if err != nil {
			return nil, err
		}
		out := &struct {
			Parameters        []*Parameter `json:"Parameters"`
			InvalidParameters []string     `json:"InvalidParameters"`
		}{Parameters: []*Parameter{}, InvalidParameters: []string{}}
		for _, ref := range in.Names {
			if p := s.public(ref, c.Region); p != nil {
				out.Parameters = append(out.Parameters, p)
				continue
			}
			name, sel := splitSelector(ref)
			r, err := findParam(ctx, db, c.Region, name)
			if err != nil {
				out.InvalidParameters = append(out.InvalidParameters, ref)
				continue
			}
			v, err := r.pick(sel)
			if err != nil {
				out.InvalidParameters = append(out.InvalidParameters, ref)
				continue
			}
			p, err := s.parameter(ctx, c, r, v, sel, in.WithDecryption)
			if err != nil {
				return nil, err
			}
			out.Parameters = append(out.Parameters, p)
		}
		return out, nil
	})
	protocol.Register(t, "GetParametersByPath", func(ctx context.Context, in *byPathIn) (*struct {
		Parameters []*Parameter `json:"Parameters"`
		NextToken  string       `json:"NextToken,omitempty"`
	}, error) {
		if !strings.HasPrefix(in.Path, "/") {
			return nil, invalid("The parameter path must begin with a forward slash: %q", in.Path)
		}
		if err := checkFilters(in.ParameterFilters); err != nil {
			return nil, err
		}
		db, c, err := s.db(ctx)
		if err != nil {
			return nil, err
		}
		recs, err := all(ctx, db, c.Region)
		if err != nil {
			return nil, err
		}
		var match []*paramRec
		for _, r := range recs {
			if inPath(r.Name, in.Path, in.Recursive) && passes(r, in.ParameterFilters) {
				match = append(match, r)
			}
		}
		items, next, err := pageOf(match, in.MaxResults, in.NextToken, 10, 10)
		if err != nil {
			return nil, err
		}
		out := &struct {
			Parameters []*Parameter `json:"Parameters"`
			NextToken  string       `json:"NextToken,omitempty"`
		}{Parameters: []*Parameter{}, NextToken: next}
		for _, r := range items {
			p, err := s.parameter(ctx, c, r, r.latest(), "", in.WithDecryption)
			if err != nil {
				return nil, err
			}
			out.Parameters = append(out.Parameters, p)
		}
		return out, nil
	})
	protocol.Register(t, "DescribeParameters", func(ctx context.Context, in *describeIn) (*struct {
		Parameters []ParameterMetadata `json:"Parameters"`
		NextToken  string              `json:"NextToken,omitempty"`
	}, error) {
		filters := slices.Clone(in.ParameterFilters)
		for _, f := range in.Filters {
			if !slices.Contains([]string{"Name", "Type", "KeyId"}, f.Key) {
				return nil, ssmerr("InvalidFilterKey", "The filter key %q isn't valid: use Name, Type or KeyId.", f.Key)
			}
			filters = append(filters, ParameterFilter{Key: f.Key, Option: "Equals", Values: f.Values})
		}
		if err := checkFilters(filters); err != nil {
			return nil, err
		}
		db, c, err := s.db(ctx)
		if err != nil {
			return nil, err
		}
		recs, err := all(ctx, db, c.Region)
		if err != nil {
			return nil, err
		}
		var match []*paramRec
		for _, r := range recs {
			if passes(r, filters) {
				match = append(match, r)
			}
		}
		items, next, err := pageOf(match, in.MaxResults, in.NextToken, 10, 50)
		if err != nil {
			return nil, err
		}
		out := &struct {
			Parameters []ParameterMetadata `json:"Parameters"`
			NextToken  string              `json:"NextToken,omitempty"`
		}{Parameters: []ParameterMetadata{}, NextToken: next}
		for _, r := range items {
			v := r.latest()
			out.Parameters = append(out.Parameters, ParameterMetadata{Name: r.Name, ARN: parameterARN(c.Region, c.Account, r.Name), Type: v.Type,
				KeyId: v.KeyID, LastModifiedDate: v.Modified, LastModifiedUser: v.User, Description: v.Description,
				AllowedPattern: v.AllowedPattern, Version: v.Version, Tier: v.Tier, DataType: v.DataType})
		}
		return out, nil
	})
	protocol.Register(t, "GetParameterHistory", func(ctx context.Context, in *struct {
		Name           string `json:"Name"`
		WithDecryption bool   `json:"WithDecryption"`
		MaxResults     int    `json:"MaxResults"`
		NextToken      string `json:"NextToken"`
	}) (*struct {
		Parameters []ParameterHistory `json:"Parameters"`
		NextToken  string             `json:"NextToken,omitempty"`
	}, error) {
		db, c, err := s.db(ctx)
		if err != nil {
			return nil, err
		}
		r, err := findParam(ctx, db, c.Region, in.Name)
		if err != nil {
			return nil, err
		}
		items, next, err := pageOf(r.Versions, in.MaxResults, in.NextToken, 50, 50)
		if err != nil {
			return nil, err
		}
		out := &struct {
			Parameters []ParameterHistory `json:"Parameters"`
			NextToken  string             `json:"NextToken,omitempty"`
		}{Parameters: []ParameterHistory{}, NextToken: next}
		for _, v := range items {
			val, err := s.value(ctx, c, r.Name, v, in.WithDecryption)
			if err != nil {
				return nil, err
			}
			labels := v.Labels
			if labels == nil {
				labels = []string{}
			}
			out.Parameters = append(out.Parameters, ParameterHistory{Name: r.Name, Type: v.Type, KeyId: v.KeyID, LastModifiedDate: v.Modified,
				LastModifiedUser: v.User, Description: v.Description, Value: val, AllowedPattern: v.AllowedPattern, Version: v.Version,
				Labels: labels, Tier: v.Tier, DataType: v.DataType})
		}
		return out, nil
	})
}

const maxLabels = 10

type labelIn struct {
	Name             string   `json:"Name"`
	ParameterVersion *int64   `json:"ParameterVersion"`
	Labels           []string `json:"Labels"`
}

// resourceName reads the parameter a tagging call names; only parameters are
// emulated.
func resourceName(c protocol.Caller, rtype, id string) (string, error) {
	if rtype != "Parameter" {
		return "", ssmerr("InvalidResourceType", "ResourceType %q does not support tagging in aws-local.", rtype)
	}
	if id == "" {
		return "", ssmerr("InvalidResourceId", "The resource ID isn't valid. Verify that you entered the correct ID and try again.")
	}
	return id, nil
}

// withParam runs f on a tagged parameter in a transaction.
func (s *Service) withParam(ctx context.Context, rtype, id string, f func(r *paramRec) error) error {
	return s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
		ref, err := resourceName(c, rtype, id)
		if err != nil {
			return err
		}
		r, err := findParam(ctx, tx, c.Region, ref)
		if err != nil {
			return ssmerr("InvalidResourceId", "The resource ID isn't valid. Verify that you entered the correct ID and try again.")
		}
		if err := f(r); err != nil {
			return err
		}
		return save(ctx, tx, c.Region, r)
	})
}

func (s *Service) registerLabelsAndTags() {
	t := s.table
	protocol.Register(t, "LabelParameterVersion", func(ctx context.Context, in *labelIn) (*struct {
		InvalidLabels    []string `json:"InvalidLabels"`
		ParameterVersion int64    `json:"ParameterVersion"`
	}, error) {
		if len(in.Labels) == 0 || len(in.Labels) > maxLabels {
			return nil, invalid("Labels must have 1 to %d items.", maxLabels)
		}
		out := &struct {
			InvalidLabels    []string `json:"InvalidLabels"`
			ParameterVersion int64    `json:"ParameterVersion"`
		}{InvalidLabels: []string{}}
		err := s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			r, err := findParam(ctx, tx, c.Region, in.Name)
			if err != nil {
				return err
			}
			v := r.latest()
			if in.ParameterVersion != nil {
				if v = r.find(*in.ParameterVersion); v == nil {
					return errNoVersion()
				}
			}
			var good []string
			for _, l := range in.Labels {
				if validLabel(l) {
					good = append(good, l)
				} else {
					out.InvalidLabels = append(out.InvalidLabels, l)
				}
			}
			if len(out.InvalidLabels) > 0 {
				return nil
			}
			// A label sits on one version of a parameter: it moves here.
			have := slices.Clone(v.Labels)
			for _, l := range good {
				if !slices.Contains(have, l) {
					have = append(have, l)
				}
			}
			if len(have) > maxLabels {
				return ssmerr("ParameterVersionLabelLimitExceeded", "A parameter version can have at most %d labels.", maxLabels)
			}
			for _, other := range r.Versions {
				other.Labels = slices.DeleteFunc(other.Labels, func(l string) bool { return slices.Contains(good, l) })
			}
			v.Labels = have
			out.ParameterVersion = v.Version
			return save(ctx, tx, c.Region, r)
		})
		return out, err
	})
	protocol.Register(t, "UnlabelParameterVersion", func(ctx context.Context, in *labelIn) (*struct {
		RemovedLabels []string `json:"RemovedLabels"`
		InvalidLabels []string `json:"InvalidLabels"`
	}, error) {
		if in.ParameterVersion == nil || len(in.Labels) == 0 {
			return nil, invalid("ParameterVersion and Labels are required.")
		}
		out := &struct {
			RemovedLabels []string `json:"RemovedLabels"`
			InvalidLabels []string `json:"InvalidLabels"`
		}{RemovedLabels: []string{}, InvalidLabels: []string{}}
		err := s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			r, err := findParam(ctx, tx, c.Region, in.Name)
			if err != nil {
				return err
			}
			v := r.find(*in.ParameterVersion)
			if v == nil {
				return errNoVersion()
			}
			for _, l := range in.Labels {
				if slices.Contains(v.Labels, l) {
					out.RemovedLabels = append(out.RemovedLabels, l)
				} else {
					out.InvalidLabels = append(out.InvalidLabels, l)
				}
			}
			v.Labels = slices.DeleteFunc(v.Labels, func(l string) bool { return slices.Contains(out.RemovedLabels, l) })
			return save(ctx, tx, c.Region, r)
		})
		return out, err
	})
	protocol.Register(t, "AddTagsToResource", func(ctx context.Context, in *struct {
		ResourceType string `json:"ResourceType"`
		ResourceId   string `json:"ResourceId"`
		Tags         []Tag  `json:"Tags"`
	}) (*struct{}, error) {
		return nil, s.changeResourceTags(ctx, in.ResourceType, in.ResourceId, func(tags []Tag) ([]Tag, error) {
			return mergeTags(tags, in.Tags)
		})
	})
	protocol.Register(t, "RemoveTagsFromResource", func(ctx context.Context, in *struct {
		ResourceType string   `json:"ResourceType"`
		ResourceId   string   `json:"ResourceId"`
		TagKeys      []string `json:"TagKeys"`
	}) (*struct{}, error) {
		return nil, s.changeResourceTags(ctx, in.ResourceType, in.ResourceId, func(tags []Tag) ([]Tag, error) {
			return slices.DeleteFunc(tags, func(t Tag) bool { return slices.Contains(in.TagKeys, t.Key) }), nil
		})
	})
	protocol.Register(t, "ListTagsForResource", func(ctx context.Context, in *struct {
		ResourceType string `json:"ResourceType"`
		ResourceId   string `json:"ResourceId"`
	}) (*struct {
		TagList []Tag `json:"TagList"`
	}, error) {
		out := &struct {
			TagList []Tag `json:"TagList"`
		}{TagList: []Tag{}}
		tags, err := s.resourceTags(ctx, in.ResourceType, in.ResourceId)
		if err != nil {
			return nil, err
		}
		out.TagList = append(out.TagList, tags...)
		sort.Slice(out.TagList, func(i, j int) bool { return out.TagList[i].Key < out.TagList[j].Key })
		return out, nil
	})
}

func kmsContext(ctx context.Context, caller protocol.Caller, name string) context.Context {
	arn := awslocal.MakeARN("ssm", caller.Region, caller.Account, "parameter/"+strings.TrimPrefix(name, "/"))
	return awslocal.WithForwardedCall(ctx, awslocal.ForwardedCall{Service: "ssm", SourceARN: arn,
		EncryptionContext: map[string]string{"PARAMETER_ARN": arn}})
}
