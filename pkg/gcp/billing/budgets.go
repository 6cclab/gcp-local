package billing

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	pb "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

func validateBudget(b *pb.Budget) error {
	if utf8.RuneCountInString(b.GetDisplayName()) > 60 {
		return status.Error(codes.InvalidArgument, "The display name must be at most 60 characters.")
	}
	customPeriod := b.GetBudgetFilter().GetCustomPeriod() != nil
	amount := b.GetAmount()
	switch amount.GetBudgetAmount().(type) {
	case *pb.BudgetAmount_SpecifiedAmount:
		money := amount.GetSpecifiedAmount()
		if money == nil || (money.GetCurrencyCode() != "" && money.GetCurrencyCode() != currency) {
			return status.Error(codes.InvalidArgument, "The specified amount currency must match the billing account currency (USD).")
		}
		if money.GetUnits() < 0 || money.GetNanos() < 0 || money.GetNanos() >= 1e9 {
			return status.Error(codes.InvalidArgument, "Invalid specified amount.")
		}
	case *pb.BudgetAmount_LastPeriodAmount:
		if customPeriod {
			return status.Error(codes.InvalidArgument, "Last period amounts require a calendar period.")
		}
		if amount.GetLastPeriodAmount() == nil {
			return status.Error(codes.InvalidArgument, "Invalid last period amount.")
		}
	default:
		return status.Error(codes.InvalidArgument, "A budget amount must be specified.")
	}
	for _, rule := range b.GetThresholdRules() {
		if customPeriod && rule.GetSpendBasis() == pb.ThresholdRule_FORECASTED_SPEND {
			return status.Error(codes.InvalidArgument, "Forecasted spend thresholds require a calendar period.")
		}
		percent := rule.GetThresholdPercent()
		if !(percent > 0) || math.IsInf(percent, 0) {
			return status.Error(codes.InvalidArgument, "Threshold percent must be greater than zero.")
		}
	}
	return nil
}

func normalizeBudget(b *pb.Budget) {
	if money := b.GetAmount().GetSpecifiedAmount(); money != nil && money.GetCurrencyCode() == "" {
		money.CurrencyCode = currency
	}
}

func budgetParent(name string) (string, error) {
	parent, id, ok := strings.Cut(name, "/budgets/")
	if parsed, err := uuid.Parse(id); !ok || err != nil || parsed.String() != id || !accountName.MatchString(parent) {
		return "", status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
	}
	return parent, nil
}

func readBudget(db reader, name string) (*pb.Budget, error) {
	if _, err := budgetParent(name); err != nil {
		return nil, err
	}
	b := &pb.Budget{}
	var data []byte
	err := db.QueryRow(`SELECT spec FROM billing_budgets WHERE name = ?`, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "Budget %s not found.", name)
	}
	if err != nil {
		return nil, err
	}
	return b, proto.Unmarshal(data, b)
}

func (s *Service) CreateBudget(_ context.Context, req *pb.CreateBudgetRequest) (*pb.Budget, error) {
	parent := req.GetParent()
	if _, err := readAccount(s.db, parent); err != nil {
		return nil, err
	}
	if err := validateBudget(req.GetBudget()); err != nil {
		return nil, err
	}
	b := proto.CloneOf(req.GetBudget())
	id, err := uuid.NewRandomFromReader(s.random)
	if err != nil {
		return nil, err
	}
	b.Name = parent + "/budgets/" + id.String()
	normalizeBudget(b)
	if err := s.setBudgetEtag(b); err != nil {
		return nil, err
	}
	data, err := proto.Marshal(b)
	if err != nil {
		return nil, err
	}
	_, err = s.db.Exec(`INSERT INTO billing_budgets(name, account, spec) VALUES (?, ?, ?)`, b.Name, parent, data)
	return b, err
}

func (s *Service) GetBudget(_ context.Context, req *pb.GetBudgetRequest) (*pb.Budget, error) {
	return readBudget(s.db, req.GetName())
}

func (s *Service) ListBudgets(_ context.Context, req *pb.ListBudgetsRequest) (*pb.ListBudgetsResponse, error) {
	parent := req.GetParent()
	if _, err := readAccount(s.db, parent); err != nil {
		return nil, err
	}
	size, err := pageSize(req.GetPageSize())
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT spec FROM billing_budgets WHERE account = ? AND name > ? ORDER BY name`,
		parent, req.GetPageToken())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListBudgetsResponse{}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		b := &pb.Budget{}
		if err := proto.Unmarshal(data, b); err != nil {
			return nil, err
		}
		if scope := req.GetScope(); scope != "" {
			projects := b.GetBudgetFilter().GetProjects()
			if len(projects) != 1 || !slices.Contains(projects, scope) {
				continue
			}
		}
		if len(out.Budgets) == size {
			out.NextPageToken = out.Budgets[size-1].Name
			break
		}
		out.Budgets = append(out.Budgets, b)
	}
	return out, rows.Err()
}

func (s *Service) UpdateBudget(ctx context.Context, req *pb.UpdateBudgetRequest) (*pb.Budget, error) {
	in := req.GetBudget()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	b, err := readBudget(tx, in.GetName())
	if err != nil {
		return nil, err
	}
	if in.GetEtag() != "" && in.GetEtag() != b.GetEtag() {
		return nil, status.Error(codes.Aborted, "The budget changed since it was read (etag mismatch). Read it again and retry.")
	}
	paths := slices.Clone(req.GetUpdateMask().GetPaths())
	updateSKUs := slices.Contains(paths, "budget_filter.skus")
	paths = slices.DeleteFunc(paths, func(path string) bool { return path == "budget_filter.skus" })
	if req.GetUpdateMask() == nil {
		in.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
			if fd.Name() != "name" && fd.Name() != "etag" {
				paths = append(paths, string(fd.Name()))
			}
			return true
		})
		if len(paths) == 0 {
			return b, nil
		}
	}
	if _, err := fieldmaskpb.New(b, paths...); err != nil {
		return nil, status.Error(codes.InvalidArgument, "Invalid update_mask provided in the request.")
	}
	if !updateSKUs || len(paths) > 0 {
		if err := rest.ApplyMask(b, in, paths, "name", "etag"); err != nil {
			return nil, err
		}
	}
	if updateSKUs {
		if b.BudgetFilter == nil {
			b.BudgetFilter = new(pb.Filter)
		}
		skus, present := skuFilter(in.GetBudgetFilter())
		setSKUFilter(b.BudgetFilter, skus, present)
	}
	if err := validateBudget(b); err != nil {
		return nil, err
	}
	normalizeBudget(b)
	if err := s.setBudgetEtag(b); err != nil {
		return nil, err
	}
	data, err := proto.Marshal(b)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE billing_budgets SET spec = ? WHERE name = ?`, data, b.Name); err != nil {
		return nil, err
	}
	return b, tx.Commit()
}

func (s *Service) setBudgetEtag(b *pb.Budget) error {
	var tag [16]byte
	if _, err := io.ReadFull(s.random, tag[:]); err != nil {
		return err
	}
	b.Etag = uuid.UUID(tag).String()
	return nil
}

func (s *Service) DeleteBudget(_ context.Context, req *pb.DeleteBudgetRequest) (*emptypb.Empty, error) {
	if _, err := budgetParent(req.GetName()); err != nil {
		return nil, err
	}
	_, err := s.db.Exec(`DELETE FROM billing_budgets WHERE name = ?`, req.GetName())
	return &emptypb.Empty{}, err
}
