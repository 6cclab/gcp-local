package bigquery

import (
	"context"
	"math"
	"regexp"
	"strings"
	"time"

	pb "cloud.google.com/go/bigquery/reservation/apiv1/reservationpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/bqauth"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

type reservations struct {
	pb.UnimplementedReservationServiceServer
	*adminStore
}

var reservationID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
var assigneeID = regexp.MustCompile(`^(projects|folders|organizations)/[^/]+$`)

func newReservation() *pb.Reservation       { return &pb.Reservation{} }
func newCommitment() *pb.CapacityCommitment { return &pb.CapacityCommitment{} }
func newAssignment() *pb.Assignment         { return &pb.Assignment{} }

func validateReservation(r *pb.Reservation) error {
	if r.SlotCapacity < 0 || r.Concurrency < 0 || r.GetAutoscale().GetMaxSlots() < 0 || r.GetMaxSlots() < 0 {
		return status.Error(codes.InvalidArgument, "Reservation slot capacity, maximum slots and concurrency must be non-negative.")
	}
	if r.MaxSlots != nil && r.GetMaxSlots() < r.SlotCapacity {
		return status.Error(codes.InvalidArgument, "Maximum slots must be at least the baseline slot capacity.")
	}
	if _, ok := pb.Edition_name[int32(r.Edition)]; !ok {
		return status.Error(codes.InvalidArgument, "Invalid reservation edition.")
	}
	return nil
}

func (s *reservations) CreateReservation(ctx context.Context, req *pb.CreateReservationRequest) (*pb.Reservation, error) {
	parent, err := locationParent(req.Parent)
	if err != nil {
		return nil, err
	}
	if req.Reservation == nil || (!reservationID.MatchString(req.ReservationId) || strings.HasSuffix(req.ReservationId, "-")) {
		return nil, status.Error(codes.InvalidArgument, "A reservation and a valid reservation ID are required.")
	}
	out := proto.CloneOf(req.Reservation)
	if err := validateReservation(out); err != nil {
		return nil, err
	}
	out.Name = parent + "/reservations/" + req.ReservationId
	out.CreationTime = timestamppb.New(s.s.opts.Now())
	out.UpdateTime = out.CreationTime
	return out, s.create(ctx, out)
}

func (s *reservations) UpdateReservation(ctx context.Context, req *pb.UpdateReservationRequest) (*pb.Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, err := s.GetReservation(ctx, &pb.GetReservationRequest{Name: req.GetReservation().GetName()})
	if err != nil {
		return nil, err
	}
	if err := updateFields(out, req.Reservation, req.UpdateMask, "slot_capacity", "ignore_idle_slots", "autoscale", "concurrency", "edition", "secondary_location", "max_slots", "scaling_mode", "labels", "reservation_group", "scheduling_policy"); err != nil {
		return nil, err
	}
	if err := validateReservation(out); err != nil {
		return nil, err
	}
	out.UpdateTime = timestamppb.New(s.s.opts.Now())
	return out, s.save(ctx, out)
}

func (s *reservations) DeleteReservation(ctx context.Context, req *pb.DeleteReservationRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := adminMember(req.Name, "reservations")
	if err != nil {
		return nil, err
	}
	items, err := listAdmin(ctx, s.adminStore, name+"/assignments/", true, newAssignment)
	if err != nil {
		return nil, err
	}
	if len(items) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "Delete the reservation's assignments first.")
	}
	if err := s.remove(ctx, name, false); err != nil {
		return nil, err
	}
	db, err := s.db(name)
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, iampolicy.Delete(db, name)
}

