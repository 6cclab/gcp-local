package cloudformation

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Stack set drift detection runs stack drift detection on every instance,
// one at a time like any other operation, and adds the answers up.

// driftDetails is what a drift detection found, for a stack set or one
// DETECT_DRIFT operation.
type driftDetails struct {
	DriftStatus, DriftDetectionStatus          string
	LastCheck                                  time.Time
	Total, Drifted, InSync, InProgress, Failed int
}

type driftView struct {
	DriftStatus                   string
	DriftDetectionStatus          string `json:",omitempty"`
	LastDriftCheckTimestamp       *protocol.Time
	TotalStackInstancesCount      int
	DriftedStackInstancesCount    int
	InSyncStackInstancesCount     int
	InProgressStackInstancesCount int
	FailedStackInstancesCount     int
}

func (d *driftDetails) view() *driftView {
	if d == nil {
		return &driftView{DriftStatus: "NOT_CHECKED"}
	}
	v := &driftView{DriftStatus: d.DriftStatus, DriftDetectionStatus: d.DriftDetectionStatus, TotalStackInstancesCount: d.Total,
		DriftedStackInstancesCount: d.Drifted, InSyncStackInstancesCount: d.InSync, InProgressStackInstancesCount: d.InProgress, FailedStackInstancesCount: d.Failed}
	if !d.LastCheck.IsZero() {
		v.LastDriftCheckTimestamp = protocol.TimePtr(d.LastCheck)
	}
	return v
}

// summarize adds up what an operation found on the instances it covered.
func summarizeDrift(r *stackSetRecord, op *operationRec, now time.Time, stopped, exceeded bool) *driftDetails {
	d := &driftDetails{LastCheck: now, Total: len(op.Results)}
	for _, t := range op.Results {
		instance := r.instance(t.Account, t.Region)
		switch {
		case t.Status == "FAILED":
			d.Failed++
		case instance == nil:
		case instance.DriftStatus == "DRIFTED":
			d.Drifted++
		case instance.DriftStatus == "IN_SYNC":
			d.InSync++
		}
	}
	switch {
	case d.Drifted > 0:
		d.DriftStatus = "DRIFTED"
	case d.InSync > 0 && d.InSync+d.Failed == d.Total && d.Failed == 0:
		d.DriftStatus = "IN_SYNC"
	default:
		d.DriftStatus = "NOT_CHECKED"
	}
	switch {
	case stopped:
		d.DriftDetectionStatus = "STOPPED"
	case exceeded:
		d.DriftDetectionStatus = "FAILED"
	case d.Failed > 0:
		d.DriftDetectionStatus = "PARTIAL_SUCCESS"
	default:
		d.DriftDetectionStatus = "COMPLETED"
	}
	return d
}

// operationDrift is the drift section of a DETECT_DRIFT operation: the
// result when it ended, or a status of in progress while it runs.
func operationDrift(o *operationRec) *driftView {
	switch {
	case o.Action != "DETECT_DRIFT":
		return nil
	case o.Drift != nil:
		return o.Drift.view()
	}
	return &driftView{DriftStatus: "NOT_CHECKED", DriftDetectionStatus: "IN_PROGRESS", TotalStackInstancesCount: len(o.Results), InProgressStackInstancesCount: len(o.Results)}
}

func (s *Service) detectStackSetDrift(ctx context.Context, in *stackSetInput) (*operationID, error) {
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
	var keys []instanceKey
	for _, i := range r.Instances {
		keys = append(keys, instanceKey{i.Account, i.Region})
	}
	return s.startOperation(c, r, "DETECT_DRIFT", keys, in, false, func(set stackSetRecord, key instanceKey, _ string) (string, error) {
		return s.instanceDrift(c, set, key)
	})
}

func (s *Service) instanceDrift(c protocol.Caller, set stackSetRecord, key instanceKey) (string, error) {
	instance := set.instance(key.Account, key.Region)
	target := protocol.Caller{Account: key.Account, Region: key.Region}
	ctx := protocol.WithCaller(s.ctx, target)
	s.mu.Lock()
	r, err := s.find(target, instance.StackId)
	if err == nil {
		err = s.detectRecordDrift(ctx, target, r, nil)
	}
	s.mu.Unlock()
	if err != nil {
		return instance.StackId, err
	}
	s.withSet(c, set.StackSetId, func(rec *stackSetRecord) {
		if i := rec.instance(key.Account, key.Region); i != nil {
			now := s.now()
			i.DriftStatus, i.LastDriftCheck = r.Detection.StackDriftStatus, &now
		}
	})
	return instance.StackId, nil
}

