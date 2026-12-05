package apigateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// signLocal signs an in-process call to another aws-local service as the
// account's root: the account id is the access key and its secret is "test",
// so the call passes the edge's signature check when that's turned on.
func signLocal(ctx context.Context, req *http.Request, body []byte, account, region, service string, at time.Time) error {
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payload)
	return v4.NewSigner().SignHTTP(ctx, aws.Credentials{AccessKeyID: account, SecretAccessKey: "test"}, req, payload, service, region, at)
}
