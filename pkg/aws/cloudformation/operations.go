package cloudformation

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"gcp-local/pkg/aws/cloudformation/template"
	"gcp-local/pkg/aws/protocol"
)

type stackInput struct {
	StackName, TemplateBody, TemplateURL, RoleARN string
	UsePreviousTemplate                           bool
	Parameters                                    []parameter
	Tags                                          []tag
	Capabilities, NotificationARNs                []string
	DisableRollback, EnableTerminationProtection  bool
	OnFailure                                     string
	TimeoutInMinutes                              int
	ClientRequestToken                            string
	StackPolicyBody, StackPolicyURL               string
	StackPolicyDuringUpdateBody                   string
	StackPolicyDuringUpdateURL                    string
}

type stackID struct{ StackId string }

type deleteInput struct {
	StackName, ClientRequestToken, RoleARN string
	RetainResources                        []string
}

type nameInput struct{ StackName string }
type listInput struct {
	StackStatusFilter []string
	NextToken         string
}

type templateInput struct{ TemplateBody, TemplateURL, StackName, ChangeSetName, TemplateStage string }
type templateParameter struct {
	ParameterKey string
	DefaultValue string `json:"DefaultValue,omitempty"`
	NoEcho       bool
	Description  string `json:"Description,omitempty"`
}

type parameterDeclaration struct {
	ParameterKey, ParameterType string
	DefaultValue                string `json:"DefaultValue,omitempty"`
	NoEcho                      bool
	Description                 string `json:"Description,omitempty"`
}

type validation struct {
	Description        string `json:"Description,omitempty"`
	Parameters         []templateParameter
	Capabilities       []string `json:"Capabilities,omitempty"`
	CapabilitiesReason string   `json:"CapabilitiesReason,omitempty"`
}

type summary struct {
	Description   string `json:"Description,omitempty"`
	Parameters    []parameterDeclaration
	Capabilities  []string `json:"Capabilities,omitempty"`
	ResourceTypes []string
	Version       string
}

func (s *Service) register() {
	t := s.table
	protocol.Register(t, "CreateStack", s.create)
	protocol.Register(t, "UpdateStack", s.update)
	protocol.Register(t, "DeleteStack", s.delete)
	protocol.Register(t, "DescribeStacks", s.describe)
	protocol.Register(t, "ListStacks", s.list)
	protocol.Register(t, "DescribeStackEvents", s.events)
	protocol.Register(t, "DescribeStackResource", s.describeResource)
	protocol.Register(t, "DescribeStackResources", s.describeResources)
	protocol.Register(t, "ListStackResources", s.listResources)
	protocol.Register(t, "GetTemplate", s.getTemplate)
	protocol.Register(t, "GetTemplateSummary", s.templateSummary)
	protocol.Register(t, "ValidateTemplate", s.validate)
	protocol.Register(t, "UpdateTerminationProtection", s.termination)
	protocol.Register(t, "SetStackPolicy", s.setPolicy)
	protocol.Register(t, "GetStackPolicy", s.getPolicy)
	protocol.Register(t, "CancelUpdateStack", s.cancelUpdate)
	protocol.Register(t, "ContinueUpdateRollback", s.continueRollback)
	s.registerExports()
	s.registerChanges()
	s.registerDrift()
	s.registerStackSets()
	s.registerRegistry()
	for _, name := range strings.Fields("DetectStackSetDrift ImportStacksToStackSet PublishType CreateGeneratedTemplate DescribeGeneratedTemplate GetGeneratedTemplate ListGeneratedTemplates UpdateGeneratedTemplate DeleteGeneratedTemplate GetHookResult DescribeChangeSetHooks ActivateOrganizationsAccess DeactivateOrganizationsAccess DescribeOrganizationsAccess DescribePublisher RegisterPublisher TestType RecordHandlerProgress ListStackSetAutoDeploymentTargets ListStackInstanceResourceDrifts StartResourceScan DescribeResourceScan ListResourceScans ListResourceScanResources ListResourceScanRelatedResources") {
		protocol.Register(t, name, func(context.Context, *struct{}) (*struct{}, error) {
			return nil, protocol.Errorf(http.StatusNotImplemented, "UnsupportedOperation", "CloudFormation %s is not emulated", name)
		})
	}
}

