package edge

import (
	"net/http"

	"gcp-local/pkg/aws/protocol"
)

func (e *Edge) SetAuthorizer(authorizer func(*http.Request, string) protocol.Authorizer) {
	e.authorizer = authorizer
}
