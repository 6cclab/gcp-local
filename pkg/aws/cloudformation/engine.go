package cloudformation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type job struct {
	id, action, onFailure, token string
	caller                       protocol.Caller
	ctx                          context.Context
	next                         revision
	retain                       []string
	imports                      []resourceImport
	running                      *runningOperation
	changeSetID                  string
	// policy is the stack policy in force for an update, as JSON. Nil means
	// the stack's current policy.
	policy *string
	// fn runs a stack set operation instead of a stack operation.
	fn func()
}

type modification struct {
	id               string
	before, after    resource
	created, updated bool
}

func (s *Service) run(j job) {
	if j.fn != nil {
		j.fn()
		return
	}
	s.mu.Lock()
	r, err := s.find(j.caller, j.id)
	s.mu.Unlock()
	if err != nil {
		return
	}
	if r.Pending != nil && s.ctx.Err() != nil {
		return
	}
	if r.Pending != nil {
		ctx, err := s.providerContext(j.ctx, r.Pending.Identity, j.id)
		if err != nil {
			s.status(r, j.action+"_FAILED", protocol.AsError(err).Message, j.token)
			s.finish(j, r)
			return
		}
		j.ctx = ctx
	}
	s.runRecord(j, r)
}

func (s *Service) finish(j job, r *record) {
	if r.Pending != nil && s.ctx.Err() != nil {
		return
	}
	r.Pending = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh(j.caller, r)
	if change, ok := r.Changes[j.changeSetID]; ok && j.changeSetID != "" {
		change.View.ExecutionStatus = "EXECUTE_FAILED"
		if r.View.StackStatus == j.action+"_COMPLETE" {
			change.View.ExecutionStatus = "EXECUTE_COMPLETE"
		}
		r.Changes[j.changeSetID] = change
	}
	_ = s.save(j.caller, r)
}

func (s *Service) persist(c protocol.Caller, r *record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh(c, r)
	return s.save(c, r)
}

func (s *Service) refresh(c protocol.Caller, r *record) {
	// These fields may change while a resource operation is running.
	if stored, err := s.find(c, r.View.StackId); err == nil {
		r.Policy = stored.Policy
		r.View.EnableTerminationProtection = stored.View.EnableTerminationProtection
		r.Changes = stored.Changes
	}
}

func (s *Service) clockDeadline(ctx context.Context, deadline time.Time) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			s.mu.Lock()
			tick := s.tick
			s.mu.Unlock()
			if !s.now().Before(deadline) {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick:
			}
		}
	}()
	return ctx, func() { cancel(); <-stopped }
}

