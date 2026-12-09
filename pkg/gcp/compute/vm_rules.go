package compute

import (
	"net/http"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

const (
	vmProvisioning  = "PROVISIONING"
	vmStaging       = "STAGING"
	vmRunning       = "RUNNING"
	vmStopping      = "STOPPING"
	vmTerminated    = "TERMINATED"
	vmSuspending    = "SUSPENDING"
	vmSuspended     = "SUSPENDED"
	vmStageDuration = 100 * time.Millisecond
)

func nextVMStatus(state string) string {
	switch state {
	case vmProvisioning:
		return vmStaging
	case vmStaging:
		return vmRunning
	case vmStopping:
		return vmTerminated
	case vmSuspending:
		return vmSuspended
	default:
		return state
	}
}

func advanceVM(state string, since, now time.Time) (string, time.Time) {
	for next := nextVMStatus(state); next != state && !now.Before(since.Add(vmStageDuration)); next = nextVMStatus(state) {
		state, since = next, since.Add(vmStageDuration)
	}
	return state, since
}

func requestVMState(state, action string) (string, error) {
	switch action {
	case "start":
		if state == vmTerminated {
			return vmProvisioning, nil
		}
	case "stop":
		if state == vmRunning || state == vmSuspended {
			return vmStopping, nil
		}
		if state == vmTerminated || state == vmStopping {
			return state, nil
		}
	case "reset":
		if state == vmRunning {
			return vmStaging, nil
		}
	case "suspend":
		if state == vmRunning {
			return vmSuspending, nil
		}
	case "resume":
		if state == vmSuspended {
			return vmStaging, nil
		}
	}
	return state, status.Errorf(codes.FailedPrecondition, "The instance cannot %s while it is %s.", action, state)
}

func metadataDefaults(m *computepb.Metadata) {
	m.Kind = proto.String("compute#metadata")
	m.Fingerprint = proto.String(fingerprint(m))
}

func tagDefaults(tags *computepb.Tags) {
	tags.Fingerprint = proto.String(fingerprint(tags))
}

func labelsFingerprint(labels map[string]string) string {
	return fingerprint(&computepb.Disk{Labels: labels})
}

func checkVMFingerprint(current, supplied string) error {
	if current != supplied {
		return &rest.HTTPError{
			Status: status.New(codes.FailedPrecondition, "Supplied fingerprint does not match current metadata fingerprint."),
			Code:   http.StatusPreconditionFailed,
			Reason: "conditionNotMet",
		}
	}
	return nil
}
