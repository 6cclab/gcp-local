package cloudformation

import (
	"context"
	"net/http"
	"reflect"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type resourceImport struct {
	ResourceType, LogicalResourceId string
	ResourceIdentifier              map[string]string
}

type changeInput struct {
	StackName, TemplateBody, TemplateURL, RoleARN          string
	UsePreviousTemplate                                    bool
	Parameters                                             []parameter
	Tags                                                   []tag
	Capabilities, NotificationARNs                         []string
	ChangeSetName, ChangeSetType, Description, ClientToken string
	ResourcesToImport                                      []resourceImport
}

type executeResult struct {
	Unused string `json:"Unused,omitempty"`
}

type changeID struct{ Id, StackId string }
type changeName struct {
	StackName, ChangeSetName, ClientRequestToken string
	DisableRollback                              bool
}
type changeListInput struct{ StackName, NextToken string }

type resourceChange struct {
	Action, LogicalResourceId, ResourceType string
	PhysicalResourceId                      string   `json:"PhysicalResourceId,omitempty"`
	Replacement                             string   `json:"Replacement,omitempty"`
	Scope                                   []string `json:"Scope,omitempty"`
}

type change struct {
	Type           string
	ResourceChange resourceChange
}

type changeView struct {
	ChangeSetId, ChangeSetName, StackId, StackName string
	Description                                    string `json:"Description,omitempty"`
	Status, ExecutionStatus                        string
	StatusReason                                   string `json:"StatusReason,omitempty"`
	CreationTime                                   protocol.Time
	Changes                                        []change    `json:"Changes,omitempty"`
	Parameters                                     []parameter `json:"Parameters,omitempty"`
	Capabilities                                   []string    `json:"Capabilities,omitempty"`
	Tags                                           []tag       `json:"Tags,omitempty"`
}

type changeSet struct {
	RoleARN string `json:",omitempty"`
	View    changeView
	Action  string
	Token   string
	Next    revision
	Imports []resourceImport
}

type changeListResult struct{ Summaries []changeView }

func (s *Service) registerChanges() {
	protocol.Register(s.table, "CreateChangeSet", s.createChange)
	protocol.Register(s.table, "DescribeChangeSet", s.describeChange)
	protocol.Register(s.table, "ExecuteChangeSet", s.executeChange)
	protocol.Register(s.table, "DeleteChangeSet", s.deleteChange)
	protocol.Register(s.table, "ListChangeSets", s.listChanges)
}

func (s *Service) createChange(ctx context.Context, in *changeInput) (*changeID, error) {
	c := protocol.CallerFrom(ctx)
	if !stackName.MatchString(in.ChangeSetName) {
		return nil, invalid("Invalid change set name %s", in.ChangeSetName)
	}
	action := in.ChangeSetType
	if action == "" {
		action = "UPDATE"
	}
	if action != "CREATE" && action != "UPDATE" && action != "IMPORT" {
		return nil, invalid("Invalid change set type %s", action)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.records(c)
	if err != nil {
		return nil, err
	}
	r := lookup(records, in.StackName)
	if r == nil {
		if action == "UPDATE" {
			return nil, invalid("Stack with id %s does not exist", in.StackName)
		}
		if !stackName.MatchString(in.StackName) {
			return nil, invalid("Invalid stack name %s", in.StackName)
		}
		r = s.newRecord(c, in.StackName)
		r.View.StackStatus = "REVIEW_IN_PROGRESS"
	} else if action == "CREATE" && r.View.StackStatus != "REVIEW_IN_PROGRESS" || action != "CREATE" && r.View.StackStatus != "REVIEW_IN_PROGRESS" && !updatable(r.View.StackStatus) {
		return nil, invalid("Stack [%s] is in %s state and cannot create a change set", in.StackName, r.View.StackStatus)
	}
	for _, cs := range r.Changes {
		if cs.View.ChangeSetName == in.ChangeSetName {
			if in.ClientToken != "" && in.ClientToken == cs.Token {
				return &changeID{cs.View.ChangeSetId, r.View.StackId}, nil
			}
			return nil, protocol.Conflict("AlreadyExistsException", "ChangeSet [%s] already exists", in.ChangeSetName)
		}
	}
	next, t, err := s.prepare(ctx, &stackInput{StackName: in.StackName, TemplateBody: in.TemplateBody, TemplateURL: in.TemplateURL, UsePreviousTemplate: in.UsePreviousTemplate, Parameters: in.Parameters, Tags: in.Tags, Capabilities: in.Capabilities, NotificationARNs: in.NotificationARNs}, r.Revision)
	if err != nil {
		return nil, err
	}
	id := "arn:aws:cloudformation:" + c.Region + ":" + c.Account + ":changeSet/" + in.ChangeSetName + "/" + s.uuid()
	identity, err := s.operationIdentity(ctx, r, in.RoleARN)
	if err != nil {
		return nil, err
	}
	cs := changeSet{Action: action, Token: in.ClientToken, Next: next, Imports: in.ResourcesToImport, View: changeView{
		ChangeSetId: id, ChangeSetName: in.ChangeSetName, StackId: r.View.StackId, StackName: r.View.StackName, Description: in.Description,
		Status: "CREATE_COMPLETE", ExecutionStatus: "AVAILABLE", CreationTime: protocol.At(s.now()), Capabilities: next.Capabilities, Tags: next.Tags,
	}}
	if identity != nil && in.RoleARN != "" {
		cs.RoleARN = identity.RoleARN
	}
	for _, key := range template.Keys(next.Values) {
		value := next.Values[key]
		if template.String(t.Parameters[key]["NoEcho"]) == "true" {
			value = "*****"
		}
		cs.View.Parameters = append(cs.View.Parameters, parameter{ParameterKey: key, ParameterValue: value})
	}
	if action == "UPDATE" && equalRevision(r.Revision, next) && (cs.RoleARN == "" || cs.RoleARN == r.View.RoleARN) {
		cs.View.Status, cs.View.ExecutionStatus = "FAILED", "UNAVAILABLE"
		cs.View.StatusReason = "The submitted information didn't contain changes. Submit different information to create a change set."
	} else if action == "IMPORT" {
		if len(in.ResourcesToImport) == 0 {
			return nil, invalid("ResourcesToImport is required for an IMPORT change set")
		}
		for _, imp := range in.ResourcesToImport {
			def, exists := t.Resources[imp.LogicalResourceId]
			if !exists || def.Type != imp.ResourceType || def.DeletionPolicy == "" {
				return nil, invalid("Resource %s requires a matching resource with a DeletionPolicy", imp.LogicalResourceId)
			}
			if _, exists := r.Resources[imp.LogicalResourceId]; exists {
				return nil, invalid("Resource %s already exists in stack", imp.LogicalResourceId)
			}
			cs.View.Changes = append(cs.View.Changes, change{"Resource", resourceChange{Action: "Import", LogicalResourceId: imp.LogicalResourceId, ResourceType: imp.ResourceType}})
		}
	} else {
		cs.View.Changes = s.diff(ctx, r, next, t)
	}
	if r.Changes == nil {
		r.Changes = map[string]changeSet{}
	}
	r.Changes[id] = cs
	return &changeID{id, r.View.StackId}, s.save(c, r)
}

func (s *Service) diff(ctx context.Context, r *record, next revision, t *template.Template) []change {
	old, _ := template.Parse(r.Revision.source())
	env, envErr := s.environment(ctx, r, &next, t)
	var result []change
	for _, id := range template.Keys(t.Resources) {
		def := t.Resources[id]
		before, exists := r.Resources[id]
		action, replacement := "Add", ""
		if envErr == nil {
			if active, err := env.Condition(def.Condition); err == nil && !active {
				if exists {
					result = append(result, change{"Resource", resourceChange{Action: "Remove", LogicalResourceId: id, PhysicalResourceId: before.State.Ref, ResourceType: before.Kind}})
				}
				continue
			}
		}
		if exists {
			var after providers.Object
			var evalErr error
			if envErr == nil {
				var raw any
				raw, evalErr = env.Eval(def.Properties)
				after, _ = raw.(providers.Object)
				after = withStackTags(def.Type, after, next.Tags)
			}
			if envErr == nil && evalErr == nil && before.Kind == def.Type && equivalent(before.Properties, after) {
				continue
			}
			if old != nil && reflect.DeepEqual(old.Resources[id], def) && reflect.DeepEqual(r.Revision.Values, next.Values) && evalErr != nil {
				continue
			}
			action, replacement = "Modify", "Conditional"
			if p, ok := s.provider(r, id, def.Type, next.Capabilities); before.Kind != def.Type {
				replacement = "True"
			} else if ok && envErr == nil && evalErr == nil {
				replacement = "False"
				if p.Replacement(before.Properties, after) {
					replacement = "True"
				}
			}
		}
		info := resourceChange{Action: action, LogicalResourceId: id, PhysicalResourceId: before.State.Ref, ResourceType: def.Type, Replacement: replacement}
		if action == "Modify" {
			info.Scope = []string{"Properties"}
		}
		result = append(result, change{"Resource", info})
	}
	for _, id := range template.Keys(r.Resources) {
		if _, ok := t.Resources[id]; ok {
			continue
		}
		res := r.Resources[id]
		result = append(result, change{"Resource", resourceChange{Action: "Remove", LogicalResourceId: id, PhysicalResourceId: res.State.Ref, ResourceType: res.Kind}})
	}
	return result
}

func (s *Service) findChange(c protocol.Caller, stack, name string) (*record, changeSet, error) {
	rs, err := s.records(c)
	if err != nil {
		return nil, changeSet{}, err
	}
	if stack != "" {
		r := lookup(rs, stack)
		if r == nil {
			return nil, changeSet{}, invalid("Stack with id %s does not exist", stack)
		}
		rs = []*record{r}
	}
	for _, r := range rs {
		for id, cs := range r.Changes {
			if name == id || name == cs.View.ChangeSetName {
				return r, cs, nil
			}
		}
	}
	return nil, changeSet{}, protocol.Errorf(http.StatusNotFound, "ChangeSetNotFound", "ChangeSet [%s] does not exist", name)
}

func (s *Service) describeChange(ctx context.Context, in *changeName) (*changeView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, cs, err := s.findChange(protocol.CallerFrom(ctx), in.StackName, in.ChangeSetName)
	return &cs.View, err
}

func (s *Service) executeChange(ctx context.Context, in *changeName) (*executeResult, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, cs, err := s.findChange(c, in.StackName, in.ChangeSetName)
	if err != nil {
		return nil, err
	}
	if initiated(r, in.ClientRequestToken, cs.Action+"_IN_PROGRESS") {
		return nil, nil
	}
	if cs.View.ExecutionStatus != "AVAILABLE" {
		return nil, invalid("ChangeSet [%s] cannot be executed in status %s", in.ChangeSetName, cs.View.ExecutionStatus)
	}
	if !updatable(r.View.StackStatus) && r.View.StackStatus != "REVIEW_IN_PROGRESS" {
		return nil, invalid("Stack [%s] cannot be updated in status %s", r.View.StackName, r.View.StackStatus)
	}
	cs.View.ExecutionStatus = "EXECUTE_IN_PROGRESS"
	for id, other := range r.Changes {
		if id != cs.View.ChangeSetId && other.View.ExecutionStatus == "AVAILABLE" {
			other.View.ExecutionStatus = "OBSOLETE"
			r.Changes[id] = other
		}
	}
	r.Changes[cs.View.ChangeSetId] = cs
	r.View.DisableRollback = in.DisableRollback
	if cs.Action == "CREATE" {
		r.Revision = cs.Next
	}
	return nil, s.enqueue(ctx, r, job{action: cs.Action, next: cs.Next, imports: cs.Imports, token: in.ClientRequestToken, changeSetID: cs.View.ChangeSetId}, cs.Action+"_IN_PROGRESS", cs.RoleARN)
}

func (s *Service) deleteChange(ctx context.Context, in *changeName) (*struct{}, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, cs, err := s.findChange(c, in.StackName, in.ChangeSetName)
	if err != nil {
		if missing(err) {
			return nil, nil
		}
		return nil, err
	}
	if cs.View.ExecutionStatus == "EXECUTE_IN_PROGRESS" {
		return nil, invalid("ChangeSet [%s] is being executed", in.ChangeSetName)
	}
	delete(r.Changes, cs.View.ChangeSetId)
	return nil, s.save(c, r)
}

func (s *Service) listChanges(ctx context.Context, in *changeListInput) (*changeListResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(protocol.CallerFrom(ctx), in.StackName)
	if err != nil {
		return nil, err
	}
	out := &changeListResult{}
	for _, id := range template.Keys(r.Changes) {
		v := r.Changes[id].View
		v.Changes = nil
		out.Summaries = append(out.Summaries, v)
	}
	return out, nil
}

func (s *Service) applyImports(j job, r *record, t *template.Template) error {
	env, err := s.environment(j.ctx, r, &j.next, t)
	if err != nil {
		return err
	}
	byID := map[string]resourceImport{}
	for _, imp := range j.imports {
		byID[imp.LogicalResourceId] = imp
	}
	levels, _ := t.Levels()
	for _, level := range levels {
		for _, id := range level {
			imp, ok := byID[id]
			if !ok {
				if _, exists := r.Resources[id]; !exists {
					return invalid("Resource %s is missing from ResourcesToImport", id)
				}
				continue
			}
			p, ok := s.provider(r, id, imp.ResourceType, j.next.Capabilities)
			if !ok || p.Read == nil {
				return invalid("Resource type %s cannot be imported", imp.ResourceType)
			}
			value, err := env.Eval(t.Resources[id].Properties)
			if err != nil {
				return err
			}
			props, _ := value.(providers.Object)
			props = withStackTags(imp.ResourceType, props, j.next.Tags)
			keys := template.Keys(imp.ResourceIdentifier)
			if len(keys) != 1 {
				return invalid("Resource %s requires one identifier", id)
			}
			physical := imp.ResourceIdentifier[keys[0]]
			name := physical
			if props[p.NameProperty] != nil {
				name = template.String(props[p.NameProperty])
			}
			state := providers.State{Name: name, Value: template.Value{Ref: physical, Attributes: providers.Object{}}}
			if imp.ResourceType == "AWS::SQS::Queue" && !strings.Contains(physical, "://") {
				resp, err := s.client.Call(j.ctx, "sqs", "GetQueueUrl", providers.Object{"QueueName": physical})
				if err != nil {
					return err
				}
				state.Ref = template.String(resp["QueueUrl"])
			}
			actual, err := p.Read(j.ctx, s.client, state, props)
			if err != nil {
				return err
			}
			if actual == nil {
				return invalid("Resource %s could not be read", physical)
			}
			if imp.ResourceType == "AWS::SQS::Queue" {
				state.Attributes = providers.Object{"Arn": actual["QueueArn"], "QueueName": name, "QueueUrl": state.Ref}
			} else {
				for _, key := range []string{"Arn", "ARN", "Id", "Name"} {
					if value, ok := actual[key]; ok {
						state.Attributes[key] = value
					}
				}
			}
			r.Resources[id] = resource{Kind: imp.ResourceType, State: state, Properties: props, Updated: s.now(), Status: "IMPORT_COMPLETE"}
			env.Resources[id] = state.Value
			s.addEvent(r, id, state.Ref, imp.ResourceType, "IMPORT_COMPLETE", "", j.token)
		}
	}
	for id := range r.Resources {
		if _, ok := t.Resources[id]; !ok {
			return invalid("Resource %s cannot be removed during import", id)
		}
	}
	return nil
}
