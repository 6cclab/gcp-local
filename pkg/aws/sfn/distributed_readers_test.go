package sfn_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
)

func TestDistributedMapItemReaders(t *testing.T) {
	e := setup(t, nil)
	e.bucket(t, "readers", map[string]string{
		"lines.jsonl":  "{\"n\":1}\n{\"n\":2}\n{\"n\":3}\n",
		"nested.json":  `{"data":{"rows":[{"n":10},{"n":20}]}}`,
		"parts/a.json": `[{"n":100},{"n":200}]`,
		"parts/b.json": `[{"n":300}]`,
	})
	child := `"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"Pass","States":{"Pass":{"Type":"Pass","End":true}}}`
	for name, tc := range map[string]struct{ state, want string }{
		"jsonl with a limit": {
			`"ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"JSONL","MaxItems":2},"Parameters":{"Bucket":"readers","Key":"lines.jsonl"}},` + child,
			`[{"n":1},{"n":2}]`,
		},
		"json with a pointer": {
			`"ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"JSON","ItemsPointer":"/data/rows"},"Parameters":{"Bucket":"readers","Key":"nested.json"}},` + child,
			`[{"n":10},{"n":20}]`,
		},
		"objects loaded and flattened": {
			`"ItemReader":{"Resource":"arn:aws:states:::s3:listObjectsV2","ReaderConfig":{"InputType":"JSON","Transformation":"LOAD_AND_FLATTEN"},"Parameters":{"Bucket":"readers","Prefix":"parts/"}},` + child,
			`[{"n":100},{"n":200},{"n":300}]`,
		},
		"results flattened in the output": {
			`"ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"JSON","ItemsPointer":"/data/rows"},"Parameters":{"Bucket":"readers","Key":"nested.json"}},
			 "ItemBatcher":{"MaxItemsPerBatch":1},"ResultWriter":{"WriterConfig":{"Transformation":"FLATTEN","OutputType":"JSON"}},
			 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"Pass","States":{"Pass":{"Type":"Pass","Parameters":{"count.$":"States.ArrayLength($.Items)"},"ResultPath":"$.out","OutputPath":"$.out.count","End":true}}}`,
			`[1,1]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			arn := e.create(t, "readers-"+strings.NewReplacer(" ", "-").Replace(name), `{"StartAt":"Map","States":{"Map":{"Type":"Map",`+tc.state+`,"End":true}}}`, types.StateMachineTypeStandard)
			out := e.complete(t, e.start(t, arn, `{}`))
			if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != tc.want {
				t.Fatalf("execution = %s (%s %s), output %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause), aws.ToString(out.Output))
			}
		})
	}
}

func TestDistributedMapReportsAnUnreadableSource(t *testing.T) {
	e := setup(t, nil)
	e.bucket(t, "broken", map[string]string{"bad.jsonl": "{\"n\":1}\nnot json\n"})
	arn := e.create(t, "unreadable", `{"StartAt":"Map","States":{"Map":{"Type":"Map",
 "ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"JSONL"},"Parameters":{"Bucket":"broken","Key":"bad.jsonl"}},
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"Pass","States":{"Pass":{"Type":"Pass","End":true}}},"End":true}}}`, types.StateMachineTypeStandard)
	out := e.complete(t, e.start(t, arn, `{}`))
	if out.Status != types.ExecutionStatusFailed || aws.ToString(out.Error) != "States.ItemReaderFailed" || !strings.Contains(aws.ToString(out.Cause), "Line 2") {
		t.Fatalf("execution = %s, %s: %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause))
	}
	arn = e.create(t, "missing-object", `{"StartAt":"Map","States":{"Map":{"Type":"Map",
 "ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"JSON"},"Parameters":{"Bucket":"broken","Key":"absent.json"}},
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"Pass","States":{"Pass":{"Type":"Pass","End":true}}},"End":true}}}`, types.StateMachineTypeStandard)
	out = e.complete(t, e.start(t, arn, `{}`))
	if out.Status != types.ExecutionStatusFailed || aws.ToString(out.Error) != "States.ItemReaderFailed" || !strings.Contains(aws.ToString(out.Cause), "NoSuchKey") {
		t.Fatalf("missing object = %s, %s: %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause))
	}
}