func (s *Service) prepare(ctx context.Context, in *stackInput, old revision) (revision, *template.Template, error) {
	body := in.TemplateBody
	if in.UsePreviousTemplate {
		if body != "" || in.TemplateURL != "" {
			return revision{}, nil, invalid("UsePreviousTemplate cannot be combined with TemplateBody or TemplateURL")
		}
		body = old.Body
	}
	values := map[string]string{}
	for _, p := range in.Parameters {
		if p.UsePreviousValue {
			if previous, ok := old.Values[p.ParameterKey]; ok {
				values[p.ParameterKey] = previous
			} else {
				return revision{}, nil, invalid("Cannot use previous value for parameter %s", p.ParameterKey)
			}
		} else {
			values[p.ParameterKey] = p.ParameterValue
		}
	}
	parsed, err := s.parse(ctx, body, in.TemplateURL, values, in.StackName)
	if err != nil {
		return revision{}, nil, err
	}
	t := parsed.Template
	caps := in.Capabilities
	if caps == nil {
		caps = old.Capabilities
	}
	if err := checkCapabilities(t, caps); err != nil {
		return revision{}, nil, err
	}
	_, values, err = t.Bind(values, func(name string) (string, error) { return s.ssm(ctx, name, false) })
	if err != nil {
		return revision{}, nil, invalid("%s", err)
	}
	tags := in.Tags
	if tags == nil {
		tags = old.Tags
	}
	notifications := in.NotificationARNs
	if notifications == nil {
		notifications = old.Notifications
	}
	return revision{Body: parsed.Body, Processed: parsed.Processed, Values: values, Tags: tags, Capabilities: caps, Notifications: notifications}, t, nil
}

// checkAutoExpand requires CAPABILITY_AUTO_EXPAND for a template whose
// transforms ran, when CreateStack or UpdateStack runs it directly.
func checkAutoExpand(next revision) error {
	if next.Processed == "" || slices.Contains(next.Capabilities, "CAPABILITY_AUTO_EXPAND") {
		return nil
	}
	return protocol.Errorf(http.StatusBadRequest, "InsufficientCapabilitiesException", "Requires capabilities : [CAPABILITY_AUTO_EXPAND]")
}

func checkCapabilities(t *template.Template, caps []string) error {
	for _, cap := range t.Capabilities() {
		if slices.Contains(caps, cap) || cap == "CAPABILITY_IAM" && slices.Contains(caps, "CAPABILITY_NAMED_IAM") {
			continue
		}
		return protocol.Errorf(http.StatusBadRequest, "InsufficientCapabilitiesException", "Requires capabilities : [%s]", cap)
	}
	return nil
}

