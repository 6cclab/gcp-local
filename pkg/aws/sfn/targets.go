package sfn

import (
	"context"
	"encoding/json"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Receive starts a workflow from a delivery authorized by the target router.
func (s *Service) Receive(ctx context.Context, arn string, message awslocal.Message) error {
	target, err := awslocal.ParseARN(arn)
	if err != nil {
		return err
	}
	input, err := json.Marshal(document{"stateMachineArn": arn, "input": string(message.Body)})
	if err != nil {
		return err
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Region: target.Region, Account: target.Account})
	_, err = s.table.CallJSON(ctx, "StartExecution", input)
	return err
}
