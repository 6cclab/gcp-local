package gcplocal

import (
	"net/http"
	"strings"
)

// GRPCTrailersOnly makes a proxied trailers-only gRPC answer (an error sent
// as headers alone, with grpc-status among them) into headers and
// trailers. httputil.ReverseProxy copies grpc-status as an ordinary header
// and, when it flushes before the handler returns, ends the stream with no
// trailers: the client then fails with "server closed the stream without
// sending trailers" instead of the emulator's error. Use it as, or in, a
// ReverseProxy's ModifyResponse.
func GRPCTrailersOnly(res *http.Response) {
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/grpc") || res.Header.Get("Grpc-Status") == "" {
		return
	}
	if res.Trailer == nil {
		res.Trailer = http.Header{}
	}
	for _, k := range []string{"Grpc-Status", "Grpc-Message", "Grpc-Status-Details-Bin"} {
		if v := res.Header.Values(k); len(v) > 0 {
			res.Trailer[k] = v
			res.Header.Del(k)
		}
	}
}
