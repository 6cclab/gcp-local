package ssm

import (
	"context"
	"encoding/base64"
	"slices"
	"time"

	"github.com/google/uuid"
)

const activations = "activation"

type activationRecord struct {
	Activation
	RegistrationMetadata []RegistrationMetadataItem
}

func (s *Service) registerActivations() {
	registerSSM(s, "CreateActivation", serial(s, s.createActivation))
	registerSSM(s, "DescribeActivations", s.describeActivations)
	registerSSM(s, "DeleteActivation", serial(s, s.deleteActivation))
}

func (s *Service) createActivation(ctx context.Context, in *CreateActivationInput) (*CreateActivationOutput, error) {
	if in.IamRole == "" {
		return nil, invalid("IamRole is required.")
	}
	if err := checkTags(in.Tags); err != nil {
		return nil, err
	}
	now := s.now()
	expiration := in.ExpirationDate
	if expiration == nil {
		expiration = stamp(now.Add(24 * time.Hour))
	}
	if !expiration.After(now) || expiration.After(now.Add(30*24*time.Hour)) {
		return nil, invalid("ExpirationDate must be in the next 30 days.")
	}
	limit := in.RegistrationLimit
	if limit == 0 {
		limit = 1
	}
	if limit < 1 || limit > 1000 {
		return nil, ssmerr("InvalidParameters", "RegistrationLimit must be between 1 and 1000.")
	}
	id := uuid.NewString()
	record := activationRecord{Activation: Activation{
		ActivationId: id, Description: in.Description, DefaultInstanceName: in.DefaultInstanceName, IamRole: in.IamRole,
		RegistrationLimit: limit, ExpirationDate: expiration, CreatedDate: stamp(now), Tags: in.Tags,
	}, RegistrationMetadata: in.RegistrationMetadata}
	if err := s.save(ctx, activations, id, record); err != nil {
		return nil, err
	}
	return &CreateActivationOutput{ActivationId: id, ActivationCode: base64.RawStdEncoding.EncodeToString(randBytes(15))}, nil
}

func (s *Service) describeActivations(ctx context.Context, in *DescribeActivationsInput) (*DescribeActivationsOutput, error) {
	records, err := listResources[activationRecord](s, ctx, activations)
	if err != nil {
		return nil, err
	}
	var matches []Activation
	for _, record := range records {
		a := record.Activation
		if slices.ContainsFunc(in.Filters, func(f DescribeActivationsFilter) bool {
			switch f.FilterKey {
			case "ActivationIds":
				return !slices.Contains(f.FilterValues, a.ActivationId)
			case "DefaultInstanceName":
				return !slices.Contains(f.FilterValues, a.DefaultInstanceName)
			case "IamRole":
				return !slices.Contains(f.FilterValues, a.IamRole)
			}
			return false
		}) {
			continue
		}
		a.Expired = pointer(!s.now().Before(a.ExpirationDate.Time))
		matches = append(matches, a)
	}
	items, next, err := page(matches, in.MaxResults, in.NextToken)
	return &DescribeActivationsOutput{ActivationList: items, NextToken: next}, err
}

func (s *Service) deleteActivation(ctx context.Context, in *DeleteActivationInput) (*DeleteActivationOutput, error) {
	if _, err := readResource[activationRecord](s, ctx, activations, in.ActivationId); err != nil {
		if missing(err) {
			err = ssmerr("InvalidActivationId", "The specified activation ID does not exist.")
		}
		return nil, err
	}
	return nil, s.remove(ctx, activations, in.ActivationId)
}
