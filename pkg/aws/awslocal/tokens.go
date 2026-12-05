package awslocal

import "context"

// TokenVerifier checks JWTs issued by a local identity provider: Cognito user pools.
// The Cognito service implements it and is provided to the stack as "cognito-idp".
type TokenVerifier interface {
	// VerifyToken checks token's RS256 signature against the key of the user pool poolARN
	// names, that its iss names that pool, and that it hasn't expired on the service
	// clock. It returns the token's claims. Callers check token_use, aud, client_id and
	// scope themselves.
	VerifyToken(ctx context.Context, poolARN, token string) (map[string]any, error)
}
