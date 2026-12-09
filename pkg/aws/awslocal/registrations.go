package awslocal

import (
	"context"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type TargetRegistration struct {
	Group, ID   string
	Port        int
	BackendHost string
	BackendPort int
}

// TargetRegistrar replaces the registrations owned by one service resource.
type TargetRegistrar func(context.Context, protocol.Caller, string, []TargetRegistration) (time.Time, error)
