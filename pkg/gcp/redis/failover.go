package redis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *Service) FailoverInstance(_ context.Context, r *redispb.FailoverInstanceRequest) (*longrunningpb.Operation, error) {
	n, err := parseInstanceName(r.GetName())
	if err != nil {
		return nil, err
	}
	mode := r.GetDataProtectionMode()
	switch mode {
	case redispb.FailoverInstanceRequest_DATA_PROTECTION_MODE_UNSPECIFIED, redispb.FailoverInstanceRequest_LIMITED_DATA_LOSS, redispb.FailoverInstanceRequest_FORCE_DATA_LOSS:
	default:
		return nil, status.Error(codes.InvalidArgument, "Invalid data protection mode.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, auth, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	if inst.Tier != redispb.Instance_STANDARD_HA {
		return nil, status.Error(codes.FailedPrecondition, "Only STANDARD_HA instances support failover.")
	}
	top := s.getTopology(n)
	if inst.State != redispb.Instance_READY || top == nil {
		return nil, status.Error(codes.FailedPrecondition, "The instance must be READY to fail over.")
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, n, "failover")
	if err != nil {
		return nil, err
	}
	inst.State = redispb.Instance_FAILING_OVER
	if err := saveLocked(db, inst, auth); err != nil {
		return nil, err
	}
	runOp := cloneOperation(op)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		err := s.promote(n, inst, auth, top, mode == redispb.FailoverInstanceRequest_FORCE_DATA_LOSS)
		s.completeWork(n, runOp, inst, auth, err)
	}()
	return op, nil
}

func (s *Service) promote(n instanceName, inst *redispb.Instance, auth string, top *topology, force bool) error {
	top.write.route()
	if top.read != nil {
		top.read.route()
	}
	defer top.route(inst)
	old := inst.Nodes[0]
	client := s.client(inst)
	if !force {
		info, err := client.Do(s.ctx, top.addrs[old.Id], auth, "INFO", "replication")
		if err != nil {
			return err
		}
		offset, err := strconv.ParseInt(infoValues(info)["master_repl_offset"], 10, 64)
		if err != nil {
			return fmt.Errorf("could not determine primary replication offset: %w", err)
		}
		for _, node := range inst.Nodes[1:] {
			info, err := client.Do(s.ctx, top.addrs[node.Id], auth, "INFO", "replication")
			if err != nil {
				return err
			}
			values := infoValues(info)
			received, err := strconv.ParseInt(values["slave_repl_offset"], 10, 64)
			if err != nil || values["master_link_status"] != "up" || offset-received >= 30_000_000 {
				return fmt.Errorf("replication lag must be below 30 MB for LIMITED_DATA_LOSS")
			}
		}
	}
	preferred := 1
	for i, node := range inst.Nodes[1:] {
		if node.Zone == inst.AlternativeLocationId {
			preferred = i + 1
			break
		}
	}
	order := slices.Clone(inst.Nodes[1:])
	order[0], order[preferred-1] = order[preferred-1], order[0]
	var promoted *redispb.NodeInfo
	for _, node := range order {
		if err := s.follow(s.ctx, n, inst, auth, top.addrs[node.Id], ""); err == nil {
			promoted = node
			break
		}
	}
	if promoted == nil {
		return fmt.Errorf("no replica could be promoted")
	}
	i := slices.Index(inst.Nodes, promoted)
	inst.Nodes[0], inst.Nodes[i] = promoted, old
	inst.CurrentLocationId, inst.AlternativeLocationId = promoted.Zone, old.Zone
	var repointErrors []error
	for _, node := range inst.Nodes[1:] {
		if err := s.follow(s.ctx, n, inst, auth, top.addrs[node.Id], promoted.Id); err != nil {
			delete(top.addrs, node.Id)
			repointErrors = append(repointErrors, fmt.Errorf("could not repoint replica %s: %w", node.Id, err))
		}
	}
	if err := errors.Join(repointErrors...); err != nil {
		inst.State, inst.StatusMessage = redispb.Instance_REPAIRING, err.Error()
		return err
	}
	return nil
}
