package lambda

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) SetDestinationTargets(targets *awslocal.Targets) {
	s.destinationTargets = targets
}

func (s *Service) deliverInvocation(ctx context.Context, ref functionRef, id string, payload json.RawMessage, output doc, failure error) {
	db, err := s.store(protocol.Caller{Account: ref.account, Region: ref.region})
	if err != nil {
		return
	}
	qualifier := ref.qualifier
	if qualifier == "" {
		qualifier = "$LATEST"
	}
	config, err := db.get("invoke-config", ref.name, qualifier)
	if err != nil {
		return
	}
	outcome, condition := "OnSuccess", "Success"
	response := doc{"statusCode": output["StatusCode"], "executedVersion": output["ExecutedVersion"]}
	responsePayload := output["Payload"]
	if failure != nil || output.str("FunctionError") != "" {
		outcome, condition = "OnFailure", "RetriesExhausted"
		response["functionError"] = "Unhandled"
		if failure != nil {
			responsePayload = doc{"errorMessage": failure.Error()}
		}
	}
	target := config.obj("DestinationConfig").obj(outcome).str("Destination")
	if target == "" || target == ref.arn() {
		return
	}
	body, err := json.Marshal(doc{
		"version": "1.0", "timestamp": s.opts.Now().UTC().Format(time.RFC3339),
		"requestContext": doc{"requestId": id, "functionArn": ref.arn(), "condition": condition, "approximateInvokeCount": 1},
		"requestPayload": payload, "responseContext": response, "responsePayload": responsePayload,
	})
	if err == nil {
		err = s.destinationTargets.Send(ctx, target, awslocal.Message{Body: body, Source: ref.arn(), SourceAccount: ref.account})
	}
	if err != nil {
		log.Printf("lambda: delivery to %s failed: %v", target, err)
	}
}