func (s *reservations) CreateCapacityCommitment(ctx context.Context, req *pb.CreateCapacityCommitmentRequest) (*pb.CapacityCommitment, error) {
	parent, err := locationParent(req.Parent)
	if err != nil {
		return nil, err
	}
	if req.CapacityCommitment == nil {
		return nil, status.Error(codes.InvalidArgument, "Capacity commitment is required.")
	}
	out := proto.CloneOf(req.CapacityCommitment)
	out.Name, err = s.resourceName(parent, "capacityCommitments", req.CapacityCommitmentId)
	if err != nil {
		return nil, err
	}
	if err := validateCommitment(out); err != nil {
		return nil, err
	}
	out.State = pb.CapacityCommitment_ACTIVE
	now := s.s.opts.Now()
	out.CommitmentStartTime = timestamppb.New(now)

	if duration := commitmentDuration(out.Plan); duration > 0 {
		out.CommitmentEndTime = timestamppb.New(now.Add(duration))
	}

	return out, s.create(ctx, out)
}

func commitmentDuration(plan pb.CapacityCommitment_CommitmentPlan) time.Duration {
	switch plan.String() {
	case "FLEX":
		return time.Minute
	case "MONTHLY":
		return 30 * 24 * time.Hour
	case "ANNUAL":
		return 365 * 24 * time.Hour
	case "THREE_YEAR":
		return 1095 * 24 * time.Hour
	case "TRIAL":
		return 60 * 24 * time.Hour
	default:
		return 0
	}
}

func validateCommitment(c *pb.CapacityCommitment) error {
	if c.SlotCount <= 0 || c.SlotCount%50 != 0 {
		return status.Error(codes.InvalidArgument, "Slot count must be a positive multiple of 50.")
	}
	if _, ok := pb.CapacityCommitment_CommitmentPlan_name[int32(c.Plan)]; !ok || c.Plan == pb.CapacityCommitment_COMMITMENT_PLAN_UNSPECIFIED {
		return status.Error(codes.InvalidArgument, "A valid commitment plan is required.")
	}
	return nil
}

func (s *reservations) UpdateCapacityCommitment(ctx context.Context, req *pb.UpdateCapacityCommitmentRequest) (*pb.CapacityCommitment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, err := s.GetCapacityCommitment(ctx, &pb.GetCapacityCommitmentRequest{Name: req.GetCapacityCommitment().GetName()})
	if err != nil {
		return nil, err
	}
	previous := out.Plan
	if err := updateFields(out, req.CapacityCommitment, req.UpdateMask, "plan", "renewal_plan"); err != nil {
		return nil, err
	}
	if err := validateCommitment(out); err != nil {
		return nil, err
	}

	if out.Plan != previous {
		duration := commitmentDuration(out.Plan)
		if duration <= commitmentDuration(previous) {
			return nil, status.Error(codes.FailedPrecondition, "The new commitment plan must have a longer term.")
		}
		out.CommitmentEndTime = timestamppb.New(s.s.opts.Now().Add(duration))
	}
	return out, s.save(ctx, out)
}

func (s *reservations) DeleteCapacityCommitment(ctx context.Context, req *pb.DeleteCapacityCommitmentRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	commitment, err := s.GetCapacityCommitment(ctx, &pb.GetCapacityCommitmentRequest{Name: req.Name})
	if err != nil {
		return nil, err
	}
	if commitment.CommitmentEndTime != nil && s.s.opts.Now().Before(commitment.CommitmentEndTime.AsTime()) {
		return nil, status.Error(codes.FailedPrecondition, "Capacity commitment cannot be deleted before its commitment end time.")
	}
	return &emptypb.Empty{}, s.remove(ctx, commitment.Name, false)

}

func assignmentName(name string) (string, error) {
	parent, id, ok := strings.Cut(name, "/assignments/")
	if !ok || !resourceID.MatchString(id) {
		return "", status.Error(codes.InvalidArgument, "Invalid assignment resource name.")
	}
	parent, err := adminMember(parent, "reservations")
	return parent + "/assignments/" + id, err
}

