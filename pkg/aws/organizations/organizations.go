// Package organizations implements the global organization hierarchy.
package organizations

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/local"
)

const TargetPrefix = "AWSOrganizationsV20161128"

type Service struct {
	db               *sql.DB
	stateDir         string
	mu               sync.Mutex
	now              func() time.Time
	table            *protocol.Table
	ProvisionAccount func(ctx context.Context, account, role, management string) error
}

func Open(stateDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	db, err := local.OpenDB(awslocal.GlobalDir(stateDir))
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, "organizations", []string{
		`CREATE TABLE organization_state (id INTEGER PRIMARY KEY CHECK (id=1), document TEXT NOT NULL)`,
		`INSERT INTO organization_state VALUES (1, '{}')`,
		`CREATE TABLE alternate_contacts (account TEXT NOT NULL, type TEXT NOT NULL, email TEXT NOT NULL, name TEXT NOT NULL, phone TEXT NOT NULL, title TEXT NOT NULL, PRIMARY KEY (account,type))`,
	}); err != nil {
		db.Close()
		return nil, err
	}
	s := &Service{db: db, stateDir: stateDir, now: now, table: protocol.NewTable("organizations")}
	s.registerHierarchy()
	s.registerAccounts()
	s.registerPolicies()
	s.registerAdministration()
	return s, nil
}

func (s *Service) Table() *protocol.Table { return s.table }
func (s *Service) Close() error           { return s.db.Close() }
func (s *Service) Handler() http.Handler  { return protocol.JSONHandler(s.table, TargetPrefix, "1.1") }

type object = map[string]any

type Tag struct{ Key, Value string }

type input struct {
	FeatureSet             string `json:",omitempty"`
	Name                   string `json:",omitempty"`
	Email                  string `json:",omitempty"`
	AccountName            string `json:",omitempty"`
	RoleName               string `json:",omitempty"`
	IamUserAccessToBilling string `json:",omitempty"`

	AccountId            string `json:",omitempty"`
	ParentId             string `json:",omitempty"`
	SourceParentId       string `json:",omitempty"`
	DestinationParentId  string `json:",omitempty"`
	OrganizationalUnitId string `json:",omitempty"`
	RootId               string `json:",omitempty"`

	PolicyId    string `json:",omitempty"`
	TargetId    string `json:",omitempty"`
	ResourceId  string `json:",omitempty"`
	Type        string `json:",omitempty"`
	PolicyType  string `json:",omitempty"`
	Content     string `json:",omitempty"`
	Description *string

	CreateAccountRequestId string `json:",omitempty"`
	HandshakeId            string `json:",omitempty"`
	ActionType             string `json:",omitempty"`
	ServicePrincipal       string `json:",omitempty"`
	ChildType              string `json:",omitempty"`
	ChildId                string `json:",omitempty"`
	Target                 struct{ Id, Type string }
	Tags                   []Tag
	TagKeys                []string
	States                 []string
	Filter                 json.RawMessage
	MaxResults             int
	NextToken              string
}

type entity struct {
	Id, Arn, Name string
}

type account struct {
	entity
	Email, Status, State, JoinedMethod string
	JoinedTimestamp                    float64
}

type organization struct {
	Id, Arn, FeatureSet, MasterAccountId, MasterAccountArn, MasterAccountEmail string
	AvailablePolicyTypes                                                       []policyType
}

type accountRequest struct {
	Id, AccountName, State string
	AccountId              string `json:",omitempty"`
	RequestedTimestamp     float64
	CompletedTimestamp     float64 `json:",omitempty"`
	FailureReason          string  `json:",omitempty"`
}

type handshake struct {
	Id, Arn, Action, State                  string
	Parties                                 []object
	Resources                               []object
	RequestedTimestamp, ExpirationTimestamp float64
}

type state struct {
	TagPolicyUpdated float64
	Organization     *organization
	Root             entity
	Accounts         map[string]*account
	Units            map[string]entity
	Parents          map[string]string
	Policies         map[string]*orgPolicy
	Attachments      map[string]map[string]bool
	Enabled          map[string]bool
	Tags             map[string]map[string]string
	Requests         map[string]*accountRequest
	RequestRoles     map[string]string
	Handshakes       map[string]*handshake
	Services         map[string]float64
	Delegates        map[string]map[string]float64
	Sequence         uint64
}

func (s *Service) read(ctx context.Context) (*state, error) {
	var document string
	if err := s.db.QueryRowContext(ctx, "SELECT document FROM organization_state WHERE id=1").Scan(&document); err != nil {
		return nil, err
	}
	var st state
	return &st, json.Unmarshal([]byte(document), &st)
}

func (s *Service) write(ctx context.Context, st *state) error {
	document, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "UPDATE organization_state SET document=? WHERE id=1", document)
	return err
}

type access int

const (
	public access = iota
	member
	manager
	invitee
)

func (s *Service) operation(name string, scope access, change bool, run func(context.Context, *state, *input) (object, error)) {
	protocol.Register(s.table, name, func(ctx context.Context, in *input) (*object, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		st, err := s.read(ctx)
		if err != nil {
			return nil, err
		}
		caller := protocol.CallerFrom(ctx).Account
		if scope != public {
			if st.Organization == nil {
				return nil, failure("AWSOrganizationsNotInUseException", "Your account is not a member of an organization.")
			}
			if scope == manager && caller != st.Organization.MasterAccountId ||
				scope == member && st.Accounts[caller] == nil {
				return nil, failure("AccessDeniedException", "You don't have permissions to access this resource.")
			}
		}
		out, err := run(ctx, st, in)
		if err == nil && change {
			switch name {
			case "AttachPolicy", "DetachPolicy", "UpdatePolicy":
				if p := st.Policies[in.PolicyId]; p != nil && p.PolicySummary.Type == tagPolicy {
					st.TagPolicyUpdated = epoch(s.now())
				}
			case "MoveAccount", "DisablePolicyType", "EnablePolicyType":
				st.TagPolicyUpdated = epoch(s.now())
			}
			err = s.write(ctx, st)
		}
		return &out, err
	})
}

func failure(code, message string) error {
	return protocol.Errorf(http.StatusBadRequest, code, "%s", message)
}

func invalid() error {
	return failure("InvalidInputException", "You specified an invalid value.")
}

func missing(kind string) error {
	return failure(kind+"NotFoundException", "The specified "+kind+" doesn't exist.")
}

func epoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func keys[V any](m map[string]V) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func page[T any](in *input, field string, items []T) (object, error) {
	start := 0
	if in.NextToken != "" {
		var err error
		start, err = strconv.Atoi(in.NextToken)
		if err != nil || start < 0 || start > len(items) {
			return nil, failure("InvalidPaginationTokenException", "The pagination token is invalid.")
		}
	}
	limit := in.MaxResults
	if limit == 0 {
		limit = 20
	}
	if limit < 0 {
		return nil, invalid()
	}
	end := min(start+min(limit, 20), len(items))
	out := object{field: items[start:end]}
	if end < len(items) {
		out["NextToken"] = strconv.Itoa(end)
	}
	return out, nil
}