// importableStatus are the stack statuses ImportStacksToStackSet accepts.
var importableStatus = []string{"CREATE_COMPLETE", "UPDATE_COMPLETE", "UPDATE_ROLLBACK_COMPLETE", "IMPORT_COMPLETE", "IMPORT_ROLLBACK_COMPLETE"}

// importStacks adopts stacks that exist as the stack instances of a stack
// set. The stacks keep what they hold; the stack set's next update or
// instance update brings them to the stack set's template.
func (s *Service) importStacks(ctx context.Context, in *stackSetInput) (*operationID, error) {
	c := protocol.CallerFrom(ctx)
	if (len(in.StackIds) > 0) == (in.StackIdsUrl != "") {
		return nil, invalid("Specify exactly one of StackIds and StackIdsUrl")
	}
	stackIDs := in.StackIds
	if in.StackIdsUrl != "" {
		var err error
		if stackIDs, err = s.listedItems(ctx, in.StackIdsUrl); err != nil {
			return nil, err
		}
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
	var members map[string]string
	switch {
	case r.PermissionModel == "SERVICE_MANAGED" && len(in.OrganizationalUnitIds) == 0:
		return nil, invalid("OrganizationalUnitIds is required to import stacks into a stack set with PermissionModel SERVICE_MANAGED")
	case r.PermissionModel == "SERVICE_MANAGED":
		if members, err = s.accountsInUnits(ctx, in.OrganizationalUnitIds); err != nil {
			return nil, err
		}
	case len(in.OrganizationalUnitIds) > 0:
		return nil, invalid("OrganizationalUnitIds can only be used when PermissionModel is SERVICE_MANAGED")
	}
	stacks := map[instanceKey]string{}
	var keys []instanceKey
	units := map[string]string{}
	for _, id := range stackIDs {
		arn, err := awslocal.ParseARN(id)
		if err != nil || arn.Service != "cloudformation" || !strings.HasPrefix(arn.Resource, "stack/") {
			return nil, invalid("%s isn't a stack ID", id)
		}
		key := instanceKey{arn.Account, arn.Region}
		target := protocol.Caller{Account: arn.Account, Region: arn.Region}
		stack, err := s.find(target, id)
		if err != nil || stack.View.StackStatus == "DELETE_COMPLETE" {
			return nil, invalid("Stack [%s] does not exist", id)
		}
		if !slices.Contains(importableStatus, stack.View.StackStatus) {
			return nil, invalid("Stack [%s] is in %s state and can't be imported into a stack set", id, stack.View.StackStatus)
		}
		if r.instance(key.Account, key.Region) != nil || stacks[key] != "" {
			return nil, invalid("Stack instance for account %s in region %s already exists in StackSet %s", key.Account, key.Region, r.StackSetName)
		}
		if members != nil {
			unit, ok := members[arn.Account]
			if !ok {
				return nil, invalid("Account %s of stack %s isn't in the organizational units", arn.Account, id)
			}
			units[arn.Account] = unit
		}
		stacks[key] = id
		keys = append(keys, key)
	}
	op, err := s.startOperation(c, r, "CREATE", keys, in, false, func(_ stackSetRecord, key instanceKey, _ string) (string, error) {
		return stacks[key], nil
	})
	if err != nil {
		return nil, err
	}
	for _, i := range r.Instances {
		if unit, ok := units[i.Account]; ok && i.LastOperationId == op.OperationId {
			i.OrganizationalUnitId = unit
		}
	}
	return op, s.saveSet(c, r)
}

func (s *Service) registerStackSetDrift() {
	protocol.Register(s.table, "DetectStackSetDrift", s.detectStackSetDrift)
	protocol.Register(s.table, "ImportStacksToStackSet", s.importStacks)
	protocol.Register(s.table, "ListStackSetAutoDeploymentTargets", s.listAutoDeploymentTargets)
}
