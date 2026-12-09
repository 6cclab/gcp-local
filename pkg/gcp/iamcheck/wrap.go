package iamcheck

import (
	"bytes"
	"io"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

type apiHintKey struct{}

// WrapAPI is Wrap for a service whose handler also serves the IAM policy
// methods of google.iam.v1.IAMPolicy (one service for every API): prefix is
// the permission prefix of the API ("spanner", "cloudfunctions"), which says
// whose permissions they need.
func (g *Guard) WrapAPI(next http.Handler, prefix string) http.Handler {
	return g.wrap(next, nil, prefix)
}

// Routes returns the REST routes of proto services, without implementations,
// for WrapRoutes.
func Routes(services ...protoreflect.ServiceDescriptor) (*rest.Handler, error) {
	h := &rest.Handler{}
	for _, sd := range services {
		if err := h.AddRoutes(sd); err != nil {
			return nil, err
		}
	}
	return h, nil
}

// WrapRoutes is WrapAPI for a service that passes REST requests to an
// emulator (Firestore's documents, Spanner's sessions): routes, made from the
// services' proto annotations, say which method a request is, and the
// guard checks it as it would the gRPC call. A request no route matches (the
// emulator's own API) is passed on unchecked.
func (g *Guard) WrapRoutes(next http.Handler, prefix string, routes *rest.Handler) http.Handler {
	return g.wrap(next, g.checkRoutes(routes), prefix)
}

// maxRESTBody is the largest REST request body read to decode the request.
const maxRESTBody = 16 << 20

func (g *Guard) checkRoutes(routes *rest.Handler) func(Principal, *http.Request) error {
	return func(p Principal, r *http.Request) error {
		if p.Admin && g.opts.ServiceEnabled == nil {
			return nil
		}
		var body []byte
		if r.Body != nil {
			var err error
			if body, err = io.ReadAll(io.LimitReader(r.Body, maxRESTBody+1)); err != nil {
				return nil // the service rejects it
			}
			r.Body = readCloser{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
			if len(body) > maxRESTBody {
				return &Error{Principal: p, message: "gcp-local checks IAM on requests under 16 MB only."}
			}
		}
		probe := r.Clone(r.Context())
		probe.Body = io.NopCloser(bytes.NewReader(body))
		method, in, matched, err := routes.Match(probe)
		if !matched || err != nil {
			return nil
		}
		err = g.Authorize(r.Context(), method, in)
		if len(status.Convert(err).Details()) > 0 {
			return err
		}
		if denied := g.authorizeError(p, err); denied != nil {
			return denied
		}
		return nil
	}
}

// authorizeError turns an Authorize result into an Error.
func (g *Guard) authorizeError(p Principal, err error) *Error {
	if err == nil {
		return nil
	}
	st, _ := status.FromError(err)
	return &Error{Unauthenticated: st.Code() == codes.Unauthenticated, Principal: p, message: st.Message()}
}

// hintedIAM is the Method of a google.iam.v1.IAMPolicy method for the API
// with this permission prefix.
func hintedIAM(prefix, fullMethod string) (Method, bool) {
	_, name, _ := splitMethod(fullMethod)
	for _, a := range apis {
		if a.prefix == prefix && len(a.iam) > 0 && name != "TestIamPermissions" {
			by := map[string]string{}
			for collection, p := range a.iam {
				by[collection] = p + "." + lowerFirst(name)
			}
			return Method{Collections: a.collections, ByCollection: by}, true
		}
	}
	return lookup(fullMethod)
}
