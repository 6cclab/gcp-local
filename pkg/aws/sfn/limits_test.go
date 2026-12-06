package sfn_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
)

func TestOversizedStateOutputFailsTheExecution(t *testing.T) {
	e := setup(t, nil)
	big := strings.Repeat("x", 262144)
	// Catch with States.ALL does not catch States.DataLimitExceeded.
	arn := e.create(t, "oversized", `{"StartAt":"Big","States":{
 "Big":{"Type":"Pass","Result":"`+big+`","Catch":[{"ErrorEquals":["States.ALL"],"Next":"Caught"}],"Next":"Done"},
 "Caught":{"Type":"Succeed"},"Done":{"Type":"Succeed"}}}`, types.StateMachineTypeStandard)
	out := e.complete(t, e.start(t, arn, `{}`))
	if out.Status != types.ExecutionStatusFailed || aws.ToString(out.Error) != "States.DataLimitExceeded" || !strings.Contains(aws.ToString(out.Cause), "'Big'") {
		t.Fatalf("execution = %s, %s: %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause))
	}
}

func TestDistributedMapItemOverTheInputLimit(t *testing.T) {
	e := setup(t, nil)
	e.bucket(t, "items", map[string]string{"big.jsonl": "{\"n\":1}\n{\"text\":\"" + strings.Repeat("y", 262144) + "\"}\n"})
	arn := e.create(t, "big-item", `{"StartAt":"Map","States":{"Map":{"Type":"Map",
 "ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"JSONL"},"Parameters":{"Bucket":"items","Key":"big.jsonl"}},
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"Pass","States":{"Pass":{"Type":"Pass","End":true}}},"End":true}}}`, types.StateMachineTypeStandard)
	out := e.complete(t, e.start(t, arn, `{}`))
	if out.Status != types.ExecutionStatusFailed || aws.ToString(out.Error) != "States.DataLimitExceeded" || !strings.Contains(aws.ToString(out.Cause), "child workflow 1 of the Map state 'Map'") {
		t.Fatalf("execution = %s, %s: %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause))
	}
}

func TestDistributedMapOutputOverTheLimit(t *testing.T) {
	e := setup(t, nil)
	// Three children each return 100,000 bytes, so the Map state's output is over 256 KiB.
	e.bucket(t, "outputs", map[string]string{"items.json": `["` + strings.Repeat("a", 100000) + `","` + strings.Repeat("b", 100000) + `","` + strings.Repeat("c", 100000) + `"]`})
	arn := e.create(t, "big-output", `{"StartAt":"Map","States":{"Map":{"Type":"Map",
 "ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"JSON"},"Parameters":{"Bucket":"outputs","Key":"items.json"}},
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"Pass","States":{"Pass":{"Type":"Pass","End":true}}},"End":true}}}`, types.StateMachineTypeStandard)
	out := e.complete(t, e.start(t, arn, `{}`))
	if out.Status != types.ExecutionStatusFailed || aws.ToString(out.Error) != "States.DataLimitExceeded" {
		t.Fatalf("execution = %s, %s: %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause))
	}
}