func (s *Service) runRecord(j job, r *record) {
	if j.action == "DELETE" {
		rs, err := s.records(j.caller)
		if err == nil {
			err = checkExports(rs, r, nil)
		}
		if err == nil {
			err = s.removeAll(j.ctx, r, j.retain, j.token, true)
		}
		if err != nil {
			s.status(r, "DELETE_FAILED", err.Error(), j.token)
		} else {
			now := protocol.At(s.now())
			r.View.DeletionTime = &now
			s.status(r, "DELETE_COMPLETE", "", j.token)
		}
		s.finish(j, r)
		return
	}
	if r.View.TimeoutInMinutes > 0 && j.action == "CREATE" {
		var stop func()
		start := s.now()
		if r.Pending != nil {
			start = r.View.CreationTime.Time
		}
		j.ctx, stop = s.clockDeadline(j.ctx, start.Add(time.Duration(r.View.TimeoutInMinutes)*time.Minute))
		defer stop()
	}
	oldRevision := r.Revision
	previous := maps.Clone(r.Resources)
	nextTemplate, err := template.Parse(j.next.source())
	changes := []modification{}
	if r.Pending != nil {
		previous = maps.Clone(r.Pending.Previous)
		changes = resumedChanges(r, previous, nextTemplate)
		if r.Pending.RollbackReason != "" {
			s.rollback(j, r, nextTemplate, previous, changes, r.Pending.Removed, r.Pending.RollbackReason)
			return
		}
	}
	j.next.Imports = map[string]string{}
	if err == nil && j.action == "UPDATE" {
		err = s.checkDeletes(j, r, nextTemplate)
	}
	if err == nil {
		if j.action == "IMPORT" {
			err = s.applyImports(j, r, nextTemplate)
		} else {
			var applied []modification
			applied, err = s.apply(j, r, nextTemplate)
			changes = append(changes, applied...)
		}
	}
	var outputs []output
	if err == nil {
		outputs, err = s.outputs(j.ctx, r, &j.next, nextTemplate)
	}
	if err == nil {
		s.mu.Lock()
		records, queryErr := s.records(j.caller)
		if queryErr == nil {
			queryErr = checkExports(records, r, outputs)
		}
		s.mu.Unlock()
		err = queryErr
	}
	var removed []string
	if err == nil && j.action != "IMPORT" {
		if j.action == "UPDATE" {
			s.status(r, "UPDATE_COMPLETE_CLEANUP_IN_PROGRESS", "", j.token)
			err = s.persist(j.caller, r)
		}
		if err == nil {
			removed, err = s.cleanup(j, r, previous, oldRevision, nextTemplate)
		}
	}
	if err == nil {
		status := j.action + "_COMPLETE"
		if j.action == "CONTINUE" {
			status = "UPDATE_ROLLBACK_COMPLETE"
		}
		r.Revision = j.next
		r.View.Outputs = outputs
		r.Drifts = nil
		r.View.DriftInformation = nil
		s.setView(r, nextTemplate)
		if j.action == "UPDATE" {
			now := protocol.At(s.now())
			r.View.LastUpdatedTime = &now
		}
		s.status(r, status, "", j.token)
		s.finish(j, r)
		return
	}
	if r.Pending != nil && s.ctx.Err() != nil {
		return
	}
	reason := err.Error()
	if j.action == "CREATE" && (j.onFailure == "DO_NOTHING" || r.View.DisableRollback) || j.action == "UPDATE" && r.View.DisableRollback {
		s.status(r, j.action+"_FAILED", reason, j.token)
		s.finish(j, r)
		return
	}
	s.rollback(j, r, nextTemplate, previous, changes, removed, reason)
}

// stackPolicy is the policy in force for an update. Other operations aren't
// subject to one.
func (j job) stackPolicy() *stackPolicy {
	if j.policy == nil || j.action != "UPDATE" {
		return nil
	}
	p, _ := parseStackPolicy(*j.policy)
	return p
}

// checkDeletes refuses an update that drops a resource the stack policy
// protects, before it changes anything.
func (s *Service) checkDeletes(j job, r *record, t *template.Template) error {
	policy := j.stackPolicy()
	for _, id := range template.Keys(r.Resources) {
		if _, kept := t.Resources[id]; kept {
			continue
		}
		v := r.Resources[id]
		if err := policy.check("Update:Delete", id, v.Kind); err != nil {
			s.addEvent(r, id, v.State.Ref, v.Kind, "UPDATE_FAILED", err.Error(), j.token)
			return err
		}
	}
	return nil
}

func (s *Service) rollback(j job, r *record, nextTemplate *template.Template, previous map[string]resource, changes []modification, removed []string, reason string) {
	rollback := map[string]string{"CREATE": "ROLLBACK", "UPDATE": "UPDATE_ROLLBACK", "CONTINUE": "UPDATE_ROLLBACK", "IMPORT": "IMPORT_ROLLBACK"}[j.action]
	if j.action == "CREATE" && j.onFailure == "DELETE" {
		rollback = "DELETE"
	}
	if r.Pending != nil {
		r.Pending.RollbackReason, r.Pending.Removed = reason, removed
	}
	if r.View.StackStatus != rollback+"_IN_PROGRESS" {
		s.status(r, rollback+"_IN_PROGRESS", reason, j.token)
		_ = s.persist(j.caller, r)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(j.ctx))
	stop := context.AfterFunc(s.ctx, cancel)
	defer func() { stop(); cancel() }()
	var err error
	if j.action == "IMPORT" {
		r.Resources = previous
		err = nil
	} else {
		err = s.undo(ctx, r, changes, previous, nextTemplate, j.token)
		if err == nil && len(removed) > 0 {
			err = s.restoreDeleted(ctx, j, r, removed)
		}
	}
	if err != nil {
		s.status(r, rollback+"_FAILED", err.Error(), j.token)
	} else {
		if rollback == "DELETE" {
			r.View.DeletionTime = protocol.TimePtr(s.now())
		}
		s.status(r, rollback+"_COMPLETE", reason, j.token)
	}
	s.finish(j, r)
}

