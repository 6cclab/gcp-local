package agent

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// HTTPHandler serves srv over the Model Context Protocol's streamable HTTP
// transport, so a running stack serves agents without a process of their
// own. It's stateless: each call stands alone, there are no long-lived
// streams to hold up a shutdown, and an agent keeps working across a
// restart. The SDK refuses a localhost request whose Host header names
// another host (DNS rebinding); cross-origin protection refuses a web page's
// request, so a site you visit can't call reset.
func HTTPHandler(srv *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless:             true,
		JSONResponse:          true,
		CrossOriginProtection: http.NewCrossOriginProtection(),
	})
}
