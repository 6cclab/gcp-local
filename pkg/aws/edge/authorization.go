package edge

import (
	"net/http"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (e *Edge) SetAuthorizer(authorizer func(*http.Request, string) protocol.Authorizer) {
	e.authorizer = authorizer
}
