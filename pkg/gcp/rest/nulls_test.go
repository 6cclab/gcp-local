package rest

import (
	"encoding/json"
	"testing"

	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// The Google provider (6.x) sends "nodeAffinities": [null] in every
// google_compute_instance, and Google's JSON transcoding takes it.
func TestDropNullElements(t *testing.T) {
	in := `{"name":"vm","scheduling":{"nodeAffinities":[null],"onHostMaintenance":"MIGRATE"},"tags":{"items":["a",null,"b"]},"labels":{"k":"v"}}`
	out, err := dropNullElements([]byte(in), (&computepb.Instance{}).ProtoReflect().Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	vm := &computepb.Instance{}
	if err := protojson.Unmarshal(out, vm); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if vm.GetName() != "vm" || len(vm.GetScheduling().GetNodeAffinities()) != 0 || vm.GetScheduling().GetOnHostMaintenance() != "MIGRATE" ||
		len(vm.GetTags().GetItems()) != 2 || vm.GetLabels()["k"] != "v" {
		t.Fatalf("decoded %v from %s", vm, out)
	}

	// In a google.protobuf.Value list, null is a value and stays.
	s := `{"list":[1,null,{"nested":[null]}]}`
	out, err = dropNullElements([]byte(s), (&structpb.Struct{}).ProtoReflect().Descriptor())
	if err != nil {
		t.Fatal(err)
	}
	var back, want any
	json.Unmarshal(out, &back)
	json.Unmarshal([]byte(s), &want)
	if b, _ := json.Marshal(back); string(b) != mustJSON(want) {
		t.Fatalf("struct changed: %s", out)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestNullElementsInRequest(t *testing.T) {
	h, f := newHandler(t)
	code, body := do(h, "PUT", "/v1/projects/p1/topics/t1", `{"messageStoragePolicy":{"allowedPersistenceRegions":[null,"us-central1"]}}`)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if got := f.last.(*pubsubpb.Topic).GetMessageStoragePolicy().GetAllowedPersistenceRegions(); len(got) != 1 || got[0] != "us-central1" {
		t.Fatalf("regions %v", got)
	}
}
