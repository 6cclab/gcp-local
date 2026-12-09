package cloudformation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// A stack set is a template deployed as one stack per account and region (a
// stack instance). The stack set lives in the administrator account and
// region that created it. Each instance is a stack in its own account and
// region that deploys as that account's root, whatever the permission model,
// because aws-local has no execution or service-linked roles to assume.
// Operations run on the worker, one after another, so a test can drain them.

type autoDeployment struct {
	Enabled                      bool
	RetainStacksOnAccountRemoval bool
	DependsOn                    []string `json:",omitempty"`
}

type managedExecution struct{ Active bool }

type deploymentTargets struct {
	Accounts              []string `json:",omitempty"`
	AccountsUrl           string   `json:",omitempty"`
	OrganizationalUnitIds []string `json:",omitempty"`
	AccountFilterType     string   `json:",omitempty"`
}

type operationPreferences struct {
	RegionConcurrencyType      string   `json:",omitempty"`
	RegionOrder                []string `json:",omitempty"`
	FailureToleranceCount      int      `json:",omitempty"`
	FailureTolerancePercentage int      `json:",omitempty"`
	MaxConcurrentCount         int      `json:",omitempty"`
	MaxConcurrentPercentage    int      `json:",omitempty"`
	ConcurrencyMode            string   `json:",omitempty"`
}

type stackInstanceStatus struct{ DetailedStatus string }

type stackInstanceRec struct {
	Account, Region, StackId string
	Overrides                []parameter
	DetailedStatus           string
	StatusReason             string
	LastOperationId          string
	Version                  int
	// OrganizationalUnitId is the unit the instance was deployed through,
	// for the instances of a service-managed stack set made from units.
	OrganizationalUnitId string `json:",omitempty"`
	DriftStatus          string `json:",omitempty"`
	LastDriftCheck       *time.Time
}

type operationTarget struct {
	Account, Region string
	Status          string
	StatusReason    string
}

type operationRec struct {
	OperationId, Action, Status, StatusReason string
	RetainStacks                              bool
	Preferences                               *operationPreferences
	Targets                                   *deploymentTargets
	Results                                   []operationTarget
	Created                                   time.Time
	Ended                                     *time.Time
	AdministrationRoleARN, ExecutionRoleName  string
	Stop                                      bool
	// Drift is the outcome of a DETECT_DRIFT operation.
	Drift *driftDetails `json:",omitempty"`
}

type stackSetRecord struct {
	StackSetName, StackSetId, Description, Status string
	TemplateBody                                  string
	Parameters                                    []parameter
	Capabilities                                  []string
	Tags                                          []tag
	PermissionModel                               string
	AdministrationRoleARN, ExecutionRoleName      string
	AutoDeployment                                *autoDeployment
	ManagedExecution                              *managedExecution
	Token                                         string
	Version                                       int
	Instances                                     []*stackInstanceRec
	Operations                                    []*operationRec
	// Groups are the organizational units instances were created for, which
	// auto-deployment keeps in step with the units' accounts.
	Groups []targetGroup `json:",omitempty"`
	// Drift is the outcome of the last drift detection.
	Drift *driftDetails `json:",omitempty"`
}

func (r *stackSetRecord) arn(c protocol.Caller) string {
	return fmt.Sprintf("arn:aws:cloudformation:%s:%s:stackset/%s", c.Region, c.Account, r.StackSetId)
}

func (r *stackSetRecord) instance(account, region string) *stackInstanceRec {
	for _, i := range r.Instances {
		if i.Account == account && i.Region == region {
			return i
		}
	}
	return nil
}

// units are the organizational units the stack set has instances for.
func (r *stackSetRecord) units() []string {
	var out []string
	for _, i := range r.Instances {
		if i.OrganizationalUnitId != "" && !slices.Contains(out, i.OrganizationalUnitId) {
			out = append(out, i.OrganizationalUnitId)
		}
	}
	return out
}

func (r *stackSetRecord) operation(id string) *operationRec {
	for _, o := range r.Operations {
		if o.OperationId == id {
			return o
		}
	}
	return nil
}

func (r *stackSetRecord) running() *operationRec {
	for _, o := range r.Operations {
		if o.Status == "RUNNING" {
			return o
		}
	}
	return nil
}

func (r *stackSetRecord) params(overrides []parameter) []parameter {
	out := slices.Clone(r.Parameters)
	for _, o := range overrides {
		i := slices.IndexFunc(out, func(p parameter) bool { return p.ParameterKey == o.ParameterKey })
		if i >= 0 {
			out[i] = o
		} else {
			out = append(out, o)
		}
	}
	return out
}

