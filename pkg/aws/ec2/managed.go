package ec2

import (
	"context"
	"io"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// ManagedGuest contains the EC2 metadata and runtime address SSM needs.
type ManagedGuest struct {
	ID, Container, Distribution, RoleARN, RoleName, IP string
	Online                                             bool
	Tags                                               []Tag
}

func (s *Service) ManagedGuests(ctx context.Context) ([]ManagedGuest, error) {
	c := protocol.CallerFrom(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	guests, err := transact(s, scope{c.Account, c.Region}, func(r request) (*[]ManagedGuest, error) {
		records, err := records[instanceRecord](r, instances)
		var result []ManagedGuest
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			v := record.data
			if v.IamInstanceProfile == nil || v.State == nil || v.State.Name == "terminated" || v.State.Name == "shutting-down" {
				continue
			}
			g := ManagedGuest{ID: v.InstanceId, Distribution: v.Distribution, Online: v.State.Name == "running", IP: v.PrivateIpAddress, Tags: v.Tags}
			if guest := s.guests[g.ID]; guest != nil {
				g.Container = guest.name
			}
			if s.options.Profile != nil {
				p, err := s.options.Profile(ctx, c.Account, v.ProfileName)
				if err == nil {
					g.RoleARN, g.RoleName = p.RoleArn, p.RoleName
				}
			}
			result = append(result, g)
		}
		return &result, nil
	})
	if err != nil {
		return nil, err
	}
	return *guests, nil
}

func (s *Service) ExecManaged(ctx context.Context, g ManagedGuest, command ...string) ([]byte, error) {
	r, ok := s.options.Runtime.(interface {
		Exec(context.Context, string, ...string) ([]byte, error)
	})
	if !ok || g.Container == "" {
		return nil, fault("IncorrectInstanceState", "Instance %s has no running container.", g.ID)
	}
	return r.Exec(ctx, g.Container, command...)
}

func (s *Service) StreamManaged(ctx context.Context, g ManagedGuest, stdin io.Reader, stdout io.Writer, command ...string) error {
	r, ok := s.options.Runtime.(interface {
		ExecStream(context.Context, string, io.Reader, io.Writer, ...string) error
	})
	if !ok || g.Container == "" {
		return fault("IncorrectInstanceState", "Instance %s has no running container.", g.ID)
	}
	return r.ExecStream(ctx, g.Container, stdin, stdout, command...)
}

func (s *Service) ExecManagedOutput(ctx context.Context, g ManagedGuest, command ...string) ([]byte, []byte, error) {
	r, ok := s.options.Runtime.(interface {
		ExecOutput(context.Context, string, ...string) ([]byte, []byte, error)
	})
	if ok && g.Container != "" {
		return r.ExecOutput(ctx, g.Container, command...)
	}
	out, err := s.ExecManaged(ctx, g, command...)
	return out, nil, err
}

func (s *Service) TerminalManaged(ctx context.Context, g ManagedGuest, stdin io.Reader, stdout io.Writer, command ...string) error {
	r, ok := s.options.Runtime.(interface {
		ExecTerminal(context.Context, string, io.Reader, io.Writer, ...string) error
	})
	if ok && g.Container != "" {
		return r.ExecTerminal(ctx, g.Container, stdin, stdout, command...)
	}
	return s.StreamManaged(ctx, g, stdin, stdout, command...)
}
