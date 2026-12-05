package cognito

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"math/big"
	"strings"
)

// Cognito's SRP-6a uses the 3072-bit group of RFC 3526 (group 15), generator
// 2 and SHA-256, with its own padding of the hex strings it hashes. This
// follows amazon-cognito-identity-js's AuthenticationHelper, which Amplify
// and the other Cognito SDKs copy.
var (
	srpNHex = "FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD1" +
		"29024E088A67CC74020BBEA63B139B22514A08798E3404DD" +
		"EF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245" +
		"E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED" +
		"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3D" +
		"C2007CB8A163BF0598DA48361C55D39A69163FA8FD24CF5F" +
		"83655D23DCA3AD961C62F356208552BB9ED529077096966D" +
		"670C354E4ABC9804F1746C08CA18217C32905E462E36CE3B" +
		"E39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9" +
		"DE2BCBF6955817183995497CEA956AE515D2261898FA0510" +
		"15728E5A8AAAC42DAD33170D04507A33A85521ABDF1CBA64" +
		"ECFB850458DBEF0A8AEA71575D060C7DB3970F85A6E1E4C7" +
		"ABF5AE8CDB0933D71E8C94E04A25619DCEE3D2261AD2EE6B" +
		"F12FFA06D98A0864D87602733EC86A64521F2B18177B200C" +
		"BBE117577A615D6C770988C0BAD946E208E24FA074E5AB31" +
		"43DB5BFCE0FD108E4B82D120A93AD2CAFFFFFFFFFFFFFFFF"
	srpN = hexToBig(srpNHex)
	srpG = big.NewInt(2)
	srpK = hexToBig(hexHash("00" + srpNHex + "0" + srpG.Text(16)))
)

const srpInfo = "Caldera Derived Key"

func hexToBig(s string) *big.Int {
	n, ok := new(big.Int).SetString(s, 16)
	if !ok {
		panic("cognito: bad hex " + s)
	}
	return n
}

// padHex is the hex form Cognito hashes: even length, with a leading 00 when
// the top bit is set so the number reads as positive.
func padHex(h string) string {
	if len(h)%2 == 1 {
		return "0" + h
	}
	if strings.ContainsRune("89abcdefABCDEF", rune(h[0])) {
		return "00" + h
	}
	return h
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hexHash(h string) string {
	b, _ := hex.DecodeString(h)
	return sha256Hex(b)
}

func srpU(A, B *big.Int) *big.Int {
	return hexToBig(hexHash(padHex(A.Text(16)) + padHex(B.Text(16))))
}

// srpX is the private key derived from the password. The user ID Cognito
// hashes is the pool's name (the part of the pool ID after the underscore)
// followed by the username.
func srpX(poolName, username, password string, salt *big.Int) *big.Int {
	inner := sha256Hex([]byte(poolName + username + ":" + password))
	return hexToBig(hexHash(padHex(salt.Text(16)) + inner))
}

// srpVerifier is what the server keeps instead of the password: g^x mod N.
func srpVerifier(poolName, username, password string, salt *big.Int) *big.Int {
	return new(big.Int).Exp(srpG, srpX(poolName, username, password, salt), srpN)
}

func srpHKDF(S, u *big.Int) []byte {
	ikm, _ := hex.DecodeString(padHex(S.Text(16)))
	salt, _ := hex.DecodeString(padHex(u.Text(16)))
	ext := hmac.New(sha256.New, salt)
	ext.Write(ikm)
	exp := hmac.New(sha256.New, ext.Sum(nil))
	exp.Write(append([]byte(srpInfo), 1))
	return exp.Sum(nil)[:16]
}

var errSRPBadValue = errors.New("SRP value is zero modulo N")

// srpServerB is the server's public value, k*v + g^b mod N.
func srpServerB(v, b *big.Int) *big.Int {
	B := new(big.Int).Exp(srpG, b, srpN)
	B.Add(B, new(big.Int).Mul(srpK, v))
	return B.Mod(B, srpN)
}

// srpServerKey is the session key the server derives from the client's A.
func srpServerKey(v, A, b, B *big.Int) ([]byte, error) {
	if new(big.Int).Mod(A, srpN).Sign() == 0 {
		return nil, errSRPBadValue
	}
	u := srpU(A, B)
	S := new(big.Int).Exp(v, u, srpN)
	S.Mul(S, A).Mod(S, srpN)
	S.Exp(S, b, srpN)
	return srpHKDF(S, u), nil
}

// srpClientKey is the same session key, from the password side.
func srpClientKey(poolName, username, password string, a, A, B, salt *big.Int) ([]byte, error) {
	if new(big.Int).Mod(B, srpN).Sign() == 0 {
		return nil, errSRPBadValue
	}
	u := srpU(A, B)
	x := srpX(poolName, username, password, salt)
	base := new(big.Int).Sub(B, new(big.Int).Mul(srpK, new(big.Int).Exp(srpG, x, srpN)))
	exp := new(big.Int).Add(a, new(big.Int).Mul(u, x))
	return srpHKDF(new(big.Int).Exp(base, exp, srpN), u), nil
}

// srpSignature is the PASSWORD_CLAIM_SIGNATURE: an HMAC under the session
// key of the pool name, user ID, the secret block and the timestamp.
func srpSignature(key []byte, poolName, userID string, secretBlock []byte, timestamp string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(poolName + userID))
	mac.Write(secretBlock)
	mac.Write([]byte(timestamp))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func poolName(poolID string) string {
	_, name, _ := strings.Cut(poolID, "_")
	return name
}

// SRPClient is the client half of USER_SRP_AUTH, for tests and tools that
// sign in to aws-local without an Amplify library.
type SRPClient struct {
	poolName string
	a, A     *big.Int
}

// NewSRPClient starts a sign-in to the pool with a secret read from random.
func NewSRPClient(poolID string, random io.Reader) (*SRPClient, error) {
	b := make([]byte, 128)
	if _, err := io.ReadFull(random, b); err != nil {
		return nil, err
	}
	a := new(big.Int).SetBytes(b)
	a.Mod(a, srpN)
	return &SRPClient{poolName: poolName(poolID), a: a, A: new(big.Int).Exp(srpG, a, srpN)}, nil
}

// SRPA is the SRP_A value to send with InitiateAuth.
func (c *SRPClient) SRPA() string { return c.A.Text(16) }

// Respond answers a PASSWORD_VERIFIER challenge. params are the challenge's
// parameters; timestamp is the TIMESTAMP to send, in the form Cognito reads
// ("Tue Dec 5 11:30:00 UTC 2026"). It returns PASSWORD_CLAIM_SIGNATURE.
func (c *SRPClient) Respond(params map[string]string, password, timestamp string) (string, error) {
	userID := params["USER_ID_FOR_SRP"]
	salt, ok1 := new(big.Int).SetString(params["SALT"], 16)
	B, ok2 := new(big.Int).SetString(params["SRP_B"], 16)
	if !ok1 || !ok2 {
		return "", errors.New("the challenge has no SALT or SRP_B")
	}
	block, err := base64.StdEncoding.DecodeString(params["SECRET_BLOCK"])
	if err != nil {
		return "", err
	}
	key, err := srpClientKey(c.poolName, userID, password, c.a, c.A, B, salt)
	if err != nil {
		return "", err
	}
	return srpSignature(key, c.poolName, userID, block, timestamp), nil
}