func (s *Service) environment(ctx context.Context, r *record, next *revision, t *template.Template) (template.Environment, error) {
	c := protocol.CallerFrom(ctx)
	params, _, err := t.Bind(next.Values, func(name string) (string, error) { return s.ssm(ctx, name, false) })
	if err != nil {
		return template.Environment{}, err
	}
	res := map[string]template.Value{}
	for id, v := range r.Resources {
		res[id] = v.State.Value
	}
	notifications := make([]any, len(next.Notifications))
	for i, v := range next.Notifications {
		notifications[i] = v
	}
	if next.Imports == nil {
		next.Imports = map[string]string{}
	}
	return template.Environment{
		Template: t, Parameters: params, Resources: res,
		Pseudo:  template.Object{"AWS::AccountId": c.Account, "AWS::Region": c.Region, "AWS::StackName": r.View.StackName, "AWS::StackId": r.View.StackId, "AWS::Partition": "aws", "AWS::URLSuffix": "amazonaws.com", "AWS::NotificationARNs": notifications},
		Dynamic: func(kind, key string) (string, error) { return s.dynamic(ctx, kind, key) },
		Import: func(name string) (string, error) {
			rs, err := s.records(c)
			if err != nil {
				return "", err
			}
			value, ok := exports(rs, r.View.StackId)[name]
			if !ok {
				return "", fmt.Errorf("No export named %s found", name)
			}
			next.Imports[name] = value.Value
			return value.Value, nil
		},
	}, nil
}

func (s *Service) apply(j job, r *record, t *template.Template) ([]modification, error) {
	levels, err := t.Levels()
	if err != nil {
		return nil, err
	}
	env, err := s.environment(j.ctx, r, &j.next, t)
	if err != nil {
		return nil, err
	}
	var journal []modification
	for _, level := range levels {
		if err := j.ctx.Err(); err != nil {
			return journal, err
		}
		type result struct {
			change modification
			err    error
			action string
			props  providers.Object
			run    bool
		}
		results := make([]result, len(level))
		pending := false
		for i, id := range level {
			def, before := t.Resources[id], r.Resources[id]
			if j.action == "CONTINUE" && slices.Contains(j.retain, id) {
				continue
			}
			active, err := env.Condition(def.Condition)
			if err == nil && !active {
				delete(env.Resources, id)
				continue
			}
			var props providers.Object
			if err == nil {
				raw, evalErr := env.Eval(def.Properties)
				props, _ = raw.(providers.Object)
				props = withStackTags(def.Type, props, j.next.Tags)
				err = evalErr
			}
			if err == nil && before.Kind == def.Type && equivalent(before.Properties, props) {
				continue
			}
			action := "CREATE"
			if before.State.Ref != "" {
				action = "UPDATE"
			}
			results[i] = result{err: err, action: action, props: props, run: err == nil}
			s.addEvent(r, id, before.State.Ref, def.Type, action+"_IN_PROGRESS", "", j.token)
			pending = true
		}
		if pending {
			if err := s.persist(j.caller, r); err != nil {
				return journal, err
			}
		}
		var group sync.WaitGroup
		for i, id := range level {
			result := &results[i]
			if !result.run {
				continue
			}
			before := r.Resources[id]
			group.Go(func() {
				result.change, result.err = s.applyResource(j, r, id, t.Resources[id], before, result.props)
			})
		}
		group.Wait()
		var failure error
		for i, id := range level {
			result := results[i]
			if result.action == "" {
				continue
			}
			change, action := result.change, result.action
			if change.after.State.Ref != "" {
				if result.err != nil {
					change.after.Status = action + "_FAILED"
				}
				r.Resources[id] = change.after
				env.Resources[id] = change.after.State.Value
			}
			if change.created || change.updated {
				journal = append(journal, change)
			}
			if result.err != nil {
				if r.Pending != nil && s.ctx.Err() != nil && errors.Is(result.err, context.Canceled) {
					continue
				}
				if failure == nil {
					failure = fmt.Errorf("Resource %s failed: %w", id, result.err)
				}
				s.addEvent(r, id, change.after.State.Ref, t.Resources[id].Type, action+"_FAILED", resourceReason(result.err), j.token)
			} else {
				s.addEvent(r, id, change.after.State.Ref, t.Resources[id].Type, action+"_COMPLETE", "", j.token)
			}
		}
		if err := s.persist(j.caller, r); err != nil {
			return journal, err
		}
		if failure != nil {
			return journal, failure
		}
	}
	return journal, j.ctx.Err()
}

