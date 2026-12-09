package kms

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// grantMatches reports whether a grant lets the principal do the operation
// ("Decrypt", "GenerateDataKey", ...) on its key, for a request carrying
// the given encryption context. A grant needs no key policy or IAM
// statement. Its constraints apply to every operation: a request without an
// encryption context fails a constraint that names one.
//
// RetireGrant is the exception: the grant's retiring principal may retire
// it, and so may a grantee whose grant lists RetireGrant. grantID is the
// grant the request names; it limits RetireGrant to that grant.
func grantMatches(g grantRec, principals []string, operation string, encryptionContext map[string]string, grantID string) bool {
	if operation == "RetireGrant" {
		if grantID != "" && g.GrantId != grantID {
			return false
		}
		if g.RetiringPrincipal != "" && slices.Contains(principals, g.RetiringPrincipal) {
			return true
		}
	}
	if !slices.Contains(g.Operations, operation) || !slices.Contains(principals, g.GranteePrincipal) {
		return false
	}
	return constraintsHold(g.Constraints, encryptionContext)
}

// constraintsHold applies a grant's EncryptionContextEquals and
// EncryptionContextSubset constraints to a request's encryption context.
func constraintsHold(constraints map[string]any, have map[string]string) bool {
	if want, ok := stringMap(constraints["EncryptionContextEquals"]); ok {
		if len(want) != len(have) {
			return false
		}
		for k, v := range want {
			if got, ok := have[k]; !ok || got != v {
				return false
			}
		}
	}
	if want, ok := stringMap(constraints["EncryptionContextSubset"]); ok {
		for k, v := range want {
			if got, ok := have[k]; !ok || got != v {
				return false
			}
		}
	}
	return true
}

func stringMap(v any) (map[string]string, bool) {
	raw, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	out := make(map[string]string, len(raw))
	for k, val := range raw {
		s, _ := val.(string)
		out[k] = s
	}
	return out, true
}

// GrantAllows reports whether a grant on the key lets one of the principals
// (the caller's ARN and its role or user ARN) do the operation, with the
// request's encryption context. The IAM authorizer asks it after the key
// policy and the caller's IAM policies have allowed nothing.
func (s *Service) GrantAllows(ctx context.Context, keyARN string, principals []string, operation string, encryptionContext map[string]string, grantID string) bool {
	principals = slices.DeleteFunc(slices.Clone(principals), func(p string) bool { return p == "" })
	key, _, err := s.lookup(ctx, protocol.Caller{}, keyARN)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(key.Grants, func(g grantRec) bool {
		return grantMatches(g, principals, operation, encryptionContext, grantID)
	})
}

// ValidateGrantTokens refuses a token that isn't one aws-local issued.
// Grants take effect at once here, so a valid token adds nothing.
func ValidateGrantTokens(tokens []string) error {
	for _, tok := range tokens {
		if _, _, _, _, ok := parseGrantToken(tok); !ok {
			return kerr("InvalidGrantTokenException", "The grant token isn't one aws-local issued.")
		}
	}
	return nil
}

// GrantTokenTarget names the key and grant a grant token was issued for.
func GrantTokenTarget(token string) (keyARN, grantID string, err error) {
	region, account, keyID, grantID, ok := parseGrantToken(token)
	if !ok {
		return "", "", kerr("InvalidGrantTokenException", "The grant token isn't one aws-local issued.")
	}
	return keyArn(region, account, keyID), grantID, nil
}

// GrantConstraintType is the kms:GrantConstraintType condition key of a
// CreateGrant request: the kind of constraint it sets, or "".
func GrantConstraintType(constraints map[string]any) string {
	switch {
	case constraints["EncryptionContextEquals"] != nil:
		return "EncryptionContextEquals"
	case constraints["EncryptionContextSubset"] != nil:
		return "EncryptionContextSubset"
	}
	return ""
}

// IsServicePrincipal reports whether a grantee or retiring principal is an
// AWS service ("lambda.amazonaws.com") rather than an ARN.
func IsServicePrincipal(p string) bool {
	return !strings.Contains(p, ":") && strings.HasSuffix(p, ".amazonaws.com")
}

func (s *Service) registerRetirable() {
	protocol.Register(s.table, "ListRetirableGrants", func(ctx context.Context, in *struct {
		RetiringPrincipal string `json:"RetiringPrincipal"`
		Limit             int    `json:"Limit"`
		Marker            string `json:"Marker"`
	}) (*struct {
		Grants []grantRec `json:"Grants"`
		page
	}, error) {
		if in.RetiringPrincipal == "" {
			return nil, invalid("RetiringPrincipal is required.")
		}
		c := protocol.CallerFrom(ctx)
		db, err := s.dbs.For(c.Account)
		if err != nil {
			return nil, err
		}
		rows, err := db.QueryContext(ctx, `SELECT data FROM kms_keys WHERE region = ? ORDER BY key_id`, c.Region)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var all []grantRec
		for rows.Next() {
			var data string
			if err := rows.Scan(&data); err != nil {
				return nil, err
			}
			var r keyRec
			if err := json.Unmarshal([]byte(data), &r); err != nil {
				return nil, err
			}
			for _, g := range r.Grants {
				if g.RetiringPrincipal == in.RetiringPrincipal {
					all = append(all, g)
				}
			}
		}
		items, trunc, next, err := pageOf(all, in.Limit, in.Marker, 50)
		return &struct {
			Grants []grantRec `json:"Grants"`
			page
		}{items, page{trunc, next}}, err
	})
}
