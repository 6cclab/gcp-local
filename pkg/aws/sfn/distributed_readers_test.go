package sfn_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/parquet-go/parquet-go"
)

type parquetRow struct {
	ID    int64   `parquet:"id"`
	Name  string  `parquet:"name"`
	Price float64 `parquet:"price"`
	OK    bool    `parquet:"ok"`
}

func parquetFile(t *testing.T, rows ...parquetRow) string {
	t.Helper()
	var out bytes.Buffer
	if err := parquet.Write(&out, rows); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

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

func TestDistributedMapReadsParquet(t *testing.T) {
	e := setup(t, nil)
	e.bucket(t, "lake", map[string]string{
		"rows.parquet": parquetFile(t, parquetRow{1, "ada", 1.5, true}, parquetRow{2, "grace", 2, false}, parquetRow{3, "linus", 3.25, true}),
	})
	arn := e.create(t, "parquet", `{"StartAt":"Map","States":{"Map":{"Type":"Map",
 "ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"PARQUET","MaxItems":2},"Parameters":{"Bucket":"lake","Key":"rows.parquet"}},
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"Pass","States":{"Pass":{"Type":"Pass","End":true}}},"End":true}}}`, types.StateMachineTypeStandard)
	out := e.complete(t, e.start(t, arn, `{}`))
	want := `[{"id":1,"name":"ada","ok":true,"price":1.5},{"id":2,"name":"grace","ok":false,"price":2}]`
	if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != want {
		t.Fatalf("execution = %s (%s %s), output %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause), aws.ToString(out.Output))
	}

	e.bucket(t, "lake-broken", map[string]string{"bad.parquet": "not parquet"})
	arn = e.create(t, "parquet-broken", `{"StartAt":"Map","States":{"Map":{"Type":"Map",
 "ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"PARQUET"},"Parameters":{"Bucket":"lake-broken","Key":"bad.parquet"}},
 "ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"Pass","States":{"Pass":{"Type":"Pass","End":true}}},"End":true}}}`, types.StateMachineTypeStandard)
	out = e.complete(t, e.start(t, arn, `{}`))
	if out.Status != types.ExecutionStatusFailed || aws.ToString(out.Error) != "States.ItemReaderFailed" || !strings.Contains(aws.ToString(out.Cause), "Parquet") {
		t.Fatalf("broken parquet = %s, %s: %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause))
	}
}

func TestDistributedMapReadsAnAthenaManifest(t *testing.T) {
	e := setup(t, nil)
	e.bucket(t, "athena-results", map[string]string{
		"q1/part-0.csv":     "id,name\n1,ada\n2,grace\n",
		"q1/part-1.csv":     "id,name\n3,linus\n",
		"q1/manifest.csv":   "s3://athena-results/q1/part-0.csv\ns3://athena-results/q1/part-1.csv\n",
		"q2/part-0.parquet": parquetFile(t, parquetRow{7, "seven", 7.5, true}),
		"q2/manifest.csv":   "s3://athena-results/q2/part-0.parquet\n",
		"q3/manifest.csv":   "not a uri\n",
	})
	child := `"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"Pass","States":{"Pass":{"Type":"Pass","End":true}}}`
	reader := func(config, key string) string {
		return `"ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":` + config + `,"Parameters":{"Bucket":"athena-results","Key":"` + key + `"}},` + child
	}
	for name, tc := range map[string]struct{ state, want string }{
		"two csv files": {
			reader(`{"InputType":"MANIFEST","ManifestType":"ATHENA_DATA","CSVHeaderLocation":"FIRST_ROW"}`, "q1/manifest.csv"),
			`[{"id":"1","name":"ada"},{"id":"2","name":"grace"},{"id":"3","name":"linus"}]`,
		},
		"csv with the header given": {
			reader(`{"InputType":"CSV","ManifestType":"ATHENA_DATA","CSVHeaderLocation":"GIVEN","CSVHeaders":["n","who"]}`, "q1/manifest.csv"),
			`[{"n":"id","who":"name"},{"n":"1","who":"ada"},{"n":"2","who":"grace"},{"n":"id","who":"name"},{"n":"3","who":"linus"}]`,
		},
		"parquet file": {
			reader(`{"InputType":"PARQUET","ManifestType":"ATHENA_DATA"}`, "q2/manifest.csv"),
			`[{"id":7,"name":"seven","ok":true,"price":7.5}]`,
		},
		"parquet found by its name": {
			reader(`{"InputType":"MANIFEST","ManifestType":"ATHENA_DATA"}`, "q2/manifest.csv"),
			`[{"id":7,"name":"seven","ok":true,"price":7.5}]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			arn := e.create(t, "athena-"+strings.NewReplacer(" ", "-").Replace(name), `{"StartAt":"Map","States":{"Map":{"Type":"Map",`+tc.state+`,"End":true}}}`, types.StateMachineTypeStandard)
			out := e.complete(t, e.start(t, arn, `{}`))
			if out.Status != types.ExecutionStatusSucceeded || aws.ToString(out.Output) != tc.want {
				t.Fatalf("execution = %s (%s %s), output %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause), aws.ToString(out.Output))
			}
		})
	}
	arn := e.create(t, "athena-bad-manifest", `{"StartAt":"Map","States":{"Map":{"Type":"Map",`+reader(`{"InputType":"MANIFEST","ManifestType":"ATHENA_DATA"}`, "q3/manifest.csv")+`,"End":true}}}`, types.StateMachineTypeStandard)
	out := e.complete(t, e.start(t, arn, `{}`))
	if out.Status != types.ExecutionStatusFailed || aws.ToString(out.Error) != "States.ItemReaderFailed" || !strings.Contains(aws.ToString(out.Cause), "Line 1 of the Athena manifest") {
		t.Fatalf("bad manifest = %s, %s: %s", out.Status, aws.ToString(out.Error), aws.ToString(out.Cause))
	}
}