func (s *Service) applyResource(j job, r *record, id string, def template.Resource, before resource, props providers.Object) (modification, error) {
	m := modification{id: id, before: before}
	if err := j.ctx.Err(); err != nil {
		return m, err
	}
	p, ok := s.provider(r, id, def.Type, j.next.Capabilities)
	if !ok {
		return m, fmt.Errorf("aws-local doesn't support resource type %s", def.Type)
	}
	if before.Kind == def.Type && equivalent(before.Properties, props) {
		return m, nil
	}
	if before.State.Ref != "" {
		action := "Update:Replace"
		if before.Kind == def.Type && !p.Replacement(before.Properties, props) {
			action = "Update:Modify"
		}
		if err := j.stackPolicy().check(action, id, def.Type); err != nil {
			return m, err
		}
	}
	m.after = resource{Kind: def.Type, Properties: props, Updated: s.now(), Status: "CREATE_COMPLETE"}
	if before.State.Ref != "" && before.Kind == def.Type && !p.Replacement(before.Properties, props) {
		m.updated = true
		m.after.Status = "UPDATE_COMPLETE"
		var err error
		m.after.State, err = p.Update(j.ctx, s.client, before.State, before.Properties, props)
		if err != nil && m.after.State.Ref == "" {
			m.after.State = before.State
		}
		return m, err
	}
	name := p.Name(props, generatedName(def.Type, r.View.StackName+"-"+id, s.token()[:13]))
	if before.State.Ref != "" && p.NameProperty != "" && props[p.NameProperty] != nil && name == before.State.Name {
		return m, fmt.Errorf("CloudFormation cannot update a stack when a custom-named resource requires replacing. Rename %s and update the stack again", name)
	}
	var err error
	m.after.State, err = p.Create(j.ctx, s.client, name, props)
	m.created = m.after.State.Ref != ""
	return m, err
}

func equivalent(a, b providers.Object) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		value, ok := b[k]
		if !ok || !same(v, value) {
			return false
		}
	}
	return true
}

func same(a, b any) bool {
	if va, ok := a.(map[string]any); ok {
		vb, ok := b.(map[string]any)
		return ok && equivalent(va, vb)
	}
	if va, ok := a.([]any); ok {
		vb, ok := b.([]any)
		return ok && slices.EqualFunc(va, vb, same)
	}
	if reflect.DeepEqual(a, b) {
		return true
	}
	switch a.(type) {
	case float64, int, int64, uint64:
		switch b.(type) {
		case float64, int, int64, uint64:
			return template.String(a) == template.String(b)
		}
	}
	return false
}

func (s *Service) outputs(ctx context.Context, r *record, next *revision, t *template.Template) ([]output, error) {
	env, err := s.environment(ctx, r, next, t)
	if err != nil {
		return nil, err
	}
	var outputs []output
	for _, id := range template.Keys(t.Outputs) {
		o := t.Outputs[id]
		ok, err := env.Condition(o.Condition)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		value, err := env.Eval(o.Value)
		if err != nil {
			return nil, err
		}
		if template.IsNoValue(value) {
			continue
		}
		name, err := env.Eval(o.Export["Name"])
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, output{OutputKey: id, OutputValue: template.String(value), ExportName: template.String(name), Description: o.Description})
	}
	return outputs, nil
}