func (s *reservations) CreateAssignment(ctx context.Context, req *pb.CreateAssignmentRequest) (*pb.Assignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reservation, err := s.GetReservation(ctx, &pb.GetReservationRequest{Name: req.Parent})
	if err != nil {
		return nil, err
	}
	if req.Assignment == nil || !assigneeID.MatchString(req.Assignment.Assignee) {
		return nil, status.Error(codes.InvalidArgument, "Assignment requires a project, folder, or organization assignee.")
	}
	if err := bqauth.Authorize(ctx, "bigquery.reservationAssignments.create", req.Assignment.Assignee); err != nil {
		return nil, err
	}
	out := proto.CloneOf(req.Assignment)
	if _, ok := pb.Assignment_JobType_name[int32(out.JobType)]; !ok || out.JobType == pb.Assignment_JOB_TYPE_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "A valid assignment job type is required.")
	}
	region, _, _ := strings.Cut(reservation.Name, "/reservations/")
	assignments, err := s.searchAssignments(ctx, region, out.Assignee)
	if err != nil {
		return nil, err
	}
	for _, assignment := range assignments {
		if assignment.JobType == out.JobType && assignment.Principal == out.Principal {
			return nil, status.Error(codes.AlreadyExists, "This assignee already has an assignment for this job type and location.")
		}
	}
	out.Name, err = s.resourceName(reservation.Name, "assignments", req.AssignmentId)
	if err != nil {
		return nil, err
	}
	out.State = pb.Assignment_ACTIVE
	return out, s.create(ctx, out)
}

func (s *reservations) UpdateAssignment(ctx context.Context, req *pb.UpdateAssignmentRequest) (*pb.Assignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := assignmentName(req.GetAssignment().GetName())
	if err != nil {
		return nil, err
	}
	out := newAssignment()
	if err := s.get(ctx, name, out); err != nil {
		return nil, err
	}
	if err := updateFields(out, req.Assignment, req.UpdateMask, "enable_gemini_in_bigquery", "scheduling_policy", "precedence", "condition"); err != nil {
		return nil, err
	}
	return out, s.save(ctx, out)
}

func (s *reservations) DeleteAssignment(ctx context.Context, req *pb.DeleteAssignmentRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := assignmentName(req.Name)
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, s.remove(ctx, name, false)
}

func (s *reservations) ListAssignments(ctx context.Context, req *pb.ListAssignmentsRequest) (*pb.ListAssignmentsResponse, error) {
	parent, err := adminMember(req.Parent, "reservations")
	if err != nil {
		return nil, err
	}
	if _, err := s.GetReservation(ctx, &pb.GetReservationRequest{Name: parent}); err != nil {
		return nil, err
	}
	items, err := listAdmin(ctx, s.adminStore, parent+"/assignments/", true, newAssignment)
	if err != nil {
		return nil, err
	}
	page, next, err := adminPage(items, req.PageSize, req.PageToken)
	return &pb.ListAssignmentsResponse{Assignments: page, NextPageToken: next}, err
}

