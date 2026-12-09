package edge

import (
	"net/http"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	signature "github.com/6cclab/stackyard/pkg/aws/sigv4"
)

// VerifyEKSToken verifies a reconstructed, presigned STS request even when
// signature verification on the HTTP edge is off.
func (e *Edge) VerifyEKSToken(r *http.Request, now time.Time) (protocol.Caller, error) {
	c, id, issued := e.resolve(r)
	credential := signature.Credential{Secret: id.Secret, Token: id.SessionToken, Expires: id.Expires}
	if !issued {
		if c.AccessKey != "test" && !awslocal.ValidAccount(c.AccessKey) {
			return protocol.Caller{}, protocol.Errorf(403, "InvalidClientTokenId", "The security token included in the request is invalid.")
		}
		credential.Secret = "test"
	}
	if failure := signature.Verify(r, "sts", credential, now); failure != nil {
		return protocol.Caller{}, failure
	}
	return c, nil
}