func (s *Service) create(ctx context.Context, in *stackInput) (*stackID, error) {
	c := protocol.CallerFrom(ctx)
	if !stackName.MatchString(in.StackName) {
		return nil, invalid("Invalid stack name %s", in.StackName)
	}
	if in.TimeoutInMinutes < 0 {
		return nil, invalid("TimeoutInMinutes must be positive")
	}
	if in.OnFailure != "" && in.OnFailure != "ROLLBACK" && in.OnFailure != "DELETE" && in.OnFailure != "DO_NOTHING" {
		return nil, invalid("Invalid OnFailure value %s", in.OnFailure)
	}
	if in.DisableRollback && in.OnFailure != "" {
		return nil, invalid("Cannot specify both DisableRollback and OnFailure")
	}
	next, t, err := s.prepare(ctx, in, revision{})
	if err == nil {
		err = checkAutoExpand(next)
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.records(c)
	if err != nil {
		return nil, err
	}
	if existing := lookup(records, in.StackName); existing != nil {
		if initiated(existing, in.ClientRequestToken, "CREATE_IN_PROGRESS") {
			return &stackID{existing.View.StackId}, nil
		}
		return nil, protocol.Conflict("AlreadyExistsException", "Stack [%s] already exists", in.StackName)
	}
	r := s.newRecord(c, in.StackName)
	r.Revision = next
	r.View.Description = t.Description
	r.View.TimeoutInMinutes = in.TimeoutInMinutes
	r.View.DisableRollback = in.DisableRollback
	r.View.EnableTerminationProtection = in.EnableTerminationProtection
	if r.Policy, err = s.policyBody(ctx, in.StackPolicyBody, in.StackPolicyURL); err != nil {
		return nil, err
	}
	s.setView(r, t)
	err = s.enqueue(ctx, r, job{action: "CREATE", next: next, token: in.ClientRequestToken, onFailure: in.OnFailure}, "CREATE_IN_PROGRESS", in.RoleARN)
	return &stackID{r.View.StackId}, err
}

func (s *Service) update(ctx context.Context, in *stackInput) (*stackID, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(c, in.StackName)
	if err != nil {
		return nil, err
	}
	if initiated(r, in.ClientRequestToken, "UPDATE_IN_PROGRESS") {
		return &stackID{r.View.StackId}, nil
	}
	if !updatable(r.View.StackStatus) {
		return nil, invalid("Stack [%s] is in %s state and can not be updated.", r.View.StackId, r.View.StackStatus)
	}
	next, _, err := s.prepare(ctx, in, r.Revision)
	if err == nil {
		err = checkAutoExpand(next)
	}
	if err != nil {
		return nil, err
	}
	if equalRevision(r.Revision, next) && (s.authorization == nil || in.RoleARN == "" || in.RoleARN == r.View.RoleARN) {
		return nil, invalid("No updates are to be performed.")
	}
	newPolicy, err := s.policyBody(ctx, in.StackPolicyBody, in.StackPolicyURL)
	if err != nil {
		return nil, err
	}
	// The policy in force during the update is the stack's current one, or
	// the temporary one the caller supplied. A new StackPolicyBody applies
	// from the next update.
	inForce := r.Policy
	if in.StackPolicyDuringUpdateBody != "" || in.StackPolicyDuringUpdateURL != "" {
		temporary, err := s.policyBody(ctx, in.StackPolicyDuringUpdateBody, in.StackPolicyDuringUpdateURL)
		if err != nil {
			return nil, err
		}
		inForce = temporary
	}
	r.View.DisableRollback = in.DisableRollback
	if newPolicy != "" {
		r.Policy = newPolicy
	}
	err = s.enqueue(ctx, r, job{action: "UPDATE", next: next, token: in.ClientRequestToken, policy: &inForce}, "UPDATE_IN_PROGRESS", in.RoleARN)
	return &stackID{r.View.StackId}, err
}

func equalRevision(a, b revision) bool {
	ta, errA := template.Parse(a.source())
	tb, errB := template.Parse(b.source())
	return errA == nil && errB == nil && reflect.DeepEqual(ta, tb) && maps.Equal(a.Values, b.Values) && slices.Equal(a.Tags, b.Tags) && slices.Equal(a.Notifications, b.Notifications)
}

func updatable(status string) bool {
	return slices.Contains([]string{"CREATE_COMPLETE", "UPDATE_COMPLETE", "UPDATE_ROLLBACK_COMPLETE", "IMPORT_COMPLETE", "IMPORT_ROLLBACK_COMPLETE", "UPDATE_FAILED"}, status)
}

func initiated(r *record, token, status string) bool {
	if token == "" {
		return false
	}
	for _, e := range r.Events {
		if e.PhysicalResourceId == r.View.StackId && e.ClientRequestToken == token && e.ResourceStatus == status {
			return true
		}
	}
	return false
}

func (s *Service) delete(ctx context.Context, in *deleteInput) (*struct{}, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.records(c)
	if err != nil {
		return nil, err
	}
	r := lookup(records, in.StackName)
	if r == nil || r.View.StackStatus == "DELETE_COMPLETE" || r.View.StackStatus == "DELETE_IN_PROGRESS" {
		return nil, nil
	}
	if r.View.EnableTerminationProtection {
		return nil, invalid("Stack [%s] cannot be deleted while TerminationProtection is enabled", in.StackName)
	}
	if strings.HasSuffix(r.View.StackStatus, "_IN_PROGRESS") && r.View.StackStatus != "REVIEW_IN_PROGRESS" {
		return nil, invalid("Stack [%s] is in %s state and can not be deleted.", in.StackName, r.View.StackStatus)
	}
	if err := checkExports(records, r, nil); err != nil {
		return nil, err
	}
	for _, id := range in.RetainResources {
		if _, ok := r.Resources[id]; !ok {
			return nil, invalid("Resource %s does not exist in stack %s", id, in.StackName)
		}
	}
	return nil, s.enqueue(ctx, r, job{action: "DELETE", retain: in.RetainResources, token: in.ClientRequestToken}, "DELETE_IN_PROGRESS", in.RoleARN)
}

func (s *Service) setView(r *record, t *template.Template) {
	r.View.Description = t.Description
	r.View.Tags, r.View.Capabilities, r.View.NotificationARNs = r.Revision.Tags, r.Revision.Capabilities, r.Revision.Notifications
	r.View.Parameters = nil
	for _, key := range template.Keys(r.Revision.Values) {
		value := r.Revision.Values[key]
		if template.String(t.Parameters[key]["NoEcho"]) == "true" {
			value = "*****"
		}
		r.View.Parameters = append(r.View.Parameters, parameter{ParameterKey: key, ParameterValue: value})
	}
}

func (s *Service) validate(ctx context.Context, in *templateInput) (*validation, error) {
	p, err := s.parse(ctx, in.TemplateBody, in.TemplateURL, nil, "")
	if err != nil {
		return nil, err
	}
	t := p.Template
	out := &validation{Description: t.Description, Capabilities: t.Capabilities()}
	for _, name := range template.Keys(t.Parameters) {
		p := t.Parameters[name]
		out.Parameters = append(out.Parameters, templateParameter{name, template.ParameterString(p["Default"]), template.String(p["NoEcho"]) == "true", template.String(p["Description"])})
	}
	if len(out.Capabilities) > 0 {
		kinds := map[string]bool{}
		for _, r := range t.Resources {
			if strings.HasPrefix(r.Type, "AWS::IAM::") {
				kinds[r.Type] = true
			}
		}
		out.CapabilitiesReason = "The following resource(s) require capabilities: [" + strings.Join(template.Keys(kinds), ", ") + "]"
	}
	return out, nil
}

func (s *Service) templateSummary(ctx context.Context, in *templateInput) (*summary, error) {
	body := in.TemplateBody
	if in.StackName != "" || in.ChangeSetName != "" {
		out, err := s.getTemplate(ctx, in)
		if err != nil {
			return nil, err
		}
		body = out.TemplateBody
	}
	p, err := s.parse(ctx, body, in.TemplateURL, nil, in.StackName)
	if err != nil {
		return nil, err
	}
	t := p.Template
	out := &summary{Description: t.Description, Capabilities: t.Capabilities(), Version: "2010-09-09"}
	if t.Version != "" {
		out.Version = t.Version
	}
	kinds := map[string]bool{}
	for _, r := range t.Resources {
		kinds[r.Type] = true
	}
	out.ResourceTypes = template.Keys(kinds)
	for _, name := range template.Keys(t.Parameters) {
		p := t.Parameters[name]
		out.Parameters = append(out.Parameters, parameterDeclaration{name, template.String(p["Type"]), template.ParameterString(p["Default"]), template.String(p["NoEcho"]) == "true", template.String(p["Description"])})
	}
	return out, nil
}

type templateResult struct {
	TemplateBody    string
	StagesAvailable []string
}

func (s *Service) getTemplate(ctx context.Context, in *templateInput) (*templateResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := protocol.CallerFrom(ctx)
	var stored revision
	if in.ChangeSetName != "" {
		_, cs, err := s.findChange(c, in.StackName, in.ChangeSetName)
		if err != nil {
			return nil, err
		}
		stored = cs.Next
	} else {
		r, err := s.find(c, in.StackName)
		if err != nil {
			return nil, err
		}
		stored = r.Revision
	}
	if in.TemplateStage != "" && in.TemplateStage != "Original" && in.TemplateStage != "Processed" {
		return nil, invalid("Invalid template stage %s", in.TemplateStage)
	}
	body := stored.Body
	if in.TemplateStage == "Processed" {
		body = stored.source()
	}
	return &templateResult{body, []string{"Original", "Processed"}}, nil
}