func (s *Service) loadSets(c protocol.Caller) ([]*stackSetRecord, error) {
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT data FROM cfn_stacksets WHERE region=? ORDER BY rowid`, c.Region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*stackSetRecord
	for rows.Next() {
		var data []byte
		var r stackSetRecord
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

func (s *Service) saveSet(c protocol.Caller, r *stackSetRecord) error {
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO cfn_stacksets(region,id,data) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, c.Region, r.StackSetId, data)
	return err
}

// findSet looks a stack set up by name (active sets) or by ID.
func (s *Service) findSet(c protocol.Caller, name string) (*stackSetRecord, error) {
	sets, err := s.loadSets(c)
	if err != nil {
		return nil, err
	}
	for _, r := range sets {
		if r.StackSetId == name || r.StackSetName == name && r.Status == "ACTIVE" {
			return r, nil
		}
	}
	return nil, protocol.NotFound("StackSetNotFoundException", "StackSet [%s] not found", name)
}

// withSet changes a stack set under the service lock.
func (s *Service) withSet(c protocol.Caller, id string, change func(*stackSetRecord)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(c, id)
	if err != nil {
		return
	}
	change(r)
	_ = s.saveSet(c, r)
}

func (s *Service) activeSet(c protocol.Caller, name string) (*stackSetRecord, error) {
	r, err := s.findSet(c, name)
	if err != nil {
		return nil, err
	}
	if r.Status != "ACTIVE" {
		return nil, protocol.NotFound("StackSetNotFoundException", "StackSet [%s] not found", name)
	}
	return r, nil
}

type stackSetInput struct {
	StackSetName, Description, TemplateBody, TemplateURL string
	StackId                                              string
	UsePreviousTemplate                                  bool
	Parameters                                           []parameter
	Capabilities                                         []string
	Tags                                                 []tag
	AdministrationRoleARN, ExecutionRoleName             string
	PermissionModel, CallAs, ClientRequestToken          string
	OperationId                                          string
	AutoDeployment                                       *autoDeployment
	ManagedExecution                                     *managedExecution
	OperationPreferences                                 *operationPreferences
	DeploymentTargets                                    *deploymentTargets
	Accounts, Regions                                    []string
	// StackIds, StackIdsUrl and OrganizationalUnitIds name the stacks
	// ImportStacksToStackSet adopts.
	StackIds              []string
	StackIdsUrl           string
	OrganizationalUnitIds []string
}

type stackSetID struct{ StackSetId string }
type operationID struct{ OperationId string }

func (s *Service) createStackSet(ctx context.Context, in *stackSetInput) (*stackSetID, error) {
	c := protocol.CallerFrom(ctx)
	if !stackSetName.MatchString(in.StackSetName) {
		return nil, invalid("1 validation error detected: Value '%s' at 'stackSetName' failed to satisfy constraint: Member must satisfy regular expression pattern: [a-zA-Z][-a-zA-Z0-9]*", in.StackSetName)
	}
	if in.StackId != "" {
		return nil, invalid("aws-local doesn't create a stack set from an existing stack. Pass a template instead.")
	}
	model := in.PermissionModel
	if model == "" {
		model = "SELF_MANAGED"
	}
	switch {
	case model != "SELF_MANAGED" && model != "SERVICE_MANAGED":
		return nil, invalid("PermissionModel must be SELF_MANAGED or SERVICE_MANAGED")
	case model == "SELF_MANAGED" && in.AutoDeployment != nil:
		return nil, invalid("AutoDeployment can only be set when PermissionModel is SERVICE_MANAGED")
	case model == "SERVICE_MANAGED" && (in.AdministrationRoleARN != "" || in.ExecutionRoleName != ""):
		return nil, invalid("AdministrationRoleARN and ExecutionRoleName can only be set when PermissionModel is SELF_MANAGED")
	}
	if err := s.authorizeCallAs(ctx, model, in.CallAs); err != nil {
		return nil, err
	}
	p, err := s.parse(ctx, in.TemplateBody, in.TemplateURL, nil, in.StackSetName)
	if err != nil {
		return nil, err
	}
	if err := checkCapabilities(p.Template, in.Capabilities); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sets, err := s.loadSets(c)
	if err != nil {
		return nil, err
	}
	for _, existing := range sets {
		if existing.StackSetName == in.StackSetName && existing.Status == "ACTIVE" {
			if in.ClientRequestToken != "" && existing.Token == in.ClientRequestToken {
				return &stackSetID{existing.StackSetId}, nil
			}
			return nil, protocol.Conflict("NameAlreadyExistsException", "StackSet [%s] already exists", in.StackSetName)
		}
	}
	r := &stackSetRecord{
		StackSetName: in.StackSetName, StackSetId: in.StackSetName + ":" + s.uuid(), Description: in.Description, Status: "ACTIVE",
		TemplateBody: p.Body, Parameters: in.Parameters, Capabilities: in.Capabilities, Tags: in.Tags, PermissionModel: model,
		AdministrationRoleARN: in.AdministrationRoleARN, ExecutionRoleName: in.ExecutionRoleName, AutoDeployment: in.AutoDeployment,
		ManagedExecution: in.ManagedExecution, Token: in.ClientRequestToken, Version: 1,
	}
	if model == "SELF_MANAGED" && r.ExecutionRoleName == "" {
		r.ExecutionRoleName = "AWSCloudFormationStackSetExecutionRole"
	}
	return &stackSetID{r.StackSetId}, s.saveSet(c, r)
}

var stackSetName = regexp.MustCompile(`^[A-Za-z][-A-Za-z0-9]{0,127}$`)
var accountID = regexp.MustCompile(`^[0-9]{12}$`)

type stackSetView struct {
	StackSetName          string
	StackSetId            string
	Description           string `json:",omitempty"`
	Status                string
	TemplateBody          string
	Parameters            []parameter `json:",omitempty"`
	Capabilities          []string    `json:",omitempty"`
	Tags                  []tag       `json:",omitempty"`
	StackSetARN           string
	AdministrationRoleARN string `json:",omitempty"`
	ExecutionRoleName     string `json:",omitempty"`
	PermissionModel       string
	AutoDeployment        *autoDeployment   `json:",omitempty"`
	ManagedExecution      *managedExecution `json:",omitempty"`
	OrganizationalUnitIds []string          `json:",omitempty"`

	StackSetDriftDetectionDetails *driftView
}

type stackSetResult struct{ StackSet stackSetView }

func (s *Service) describeStackSet(ctx context.Context, in *stackSetInput) (*stackSetResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(c, in.StackSetName)
	if err != nil {
		return nil, err
	}
	return &stackSetResult{stackSetView{
		StackSetName: r.StackSetName, StackSetId: r.StackSetId, Description: r.Description, Status: r.Status, TemplateBody: r.TemplateBody,
		Parameters: r.Parameters, Capabilities: r.Capabilities, Tags: r.Tags, StackSetARN: r.arn(c), AdministrationRoleARN: r.AdministrationRoleARN,
		ExecutionRoleName: r.ExecutionRoleName, PermissionModel: r.PermissionModel, AutoDeployment: r.AutoDeployment, ManagedExecution: r.ManagedExecution,
		OrganizationalUnitIds: r.units(), StackSetDriftDetectionDetails: r.Drift.view(),
	}}, nil
}

type listInputPaged struct {
	StackSetName, NextToken, Status, CallAs, OperationId string
	MaxResults                                           int
	Filters                                              []listFilter
	StackInstanceAccount, StackInstanceRegion            string
}

type listFilter struct {
	Name   string
	Values string
}

// page returns one page of items and the token for the next, which is the
// index of its first item.
func page[T any](items []T, token string, max int) ([]T, string, error) {
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 || n > len(items) {
			return nil, "", invalid("Invalid NextToken")
		}
		start = n
	}
	if max <= 0 || max > 100 {
		max = 100
	}
	end := min(start+max, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return items[start:end], next, nil
}

type stackSetSummary struct {
	StackSetName, StackSetId string
	Description              string `json:",omitempty"`
	Status                   string
	AutoDeployment           *autoDeployment `json:",omitempty"`
	PermissionModel          string
	ManagedExecution         *managedExecution `json:",omitempty"`
}

type stackSetsResult struct {
	Summaries []stackSetSummary
	NextToken string `json:",omitempty"`
}

func (s *Service) listStackSets(ctx context.Context, in *listInputPaged) (*stackSetsResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sets, err := s.loadSets(protocol.CallerFrom(ctx))
	if err != nil {
		return nil, err
	}
	status := in.Status
	if status == "" {
		status = "ACTIVE"
	}
	var all []stackSetSummary
	for _, r := range slices.Backward(sets) {
		if r.Status == status {
			all = append(all, stackSetSummary{r.StackSetName, r.StackSetId, r.Description, r.Status, r.AutoDeployment, r.PermissionModel, r.ManagedExecution})
		}
	}
	items, next, err := page(all, in.NextToken, in.MaxResults)
	return &stackSetsResult{items, next}, err
}

func (s *Service) deleteStackSet(ctx context.Context, in *stackSetInput) (*emptyResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(c, in.StackSetName)
	if err != nil || r.Status != "ACTIVE" {
		return nil, nil
	}
	if op := r.running(); op != nil {
		return nil, protocol.Conflict("OperationInProgressException", "Another Operation on StackSet %s is in progress: %s", r.StackSetId, op.OperationId)
	}
	if len(r.Instances) > 0 {
		return nil, protocol.Conflict("StackSetNotEmptyException", "StackSet [%s] must not contain stack instances. Delete them first.", r.StackSetName)
	}
	r.Status = "DELETED"
	return nil, s.saveSet(c, r)
}

func (s *Service) updateStackSet(ctx context.Context, in *stackSetInput) (*operationID, error) {
	c := protocol.CallerFrom(ctx)
	var template *parsed
	body := in.TemplateBody
	if in.TemplateBody != "" || in.TemplateURL != "" {
		p, err := s.parse(ctx, in.TemplateBody, in.TemplateURL, nil, in.StackSetName)
		if err != nil {
			return nil, err
		}
		template = &p
		body = p.Body
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.activeSet(c, in.StackSetName)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeCallAs(ctx, r.PermissionModel, in.CallAs); err != nil {
		return nil, err
	}
	targets, _, err := s.instanceTargets(ctx, in, r, true, "UPDATE")
	if err != nil {
		return nil, err
	}
	changed := false
	if template != nil && body != r.TemplateBody {
		r.TemplateBody, changed = body, true
	}
	capabilities := r.Capabilities
	if in.Capabilities != nil {
		capabilities = in.Capabilities
	}
	if template != nil {
		if err := checkCapabilities(template.Template, capabilities); err != nil {
			return nil, err
		}
	}
	if in.Capabilities != nil && !slices.Equal(in.Capabilities, r.Capabilities) {
		r.Capabilities, changed = in.Capabilities, true
	}
	if in.Parameters != nil && !slices.Equal(in.Parameters, r.Parameters) {
		r.Parameters, changed = in.Parameters, true
	}
	if in.Tags != nil && !slices.Equal(in.Tags, r.Tags) {
		r.Tags, changed = in.Tags, true
	}
	if in.Description != "" {
		r.Description = in.Description
	}
	if in.AdministrationRoleARN != "" {
		r.AdministrationRoleARN = in.AdministrationRoleARN
	}
	if in.ExecutionRoleName != "" {
		r.ExecutionRoleName = in.ExecutionRoleName
	}
	if in.AutoDeployment != nil {
		r.AutoDeployment = in.AutoDeployment
	}
	if in.ManagedExecution != nil {
		r.ManagedExecution = in.ManagedExecution
	}
	if changed {
		r.Version++
	}
	return s.startOperation(c, r, "UPDATE", targets, in, false, func(set stackSetRecord, key instanceKey, _ string) (string, error) {
		return s.instanceUpdate(c, set, key)
	})
}

type instanceKey struct{ Account, Region string }

// instanceTargets lists the stack instances an operation covers, region by
// region as AWS deploys them. For an update with none named it is every
// instance of the stack set. A service-managed stack set can name
// organizational units: a create resolves them to the accounts they hold now,
// and an update or delete picks the instances made through them.
func (s *Service) instanceTargets(ctx context.Context, in *stackSetInput, r *stackSetRecord, all bool, action string) ([]instanceKey, targetPlan, error) {
	var plan targetPlan
	accounts := slices.Clone(in.Accounts)
	var units []string
	filter := ""
	if t := in.DeploymentTargets; t != nil {
		accounts = append(accounts, t.Accounts...)
		units, filter = t.OrganizationalUnitIds, t.AccountFilterType
		if len(units) > 0 || t.AccountsUrl != "" {
			if r.PermissionModel != "SERVICE_MANAGED" {
				return nil, plan, invalid("DeploymentTargets.OrganizationalUnitIds and AccountsUrl can only be used when PermissionModel is SERVICE_MANAGED")
			}
		}
		if t.AccountsUrl != "" {
			listed, err := s.listedAccounts(ctx, t.AccountsUrl)
			if err != nil {
				return nil, plan, err
			}
			accounts = append(accounts, listed...)
		}
	}
	for _, a := range accounts {
		if !accountID.MatchString(a) {
			return nil, plan, invalid("Account %s isn't a 12 digit account ID", a)
		}
	}
	regions := in.Regions
	if prefs := in.OperationPreferences; prefs != nil && len(prefs.RegionOrder) > 0 {
		ordered := slices.Clone(prefs.RegionOrder)
		for _, region := range regions {
			if !slices.Contains(ordered, region) {
				return nil, plan, invalid("OperationPreferences.RegionOrder must contain every region of the operation")
			}
		}
		regions = slices.DeleteFunc(ordered, func(region string) bool { return !slices.Contains(regions, region) })
	}
	if len(units) > 0 {
		var members map[string]string
		if action == "CREATE" {
			var err error
			if members, err = s.accountsInUnits(ctx, units); err != nil {
				return nil, plan, err
			}
		} else {
			members = map[string]string{}
			for _, i := range r.Instances {
				if slices.Contains(units, i.OrganizationalUnitId) {
					members[i.Account] = i.OrganizationalUnitId
				}
			}
		}
		chosen, err := filterAccounts(sortedKeys(members), filter, accounts)
		if err != nil {
			return nil, plan, err
		}
		if len(chosen) == 0 {
			return nil, plan, invalid("The organizational units and account filter select no accounts")
		}
		accounts = chosen
		plan.units = members
		if action == "CREATE" {
			plan.group = &targetGroup{OrganizationalUnitIds: units, AccountFilterType: filter, Accounts: slices.Clone(in.DeploymentTargets.Accounts), Regions: slices.Clone(regions)}
		}
	}
	if len(accounts) == 0 && len(regions) == 0 && all {
		var keys []instanceKey
		for _, i := range r.Instances {
			keys = append(keys, instanceKey{i.Account, i.Region})
		}
		return keys, plan, nil
	}
	if len(accounts) == 0 || len(regions) == 0 {
		return nil, plan, invalid("Specify both Accounts (or DeploymentTargets) and Regions")
	}
	var keys []instanceKey
	for _, region := range regions {
		for _, account := range accounts {
			if !slices.Contains(keys, instanceKey{account, region}) {
				keys = append(keys, instanceKey{account, region})
			}
		}
	}
	return keys, plan, nil
}

func (s *Service) createStackInstances(ctx context.Context, in *stackInstancesInput) (*operationID, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.activeSet(c, in.StackSetName)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeCallAs(ctx, r.PermissionModel, in.CallAs); err != nil {
		return nil, err
	}
	targets, plan, err := s.instanceTargets(ctx, &in.stackSetInput, r, false, "CREATE")
	if err != nil {
		return nil, err
	}
	for _, key := range targets {
		if r.instance(key.Account, key.Region) != nil {
			return nil, invalid("Stack instance for account %s in region %s already exists in StackSet %s", key.Account, key.Region, r.StackSetName)
		}
	}
	overrides := in.ParameterOverrides
	op, err := s.startOperation(c, r, "CREATE", targets, &in.stackSetInput, false, func(set stackSetRecord, key instanceKey, opID string) (string, error) {
		return s.instanceCreate(c, set, key, overrides, opID)
	}, overrides)
	if err != nil {
		return nil, err
	}
	// startOperation saved the set; record the units for auto-deployment and
	// the unit each new instance came through.
	if plan.group != nil {
		r.Groups = append(r.Groups, *plan.group)
	}
	for _, i := range r.Instances {
		if unit, ok := plan.units[i.Account]; ok && i.LastOperationId == op.OperationId {
			i.OrganizationalUnitId = unit
		}
	}
	return op, s.saveSet(c, r)
}

type stackInstancesInput struct {
	stackSetInput
	ParameterOverrides []parameter
	RetainStacks       bool
}

func (s *Service) updateStackInstances(ctx context.Context, in *stackInstancesInput) (*operationID, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.activeSet(c, in.StackSetName)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeCallAs(ctx, r.PermissionModel, in.CallAs); err != nil {
		return nil, err
	}
	targets, _, err := s.instanceTargets(ctx, &in.stackSetInput, r, false, "UPDATE")
	if err != nil {
		return nil, err
	}
	for _, key := range targets {
		if r.instance(key.Account, key.Region) == nil {
			return nil, protocol.NotFound("StackInstanceNotFoundException", "Stack instance for account %s in region %s not found in StackSet %s", key.Account, key.Region, r.StackSetName)
		}
	}
	var overrides [][]parameter
	if in.ParameterOverrides != nil {
		overrides = append(overrides, in.ParameterOverrides)
	}
	return s.startOperation(c, r, "UPDATE", targets, &in.stackSetInput, false, func(set stackSetRecord, key instanceKey, _ string) (string, error) {
		return s.instanceUpdate(c, set, key)
	}, overrides...)
}

func (s *Service) deleteStackInstances(ctx context.Context, in *stackInstancesInput) (*operationID, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.activeSet(c, in.StackSetName)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeCallAs(ctx, r.PermissionModel, in.CallAs); err != nil {
		return nil, err
	}
	targets, _, err := s.instanceTargets(ctx, &in.stackSetInput, r, false, "DELETE")
	if err != nil {
		return nil, err
	}
	for _, key := range targets {
		if r.instance(key.Account, key.Region) == nil {
			return nil, protocol.NotFound("StackInstanceNotFoundException", "Stack instance for account %s in region %s not found in StackSet %s", key.Account, key.Region, r.StackSetName)
		}
	}
	retain := in.RetainStacks
	if in.DeploymentTargets != nil && len(in.DeploymentTargets.OrganizationalUnitIds) > 0 {
		r.forgetUnits(in.DeploymentTargets.OrganizationalUnitIds, in.Regions)
	}
	return s.startOperation(c, r, "DELETE", targets, &in.stackSetInput, retain, func(set stackSetRecord, key instanceKey, _ string) (string, error) {
		return "", s.instanceDelete(c, set, key, retain)
	})
}

// startOperation records an operation on the stack set and queues it. The
// caller holds the service lock.
func (s *Service) startOperation(c protocol.Caller, r *stackSetRecord, action string, targets []instanceKey, in *stackSetInput, retain bool,
	work func(stackSetRecord, instanceKey, string) (string, error), overrides ...[]parameter) (*operationID, error) {
	if s.closed {
		return nil, fmt.Errorf("CloudFormation is closing")
	}
	if op := r.running(); op != nil {
		return nil, protocol.Conflict("OperationInProgressException", "Another Operation on StackSet %s is in progress: %s", r.StackSetId, op.OperationId)
	}
	id := in.OperationId
	if id == "" {
		id = s.uuid()
	}
	if r.operation(id) != nil {
		return nil, protocol.Conflict("OperationIdAlreadyExistsException", "Operation with id %s already exists", id)
	}
	op := &operationRec{OperationId: id, Action: action, Status: "RUNNING", RetainStacks: retain, Preferences: in.OperationPreferences,
		Targets: in.DeploymentTargets, Created: s.now(), AdministrationRoleARN: r.AdministrationRoleARN, ExecutionRoleName: r.ExecutionRoleName}
	for _, key := range targets {
		op.Results = append(op.Results, operationTarget{Account: key.Account, Region: key.Region, Status: "PENDING"})
		if action == "CREATE" {
			r.Instances = append(r.Instances, &stackInstanceRec{Account: key.Account, Region: key.Region, DetailedStatus: "PENDING",
				LastOperationId: id, Overrides: firstOverrides(overrides)})
		} else if instance := r.instance(key.Account, key.Region); instance != nil && action != "DETECT_DRIFT" {
			instance.DetailedStatus, instance.LastOperationId = "PENDING", id
			if action == "UPDATE" && overrides != nil {
				instance.Overrides = firstOverrides(overrides)
			}
		}
	}
	r.Operations = append(r.Operations, op)
	if err := s.saveSet(c, r); err != nil {
		return nil, err
	}
	setID := r.StackSetId
	ctx, cancel := context.WithCancel(s.ctx)
	j := job{id: id, caller: c, ctx: ctx, running: &runningOperation{cancel: cancel}}
	j.fn = func() { s.runOperation(c, setID, id, targets, work) }
	s.running[id] = j.running
	s.queue = append(s.queue, j)
	s.work.Signal()
	return &operationID{id}, nil
}

func firstOverrides(all [][]parameter) []parameter {
	if len(all) == 0 {
		return nil
	}
	return all[0]
}

// runOperation deploys the targets in order and records each outcome. It
// stops starting new targets when more of them fail than the operation's
// failure tolerance allows, or when the operation is stopped.
func (s *Service) runOperation(c protocol.Caller, setID, opID string, targets []instanceKey, work func(stackSetRecord, instanceKey, string) (string, error)) {
	failures := 0
	tolerance := 0
	s.mu.Lock()
	if r, err := s.findSet(c, setID); err == nil {
		if prefs := r.operation(opID).Preferences; prefs != nil {
			tolerance = prefs.FailureToleranceCount
			if prefs.FailureTolerancePercentage > 0 {
				tolerance = (prefs.FailureTolerancePercentage*len(targets) + 99) / 100
			}
		}
	}
	s.mu.Unlock()
	stopped, exceeded := false, false
	for i, key := range targets {
		var set stackSetRecord
		s.mu.Lock()
		r, err := s.findSet(c, setID)
		if err == nil {
			set = *r
			stopped = stopped || r.operation(opID).Stop
		}
		s.mu.Unlock()
		if err != nil {
			return
		}
		if s.ctx.Err() != nil {
			return
		}
		if stopped || exceeded {
			s.withSet(c, setID, func(r *stackSetRecord) {
				r.operation(opID).Results[i].Status = "CANCELLED"
				if instance := r.instance(key.Account, key.Region); instance != nil && instance.DetailedStatus == "PENDING" {
					instance.DetailedStatus = "CANCELLED"
				}
			})
			continue
		}
		s.withSet(c, setID, func(r *stackSetRecord) {
			r.operation(opID).Results[i].Status = "RUNNING"
			if instance := r.instance(key.Account, key.Region); instance != nil && r.operation(opID).Action != "DETECT_DRIFT" {
				instance.DetailedStatus = "RUNNING"
			}
		})
		stackID, workErr := work(set, key, opID)
		if workErr != nil {
			failures++
			exceeded = failures > tolerance
		}
		s.withSet(c, setID, func(r *stackSetRecord) {
			result := &r.operation(opID).Results[i]
			instance := r.instance(key.Account, key.Region)
			result.Status = "SUCCEEDED"
			if workErr != nil {
				result.Status, result.StatusReason = "FAILED", workErr.Error()
			}
			if instance == nil || r.operation(opID).Action == "DETECT_DRIFT" {
				return
			}
			instance.DetailedStatus, instance.StatusReason = result.Status, result.StatusReason
			if stackID != "" {
				instance.StackId = stackID
			}
			if workErr == nil {
				instance.Version = r.Version
			}
			if r.operation(opID).Action == "DELETE" && workErr == nil {
				r.Instances = slices.DeleteFunc(r.Instances, func(i *stackInstanceRec) bool { return i == instance })
			}
		})
	}
	s.withSet(c, setID, func(r *stackSetRecord) {
		op := r.operation(opID)
		now := s.now()
		op.Ended = &now
		if op.Action == "DETECT_DRIFT" {
			op.Drift = summarizeDrift(r, op, now, stopped, exceeded)
			r.Drift = op.Drift
		}
		switch {
		case stopped:
			op.Status = "STOPPED"
		case failures > 0:
			op.Status = "FAILED"
			op.StatusReason = fmt.Sprintf("%d of %d stack instances failed", failures, len(targets))
		default:
			op.Status = "SUCCEEDED"
		}
	})
}

// root is the identity a stack instance deploys as: the root of its account.
func root(account string) *OperationIdentity {
	return &OperationIdentity{PrincipalARN: "arn:aws:iam::" + account + ":root", UserID: account, Authenticated: true}
}

// deploy runs one operation on a stack inline, as the worker would, and
// returns the stack once it settled.
func (s *Service) deploy(ctx context.Context, c protocol.Caller, r *record, j job, status string) (*record, error) {
	var identity *OperationIdentity
	if s.authorization != nil {
		identity = root(c.Account)
	}
	s.mu.Lock()
	j, err := s.begin(ctx, r, j, status, "", identity)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	j.id, j.caller, j.ctx = r.View.StackId, c, ctx
	s.run(j)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.find(c, r.View.StackId)
}

func settled(r *record, want string) error {
	if r.View.StackStatus == want {
		return nil
	}
	reason := r.View.StackStatusReason
	if reason == "" {
		reason = "the stack ended in " + r.View.StackStatus
	}
	return fmt.Errorf("%s", reason)
}

func (s *Service) instanceCreate(c protocol.Caller, set stackSetRecord, key instanceKey, overrides []parameter, opID string) (string, error) {
	target := protocol.Caller{Account: key.Account, Region: key.Region}
	ctx := protocol.WithCaller(s.ctx, target)
	name := "StackSet-" + set.StackSetName + "-" + s.uuid()
	in := &stackInput{StackName: name, TemplateBody: set.TemplateBody, Parameters: set.params(overrides), Capabilities: set.Capabilities, Tags: set.Tags}
	next, t, err := s.prepare(ctx, in, revision{})
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	r := s.newRecord(target, name)
	r.Revision = next
	s.setView(r, t)
	s.mu.Unlock()
	done, err := s.deploy(ctx, target, r, job{action: "CREATE", next: next, token: opID}, "CREATE_IN_PROGRESS")
	if err != nil {
		return r.View.StackId, err
	}
	return r.View.StackId, settled(done, "CREATE_COMPLETE")
}

func (s *Service) instanceUpdate(c protocol.Caller, set stackSetRecord, key instanceKey) (string, error) {
	target := protocol.Caller{Account: key.Account, Region: key.Region}
	ctx := protocol.WithCaller(s.ctx, target)
	instance := set.instance(key.Account, key.Region)
	s.mu.Lock()
	r, err := s.find(target, instance.StackId)
	s.mu.Unlock()
	if err != nil {
		return instance.StackId, err
	}
	in := &stackInput{StackName: r.View.StackName, TemplateBody: set.TemplateBody, Parameters: set.params(instance.Overrides), Capabilities: set.Capabilities, Tags: set.Tags}
	next, t, err := s.prepare(ctx, in, r.Revision)
	if err != nil {
		return instance.StackId, err
	}
	if equalRevision(r.Revision, next) {
		return instance.StackId, nil
	}
	if !updatable(r.View.StackStatus) {
		return instance.StackId, fmt.Errorf("Stack [%s] is in %s state and can not be updated.", r.View.StackId, r.View.StackStatus)
	}
	r.View.Description = t.Description
	done, err := s.deploy(ctx, target, r, job{action: "UPDATE", next: next}, "UPDATE_IN_PROGRESS")
	if err != nil {
		return instance.StackId, err
	}
	return instance.StackId, settled(done, "UPDATE_COMPLETE")
}

func (s *Service) instanceDelete(c protocol.Caller, set stackSetRecord, key instanceKey, retain bool) error {
	instance := set.instance(key.Account, key.Region)
	if retain || instance.StackId == "" {
		return nil
	}
	target := protocol.Caller{Account: key.Account, Region: key.Region}
	ctx := protocol.WithCaller(s.ctx, target)
	s.mu.Lock()
	r, err := s.find(target, instance.StackId)
	s.mu.Unlock()
	if err != nil || r.View.StackStatus == "DELETE_COMPLETE" {
		return nil
	}
	done, err := s.deploy(ctx, target, r, job{action: "DELETE"}, "DELETE_IN_PROGRESS")
	if err != nil {
		return err
	}
	return settled(done, "DELETE_COMPLETE")
}

type stackInstanceView struct {
	StackSetId, Region, Account string
	StackId                     string      `json:",omitempty"`
	ParameterOverrides          []parameter `json:",omitempty"`
	Status                      string
	StackInstanceStatus         stackInstanceStatus
	StatusReason                string `json:",omitempty"`
	DriftStatus                 string
	LastDriftCheckTimestamp     *protocol.Time
	LastOperationId             string `json:",omitempty"`
	OrganizationalUnitId        string `json:",omitempty"`
}

func instanceView(r *stackSetRecord, i *stackInstanceRec) stackInstanceView {
	status := "CURRENT"
	switch {
	case i.DetailedStatus == "FAILED" || i.Version != r.Version:
		status = "OUTDATED"
	}
	view := stackInstanceView{StackSetId: r.StackSetId, Region: i.Region, Account: i.Account, StackId: i.StackId, ParameterOverrides: i.Overrides,
		Status: status, StackInstanceStatus: stackInstanceStatus{i.DetailedStatus}, StatusReason: i.StatusReason, DriftStatus: "NOT_CHECKED",
		LastDriftCheckTimestamp: timePointer(i.LastDriftCheck), LastOperationId: i.LastOperationId, OrganizationalUnitId: i.OrganizationalUnitId}
	if i.DriftStatus != "" {
		view.DriftStatus = i.DriftStatus
	}
	return view
}

type instanceResult struct{ StackInstance stackInstanceView }
type instancesResult struct {
	Summaries []stackInstanceView
	NextToken string `json:",omitempty"`
}

func (s *Service) describeStackInstance(ctx context.Context, in *listInputPaged) (*instanceResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(protocol.CallerFrom(ctx), in.StackSetName)
	if err != nil {
		return nil, err
	}
	i := r.instance(in.StackInstanceAccount, in.StackInstanceRegion)
	if i == nil {
		return nil, protocol.NotFound("StackInstanceNotFoundException", "Stack instance for account %s in region %s not found in StackSet %s", in.StackInstanceAccount, in.StackInstanceRegion, r.StackSetName)
	}
	return &instanceResult{instanceView(r, i)}, nil
}

func (s *Service) listStackInstances(ctx context.Context, in *listInputPaged) (*instancesResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(protocol.CallerFrom(ctx), in.StackSetName)
	if err != nil {
		return nil, err
	}
	var all []stackInstanceView
	for _, i := range r.Instances {
		view := instanceView(r, i)
		if in.StackInstanceAccount != "" && i.Account != in.StackInstanceAccount || in.StackInstanceRegion != "" && i.Region != in.StackInstanceRegion {
			continue
		}
		keep := true
		for _, f := range in.Filters {
			switch f.Name {
			case "DETAILED_STATUS":
				keep = keep && view.StackInstanceStatus.DetailedStatus == f.Values
			case "LAST_OPERATION_ID":
				keep = keep && view.LastOperationId == f.Values
			case "DRIFT_STATUS":
				keep = keep && view.DriftStatus == f.Values
			}
		}
		if keep {
			all = append(all, view)
		}
	}
	items, next, err := page(all, in.NextToken, in.MaxResults)
	return &instancesResult{items, next}, err
}

type operationStatusDetails struct{ FailedStackInstancesCount int }

type operationView struct {
	OperationId, StackSetId, Action, Status string
	OperationPreferences                    *operationPreferences `json:",omitempty"`
	RetainStacks                            bool
	AdministrationRoleARN                   string `json:",omitempty"`
	ExecutionRoleName                       string `json:",omitempty"`
	CreationTimestamp                       protocol.Time
	EndTimestamp                            *protocol.Time     `json:",omitempty"`
	DeploymentTargets                       *deploymentTargets `json:",omitempty"`
	StatusReason                            string             `json:",omitempty"`
	StatusDetails                           operationStatusDetails
	StackSetDriftDetectionDetails           *driftView `json:",omitempty"`
}

type operationSummary struct {
	OperationId, Action, Status string
	CreationTimestamp           protocol.Time
	EndTimestamp                *protocol.Time `json:",omitempty"`
	StatusReason                string         `json:",omitempty"`
	StatusDetails               operationStatusDetails
	OperationPreferences        *operationPreferences `json:",omitempty"`
}

func (o *operationRec) failed() int {
	n := 0
	for _, r := range o.Results {
		if r.Status == "FAILED" {
			n++
		}
	}
	return n
}

func timePointer(t *time.Time) *protocol.Time {
	if t == nil {
		return nil
	}
	v := protocol.At(*t)
	return &v
}

type operationResultView struct{ StackSetOperation operationView }
type operationsResult struct {
	Summaries []operationSummary
	NextToken string `json:",omitempty"`
}

func (s *Service) describeOperation(ctx context.Context, in *listInputPaged) (*operationResultView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(protocol.CallerFrom(ctx), in.StackSetName)
	if err != nil {
		return nil, err
	}
	o := r.operation(in.OperationId)
	if o == nil {
		return nil, protocol.NotFound("OperationNotFoundException", "Operation [%s] not found", in.OperationId)
	}
	return &operationResultView{operationView{OperationId: o.OperationId, StackSetId: r.StackSetId, Action: o.Action, Status: o.Status,
		OperationPreferences: o.Preferences, RetainStacks: o.RetainStacks, AdministrationRoleARN: o.AdministrationRoleARN, ExecutionRoleName: o.ExecutionRoleName,
		CreationTimestamp: protocol.At(o.Created), EndTimestamp: timePointer(o.Ended), DeploymentTargets: o.Targets, StatusReason: o.StatusReason,
		StatusDetails: operationStatusDetails{o.failed()}, StackSetDriftDetectionDetails: operationDrift(o)}}, nil
}

func (s *Service) listOperations(ctx context.Context, in *listInputPaged) (*operationsResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(protocol.CallerFrom(ctx), in.StackSetName)
	if err != nil {
		return nil, err
	}
	var all []operationSummary
	for _, o := range slices.Backward(r.Operations) {
		all = append(all, operationSummary{o.OperationId, o.Action, o.Status, protocol.At(o.Created), timePointer(o.Ended), o.StatusReason,
			operationStatusDetails{o.failed()}, o.Preferences})
	}
	items, next, err := page(all, in.NextToken, in.MaxResults)
	return &operationsResult{items, next}, err
}

type operationOutcome struct {
	Account, Region, Status string
	StatusReason            string `json:",omitempty"`
}
type outcomesResult struct {
	Summaries []operationOutcome
	NextToken string `json:",omitempty"`
}

func (s *Service) listOperationResults(ctx context.Context, in *listInputPaged) (*outcomesResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(protocol.CallerFrom(ctx), in.StackSetName)
	if err != nil {
		return nil, err
	}
	o := r.operation(in.OperationId)
	if o == nil {
		return nil, protocol.NotFound("OperationNotFoundException", "Operation [%s] not found", in.OperationId)
	}
	var all []operationOutcome
	for _, t := range o.Results {
		all = append(all, operationOutcome{t.Account, t.Region, t.Status, t.StatusReason})
	}
	items, next, err := page(all, in.NextToken, in.MaxResults)
	return &outcomesResult{items, next}, err
}

func (s *Service) stopOperation(ctx context.Context, in *listInputPaged) (*emptyResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.findSet(c, in.StackSetName)
	if err != nil {
		return nil, err
	}
	o := r.operation(in.OperationId)
	if o == nil {
		return nil, protocol.NotFound("OperationNotFoundException", "Operation [%s] not found", in.OperationId)
	}
	if o.Status != "RUNNING" {
		return nil, protocol.Errorf(http.StatusBadRequest, "InvalidOperationException", "Operation [%s] can't be stopped because it is %s", in.OperationId, strings.ToLower(o.Status))
	}
	o.Stop = true
	return nil, s.saveSet(c, r)
}

func (s *Service) registerStackSets() {
	t := s.table
	protocol.Register(t, "CreateStackSet", s.createStackSet)
	protocol.Register(t, "UpdateStackSet", s.updateStackSet)
	protocol.Register(t, "DeleteStackSet", s.deleteStackSet)
	protocol.Register(t, "DescribeStackSet", s.describeStackSet)
	protocol.Register(t, "ListStackSets", s.listStackSets)
	protocol.Register(t, "CreateStackInstances", s.createStackInstances)
	protocol.Register(t, "UpdateStackInstances", s.updateStackInstances)
	protocol.Register(t, "DeleteStackInstances", s.deleteStackInstances)
	protocol.Register(t, "DescribeStackInstance", s.describeStackInstance)
	protocol.Register(t, "ListStackInstances", s.listStackInstances)
	protocol.Register(t, "DescribeStackSetOperation", s.describeOperation)
	protocol.Register(t, "ListStackSetOperations", s.listOperations)
	protocol.Register(t, "ListStackSetOperationResults", s.listOperationResults)
	protocol.Register(t, "StopStackSetOperation", s.stopOperation)
	s.registerStackSetDrift()
}