func reverseOrder(body string, resources map[string]resource) []string {
	t, err := template.Parse(body)
	if err != nil {
		ids := template.Keys(resources)
		slices.Reverse(ids)
		return ids
	}
	levels, _ := t.Levels()
	var result []string
	seen := map[string]bool{}
	for i := len(levels) - 1; i >= 0; i-- {
		for _, id := range levels[i] {
			if _, ok := resources[id]; ok {
				result = append(result, id)
				seen[id] = true
			}
		}
	}
	for _, id := range template.Keys(resources) {
		if !seen[id] {
			result = append(result, id)
		}
	}
	return result
}

func retainPolicy(policy string) bool {
	return policy == "Retain" || policy == "Snapshot" || policy == "RetainExceptOnCreate"
}

func (s *Service) remove(ctx context.Context, r *record, id string, v resource, token string, retain bool) error {
	if retain {
		s.addEvent(r, id, v.State.Ref, v.Kind, "DELETE_SKIPPED", "", token)
		return nil
	}
	p, ok := s.provider(r, id, v.Kind, r.Revision.Capabilities)
	if !ok {
		return fmt.Errorf("aws-local doesn't support resource type %s", v.Kind)
	}
	s.addEvent(r, id, v.State.Ref, v.Kind, "DELETE_IN_PROGRESS", "", token)
	if err := p.Delete(ctx, s.client, v.State, v.Properties); err != nil && !missing(err) {
		s.addEvent(r, id, v.State.Ref, v.Kind, "DELETE_FAILED", resourceReason(err), token)
		return err
	}
	s.addEvent(r, id, v.State.Ref, v.Kind, "DELETE_COMPLETE", "", token)
	return nil
}

func (s *Service) removeAll(ctx context.Context, r *record, retained []string, token string, policies bool) error {
	t, _ := template.Parse(r.Revision.source())
	var first error
	for _, id := range reverseOrder(r.Revision.source(), r.Resources) {
		v := r.Resources[id]
		retain := slices.Contains(retained, id) || policies && t != nil && retainPolicy(t.Resources[id].DeletionPolicy)
		if err := s.remove(ctx, r, id, v, token, retain); err != nil {
			if first == nil {
				first = err
			}
		} else {
			delete(r.Resources, id)
		}
		if err := s.persist(protocol.CallerFrom(ctx), r); err != nil {
			return err
		}
	}
	return first
}

func (s *Service) cleanup(j job, r *record, previous map[string]resource, old revision, next *template.Template) ([]string, error) {
	var removed []string
	if r.Pending != nil {
		removed = r.Pending.Removed
	}
	if len(previous) == 0 {
		return nil, nil
	}
	oldTemplate, _ := template.Parse(old.source())
	env, err := s.environment(j.ctx, r, &j.next, next)
	if err != nil {
		return removed, err
	}
	for _, id := range reverseOrder(old.source(), previous) {
		if r.Pending != nil && r.Pending.Cleaned[id] {
			continue
		}
		if err := j.ctx.Err(); err != nil {
			return removed, err
		}
		if j.action == "CONTINUE" && slices.Contains(j.retain, id) {
			continue
		}
		v := previous[id]
		n, exists := next.Resources[id]
		active, err := env.Condition(n.Condition)
		if err != nil {
			return removed, err
		}
		if exists && active && r.Resources[id].State.Ref == v.State.Ref {
			continue
		}
		policy := ""
		if oldTemplate != nil {
			policy = oldTemplate.Resources[id].DeletionPolicy
		}
		if exists && active {
			policy = n.UpdateReplacePolicy
		}
		if !exists || !active {
			if err := j.stackPolicy().check("Update:Delete", id, v.Kind); err != nil {
				s.addEvent(r, id, v.State.Ref, v.Kind, "UPDATE_FAILED", err.Error(), j.token)
				return removed, err
			}
		}
		if err := s.remove(j.ctx, r, id, v, j.token, retainPolicy(policy)); err != nil {
			return removed, err
		}
		if !retainPolicy(policy) {
			removed = append(removed, id)
		}
		if !exists || !active {
			delete(r.Resources, id)
		}
		if r.Pending != nil {
			r.Pending.Removed = removed
			if r.Pending.Cleaned == nil {
				r.Pending.Cleaned = map[string]bool{}
			}
			r.Pending.Cleaned[id] = true
			if err := s.persist(j.caller, r); err != nil {
				return removed, err
			}
		}
	}
	return removed, nil
}