func (s *reservations) searchAssignments(ctx context.Context, parent, assignee string) ([]*pb.Assignment, error) {
	location, err := locationParent(parent)
	if err != nil {
		return nil, err
	}
	items, err := listAdmin(ctx, s.adminStore, location+"/reservations/", true, newReservation)
	if err != nil {
		return nil, err
	}
	var out []*pb.Assignment
	for _, reservation := range items {
		assignments, err := listAdmin(ctx, s.adminStore, reservation.Name+"/assignments/", true, newAssignment)
		if err != nil {
			return nil, err
		}
		for _, a := range assignments {
			if a.Assignee == assignee {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

func (s *reservations) SearchAllAssignments(ctx context.Context, req *pb.SearchAllAssignmentsRequest) (*pb.SearchAllAssignmentsResponse, error) {
	key, value, ok := strings.Cut(req.Query, "=")
	assignee := strings.Trim(strings.TrimSpace(value), "\"'")
	if !ok || strings.TrimSpace(key) != "assignee" || !assigneeID.MatchString(assignee) {
		return nil, status.Error(codes.InvalidArgument, "Expected a query of the form assignee=projects/PROJECT.")
	}
	items, err := s.searchAssignments(ctx, req.Parent, assignee)
	if err != nil {
		return nil, err
	}
	page, next, err := adminPage(items, req.PageSize, req.PageToken)
	return &pb.SearchAllAssignmentsResponse{Assignments: page, NextPageToken: next}, err
}

func (s *reservations) SearchAssignments(ctx context.Context, req *pb.SearchAssignmentsRequest) (*pb.SearchAssignmentsResponse, error) {
	out, err := s.SearchAllAssignments(ctx, &pb.SearchAllAssignmentsRequest{Parent: req.Parent, Query: req.Query, PageSize: req.PageSize, PageToken: req.PageToken})
	if err != nil {
		return nil, err
	}
	return &pb.SearchAssignmentsResponse{Assignments: out.Assignments, NextPageToken: out.NextPageToken}, nil
}

func (s *reservations) GetIamPolicy(ctx context.Context, req *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	return s.adminStore.getPolicy(ctx, req.Resource, "reservations")
}

func (s *reservations) SetIamPolicy(ctx context.Context, req *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	return s.adminStore.setPolicy(ctx, req, "reservations")
}

func (s *reservations) TestIamPermissions(ctx context.Context, req *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	return s.adminStore.testPolicy(ctx, req, "reservations")
}

func (s *reservations) GetReservation(ctx context.Context, req *pb.GetReservationRequest) (*pb.Reservation, error) {
	name, err := adminMember(req.Name, "reservations")
	if err != nil {
		return nil, err
	}
	out := newReservation()
	return out, s.get(ctx, name, out)
}

func (s *reservations) ListReservations(ctx context.Context, req *pb.ListReservationsRequest) (*pb.ListReservationsResponse, error) {
	parent, err := locationParent(req.Parent)
	if err != nil {
		return nil, err
	}
	items, err := listAdmin(ctx, s.adminStore, parent+"/reservations/", true, newReservation)
	if err != nil {
		return nil, err
	}
	page, next, err := adminPage(items, req.PageSize, req.PageToken)
	return &pb.ListReservationsResponse{Reservations: page, NextPageToken: next}, err
}

func (s *reservations) GetCapacityCommitment(ctx context.Context, req *pb.GetCapacityCommitmentRequest) (*pb.CapacityCommitment, error) {
	name, err := adminMember(req.Name, "capacityCommitments")
	if err != nil {
		return nil, err
	}
	out := newCommitment()
	return out, s.get(ctx, name, out)
}

func (s *reservations) ListCapacityCommitments(ctx context.Context, req *pb.ListCapacityCommitmentsRequest) (*pb.ListCapacityCommitmentsResponse, error) {
	parent, err := locationParent(req.Parent)
	if err != nil {
		return nil, err
	}
	items, err := listAdmin(ctx, s.adminStore, parent+"/capacityCommitments/", true, newCommitment)
	if err != nil {
		return nil, err
	}
	page, next, err := adminPage(items, req.PageSize, req.PageToken)
	return &pb.ListCapacityCommitmentsResponse{CapacityCommitments: page, NextPageToken: next}, err
}

func (s *reservations) SplitCapacityCommitment(ctx context.Context, req *pb.SplitCapacityCommitmentRequest) (*pb.SplitCapacityCommitmentResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	original, err := s.GetCapacityCommitment(ctx, &pb.GetCapacityCommitmentRequest{Name: req.Name})
	if err != nil {
		return nil, err
	}
	if req.SlotCount <= 0 || req.SlotCount >= original.SlotCount || req.SlotCount%50 != 0 {
		return nil, status.Error(codes.InvalidArgument, "Split slot count must be a positive multiple of 50 below the original slot count.")
	}
	parent, _, _ := strings.Cut(original.Name, "/capacityCommitments/")
	first, second := proto.CloneOf(original), proto.CloneOf(original)
	first.Name, _ = s.resourceName(parent, "capacityCommitments", "")
	second.Name, _ = s.resourceName(parent, "capacityCommitments", "")
	first.SlotCount, second.SlotCount = req.SlotCount, original.SlotCount-req.SlotCount
	if err := s.replace(ctx, []string{original.Name}, first, second); err != nil {
		return nil, err
	}
	return &pb.SplitCapacityCommitmentResponse{First: first, Second: second}, nil
}

func (s *reservations) MergeCapacityCommitments(ctx context.Context, req *pb.MergeCapacityCommitmentsRequest) (*pb.CapacityCommitment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	parent, err := locationParent(req.Parent)
	if err != nil {
		return nil, err
	}
	if len(req.CapacityCommitmentIds) < 2 {
		return nil, status.Error(codes.InvalidArgument, "At least two capacity commitment IDs are required.")
	}
	var removed []string
	var merged *pb.CapacityCommitment
	seen := map[string]bool{}
	for _, id := range req.CapacityCommitmentIds {
		if seen[id] || !resourceID.MatchString(id) {
			return nil, status.Error(codes.InvalidArgument, "Specify distinct capacity commitment IDs.")
		}
		seen[id] = true
		commitment, err := s.GetCapacityCommitment(ctx, &pb.GetCapacityCommitmentRequest{Name: parent + "/capacityCommitments/" + id})
		if err != nil {
			return nil, err
		}
		removed = append(removed, commitment.Name)
		if merged == nil {
			merged = commitment
			continue
		}
		if merged.Plan != commitment.Plan || merged.Edition != commitment.Edition {
			return nil, status.Error(codes.FailedPrecondition, "Capacity commitments must have the same commitment plan and edition.")
		}
		if merged.SlotCount > math.MaxInt64-commitment.SlotCount {
			return nil, status.Error(codes.InvalidArgument, "Merged slot count is too large.")
		}
		merged.SlotCount += commitment.SlotCount
		if commitment.CommitmentEndTime != nil && (merged.CommitmentEndTime == nil || commitment.CommitmentEndTime.AsTime().After(merged.CommitmentEndTime.AsTime())) {
			merged.CommitmentEndTime = commitment.CommitmentEndTime
		}
	}
	merged.Name, err = s.resourceName(parent, "capacityCommitments", req.CapacityCommitmentId)
	if err != nil {
		return nil, err
	}
	return merged, s.replace(ctx, removed, merged)
}

func (s *reservations) MoveAssignment(ctx context.Context, req *pb.MoveAssignmentRequest) (*pb.Assignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := assignmentName(req.Name)
	if err != nil {
		return nil, err
	}
	destination, err := adminMember(req.DestinationId, "reservations")
	if err != nil {
		return nil, err
	}
	origin, _, _ := strings.Cut(name, "/reservations/")
	target, _, _ := strings.Cut(destination, "/reservations/")
	if origin != target {
		return nil, status.Error(codes.InvalidArgument, "Source and destination reservations must share a project and location.")
	}
	if err := bqauth.Authorize(ctx, "bigquery.reservationAssignments.delete", name); err != nil {
		return nil, err
	}
	if err := bqauth.Authorize(ctx, "bigquery.reservationAssignments.create", destination); err != nil {
		return nil, err
	}
	if _, err := s.GetReservation(ctx, &pb.GetReservationRequest{Name: destination}); err != nil {
		return nil, err
	}
	out := newAssignment()
	if err := s.get(ctx, name, out); err != nil {
		return nil, err
	}
	out.Name, err = s.resourceName(destination, "assignments", req.AssignmentId)
	if err != nil {
		return nil, err
	}
	return out, s.replace(ctx, []string{name}, out)
}
