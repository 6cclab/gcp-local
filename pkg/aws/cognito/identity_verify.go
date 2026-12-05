package cognito

import (
	"context"
	"errors"

	"github.com/golang-jwt/jwt/v5"
)

// VerifyOpenIDToken checks an identity pool token against the issuing account's key.
func (i *Identity) VerifyOpenIDToken(ctx context.Context, account, token string) error {
	sc, err := i.idp.scopeFor(account)
	if err != nil {
		return err
	}
	record, err := getObj[identityKey](ctx, sc.db, "identity", "key", "default")
	if err != nil {
		return err
	}
	if record == nil {
		return errors.New("identity pool signing key unavailable")
	}
	key, err := parseKey(record.DER)
	if err != nil {
		return err
	}
	claims, err := verifyJWT(&key.PublicKey, record.KID, token)
	if err != nil {
		return err
	}
	if claims["iss"] != "cognito-identity.amazonaws.com" {
		return errors.New("invalid identity pool issuer")
	}
	sub, _ := claims["sub"].(string)
	aud, _ := claims["aud"].(string)
	identity, pool, err := findObj[identityRecord](ctx, sc.db, "identity", sub)
	if err != nil {
		return err
	}
	if identity == nil || pool == "" || aud != pool {
		return errors.New("invalid identity pool audience")
	}
	exp, ok := claimNumber(claims, "exp")
	if !ok || i.idp.now().Unix() >= exp {
		return jwt.ErrTokenExpired
	}
	return nil
}
