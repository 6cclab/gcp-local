package postgres

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"github.com/jackc/pgx/v5/pgproto3"
)

func IAMPassword(admin, namespace, user string) string {
	mac := hmac.New(sha256.New, []byte(admin))
	mac.Write([]byte(namespace + ":" + user))
	return hex.EncodeToString(mac.Sum(nil))
}

// RequestToken reads a token sent as a PostgreSQL cleartext password.
func RequestToken(front *pgproto3.Backend) (string, bool) {
	front.Send(&pgproto3.AuthenticationCleartextPassword{})
	if front.Flush() != nil {
		return "", false
	}
	front.SetAuthType(pgproto3.AuthTypeCleartextPassword)
	msg, err := front.Receive()
	if password, ok := msg.(*pgproto3.PasswordMessage); err == nil && ok {
		return password.Password, true
	}
	return "", false
}
