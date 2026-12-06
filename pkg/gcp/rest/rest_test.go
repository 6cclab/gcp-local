package rest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// fakePublisher records the last request it got.
type fakePublisher struct {
	pubsubpb.UnimplementedPublisherServer
	last proto.Message
}

func (f *fakePublisher) CreateTopic(_ context.Context, t *pubsubpb.Topic) (*pubsubpb.Topic, error) {
	f.last = t
	return t, nil
}

func (f *fakePublisher) UpdateTopic(_ context.Context, r *pubsubpb.UpdateTopicRequest) (*pubsubpb.Topic, error) {
	f.last = r
	return r.GetTopic(), nil
}

func (f *fakePublisher) Publish(_ context.Context, r *pubsubpb.PublishRequest) (*pubsubpb.PublishResponse, error) {
	f.last = r
	return &pubsubpb.PublishResponse{MessageIds: []string{"1"}}, nil
}

func (f *fakePublisher) ListTopics(_ context.Context, r *pubsubpb.ListTopicsRequest) (*pubsubpb.ListTopicsResponse, error) {
	f.last = r
	return &pubsubpb.ListTopicsResponse{}, nil
}

func (f *fakePublisher) GetTopic(_ context.Context, r *pubsubpb.GetTopicRequest) (*pubsubpb.Topic, error) {
	return nil, status.Errorf(codes.NotFound, "Resource not found (resource=%s).", r.GetTopic())
}

func newHandler(t *testing.T) (*Handler, *fakePublisher) {
	f := &fakePublisher{}
	h := &Handler{}
	if err := h.Register(pubsubpb.File_google_pubsub_v1_pubsub_proto.Services().ByName("Publisher"), f); err != nil {
		t.Fatal(err)
	}
	return h, f
}

func do(h http.Handler, method, target, body string) (int, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

func TestTranscoding(t *testing.T) {
	h, f := newHandler(t)

	// Path variable plus a "*" body.
	code, body := do(h, "PUT", "/v1/projects/p1/topics/t1", `{"labels":{"team":"web"},"name":"ignored"}`)
	got := f.last.(*pubsubpb.Topic)
	if code != 200 || got.GetName() != "projects/p1/topics/t1" || got.GetLabels()["team"] != "web" {
		t.Errorf("create: %d %s %v", code, body, got)
	}
	if !strings.Contains(body, `"name":"projects/p1/topics/t1"`) {
		t.Errorf("response JSON: %s", body)
	}

	// A nested path field (topic.name) with a body.
	do(h, "PATCH", "/v1/projects/p1/topics/t1", `{"topic":{"labels":{"a":"b"}},"updateMask":"labels"}`)
	upd := f.last.(*pubsubpb.UpdateTopicRequest)
	if upd.GetTopic().GetName() != "projects/p1/topics/t1" || upd.GetUpdateMask().GetPaths()[0] != "labels" {
		t.Errorf("update: %v", upd)
	}

	// A custom verb.
	code, body = do(h, "POST", "/v1/projects/p1/topics/t1:publish", `{"messages":[{"data":"aGk="}]}`)
	pub := f.last.(*pubsubpb.PublishRequest)
	if code != 200 || pub.GetTopic() != "projects/p1/topics/t1" || string(pub.GetMessages()[0].GetData()) != "hi" || !strings.Contains(body, `"messageIds":["1"]`) {
		t.Errorf("publish: %d %s %v", code, body, pub)
	}

	// Query parameters, by proto or JSON name; transport parameters are ignored.
	do(h, "GET", "/v1/projects/p1/topics?pageSize=2&page_token=abc&alt=json&prettyPrint=false&fields=topics%2Fname&quotaUser=x", "")
	list := f.last.(*pubsubpb.ListTopicsRequest)
	if list.GetProject() != "projects/p1" || list.GetPageSize() != 2 || list.GetPageToken() != "abc" {
		t.Errorf("list: %v", list)
	}
}

func TestTranscodingErrors(t *testing.T) {
	h, _ := newHandler(t)
	tests := []struct {
		method, target, body string
		code                 int
		status               string
	}{
		{"GET", "/v1/projects/p1/topics/missing", "", 404, "NOT_FOUND"},
		{"POST", "/v1/projects/p1/topics/t1", "", 501, "UNIMPLEMENTED"}, // path matches, method doesn't
		{"GET", "/v1/projects/p1/schemas", "", 501, "UNIMPLEMENTED"},    // an API that isn't registered
		{"PUT", "/v1/projects/p1/topics/t1", "{not json", 400, "INVALID_ARGUMENT"},
		{"GET", "/v1/projects/p1/topics?pageSize=many", "", 400, "INVALID_ARGUMENT"},
		{"GET", "/v1/projects/p1/topics?bogus=1", "", 400, "INVALID_ARGUMENT"},
	}
	for _, tt := range tests {
		code, body := do(h, tt.method, tt.target, tt.body)
		var e struct {
			Error struct {
				Code   int
				Status string
			}
		}
		json.Unmarshal([]byte(body), &e)
		if code != tt.code || e.Error.Code != tt.code || e.Error.Status != tt.status {
			t.Errorf("%s %s: %d %s", tt.method, tt.target, code, body)
		}
	}
}

func TestParseTemplate(t *testing.T) {
	segs, verb, err := parseTemplate("/v1/{name=projects/*/topics/*}:publish")
	if err != nil || verb != "publish" || len(segs) != 2 || segs[0].literal != "v1" || segs[1].field != "name" || len(segs[1].pattern) != 4 {
		t.Fatalf("got %+v %q %v", segs, verb, err)
	}
	segs, _, _ = parseTemplate("/v1/{parent=projects/*}/secrets/{secret}")
	if len(segs) != 4 || segs[3].field != "secret" || segs[3].pattern[0] != "*" {
		t.Fatalf("got %+v", segs)
	}
	rt := &route{segments: []segment{{literal: "v1"}, {field: "name", pattern: []string{"files", "**"}}}}
	if vars, ok := rt.match([]string{"v1", "files", "a", "b"}, ""); !ok || vars["name"] != "files/a/b" {
		t.Fatalf("** match: %v %v", vars, ok)
	}
}

// "**" matches one or more segments, so a collection path goes to the list
// route rather than reading as a resource name with an empty tail.
func TestDoubleWildcardNeedsASegment(t *testing.T) {
	segs, _, err := parseTemplate("/v2/{name=projects/*/buckets/*/folders/**}")
	if err != nil {
		t.Fatal(err)
	}
	get := &route{segments: segs}
	if vars, ok := get.match([]string{"v2", "projects", "_", "buckets", "b", "folders", "a", "b"}, ""); !ok || vars["name"] != "projects/_/buckets/b/folders/a/b" {
		t.Errorf("folder: %v %v", vars, ok)
	}
	if vars, ok := get.match([]string{"v2", "projects", "_", "buckets", "b", "folders"}, ""); ok {
		t.Errorf("collection matched as a folder: %v", vars)
	}
}
