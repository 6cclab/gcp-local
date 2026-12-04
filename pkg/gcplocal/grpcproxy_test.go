package gcplocal

import (
	"net/http"
	"testing"
)

func TestGRPCTrailersOnly(t *testing.T) {
	res := &http.Response{Header: http.Header{"Content-Type": {"application/grpc"}, "Grpc-Status": {"6"}, "Grpc-Message": {"entity already exists"}, "X-Other": {"kept"}}}
	GRPCTrailersOnly(res)
	if res.Header.Get("Grpc-Status") != "" || res.Header.Get("Grpc-Message") != "" || res.Header.Get("X-Other") != "kept" {
		t.Errorf("headers: %v", res.Header)
	}
	if res.Trailer.Get("Grpc-Status") != "6" || res.Trailer.Get("Grpc-Message") != "entity already exists" {
		t.Errorf("trailers: %v", res.Trailer)
	}

	// A normal answer (status in the trailers) and a REST answer are left alone.
	for _, h := range []http.Header{{"Content-Type": {"application/grpc"}}, {"Content-Type": {"application/json"}, "Grpc-Status": {"6"}}} {
		res := &http.Response{Header: h.Clone()}
		GRPCTrailersOnly(res)
		if res.Trailer != nil || len(res.Header) != len(h) {
			t.Errorf("changed %v: %v %v", h, res.Header, res.Trailer)
		}
	}
}