func (s *Service) undo(ctx context.Context, r *record, changes []modification, previous map[string]resource, target *template.Template, token string) error {
	var first error
	for i := len(changes) - 1; i >= 0; i-- {
		m := changes[i]
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var err error
		if m.created || m.updated && m.after.State.Ref != m.before.State.Ref {
			retain := false
			if target != nil && m.before.State.Ref == "" {
				policy := target.Resources[m.id].DeletionPolicy
				retain = policy == "Retain" || policy == "Snapshot"
			}
			err = s.remove(ctx, r, m.id, m.after, token, retain)
		} else if m.updated {
			p, _ := s.provider(r, m.id, m.before.Kind, r.Revision.Capabilities)
			s.addEvent(r, m.id, m.before.State.Ref, m.before.Kind, "UPDATE_IN_PROGRESS", "Rollback", token)
			var restored providers.State
			restored, err = p.Update(ctx, s.client, m.after.State, m.after.Properties, m.before.Properties)
			if err == nil {
				before := previous[m.id]
				before.State = restored
				previous[m.id] = before
				s.addEvent(r, m.id, restored.Ref, m.before.Kind, "UPDATE_COMPLETE", "Rollback", token)
			}
		}
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		if r.Pending != nil {
			if before, ok := previous[m.id]; ok {
				r.Resources[m.id], r.Pending.Previous[m.id] = before, before
			} else {
				delete(r.Resources, m.id)
			}
			if err := s.persist(protocol.CallerFrom(ctx), r); err != nil {
				return err
			}
		}
	}
	if first == nil {
		r.Resources = previous
	}
	return first
}

// restoreDeleted recreates resources removed during a cleanup that failed partway through.
func (s *Service) restoreDeleted(ctx context.Context, j job, r *record, ids []string) error {
	old, err := template.Parse(r.Revision.source())
	if err != nil {
		return err
	}
	names := make(map[string]string, len(ids))
	for _, id := range ids {
		names[id] = r.Resources[id].State.Name
		delete(r.Resources, id)
	}
	env, err := s.environment(ctx, r, &r.Revision, old)
	if err != nil {
		return err
	}
	levels, err := old.Levels()
	if err != nil {
		return err
	}
	for _, level := range levels {
		for _, id := range level {
			name, recreate := names[id]
			if !recreate {
				continue
			}
			def := old.Resources[id]
			props, err := env.Eval(def.Properties)
			if err != nil {
				return err
			}
			p, ok := s.provider(r, id, def.Type, r.Revision.Capabilities)
			if !ok {
				return fmt.Errorf("aws-local doesn't support resource type %s", def.Type)
			}
			resolved, _ := props.(providers.Object)
			resolved = withStackTags(def.Type, resolved, r.Revision.Tags)
			state, err := p.Create(ctx, s.client, name, resolved)
			if state.Ref != "" {
				r.Resources[id] = resource{Kind: def.Type, State: state, Properties: resolved, Updated: s.now(), Status: "UPDATE_COMPLETE"}
				env.Resources[id] = state.Value
			}
			if err != nil {
				return err
			}
			s.addEvent(r, id, state.Ref, def.Type, "UPDATE_COMPLETE", "Rollback", j.token)
		}
	}
	restored, err := s.outputs(ctx, r, &r.Revision, old)
	if err != nil {
		return err
	}
	r.View.Outputs = restored
	return nil
}

func resourceReason(err error) string {
	var api *protocol.Error
	if errors.As(err, &api) && (api.Status == 403 || strings.HasPrefix(api.Code, "AccessDenied")) {
		return api.Message
	}
	return err.Error()
}

func resumedChanges(r *record, previous map[string]resource, target *template.Template) []modification {
	if target == nil {
		return nil
	}
	order := reverseOrder(r.Pending.Next.source(), r.Resources)
	slices.Reverse(order)
	var changes []modification
	for _, id := range order {
		before, after := previous[id], r.Resources[id]
		if after.State.Ref != "" && !reflect.DeepEqual(before, after) {
			changes = append(changes, modification{id: id, before: before, after: after,
				created: before.State.Ref == "", updated: before.State.Ref != ""})
		}
	}
	return changes
}
