package cognito_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/rand/v2"
	"net"
	"net/url"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/document"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/fxamacker/cbor/v2"
	wap "github.com/go-webauthn/webauthn/protocol"
)

func TestWebAuthnSoftwareAuthenticator(t *testing.T) {
	e := start(t)
	pool := e.pool(t, "passkeys", func(in *cidp.CreateUserPoolInput) {
		in.Policies = &types.UserPoolPolicyType{SignInPolicy: &types.SignInPolicyType{AllowedFirstAuthFactors: []types.AuthFactorType{"PASSWORD", "WEB_AUTHN"}}}
	})
	c := e.client(t, pool, func(in *cidp.CreateUserPoolClientInput) {
		in.ExplicitAuthFlows = append(in.ExplicitAuthFlows, "ALLOW_USER_AUTH")
	})
	origin := must[*url.URL](t)(url.Parse(e.st.URL))
	origin.Host = net.JoinHostPort("localhost", origin.Port())
	_, err := e.idp.SetUserPoolMfaConfig(e.ctx, &cidp.SetUserPoolMfaConfigInput{UserPoolId: aws.String(pool),
		WebAuthnConfiguration: &types.WebAuthnConfigurationType{RelyingPartyId: aws.String(origin.Hostname()), UserVerification: "required"}})
	ok(t, err)
	username := "key@example.test"
	e.confirmedUser(t, pool, aws.ToString(c.ClientId), username)
	access := e.signIn(t, aws.ToString(c.ClientId), username, strong).AccessToken
	reg := must[*cidp.StartWebAuthnRegistrationOutput](t)(e.idp.StartWebAuthnRegistration(e.ctx, &cidp.StartWebAuthnRegistrationInput{AccessToken: access}))
	var creation map[string]any
	ok(t, reg.CredentialCreationOptions.UnmarshalSmithyDocument(&creation))
	rp := creation["rp"].(map[string]any)["id"].(string)
	if rp != origin.Hostname() {
		t.Fatalf("creation options = %+v", creation)
	}
	challenge := must[[]byte](t)(base64.RawURLEncoding.DecodeString(creation["challenge"].(string)))
	key := must[*ecdsa.PrivateKey](t)(ecdsa.ParseRawPrivateKey(elliptic.P256(), append(make([]byte, 31), 7)))
	credentialID := []byte("local-test-credential")
	encode := base64.RawURLEncoding.EncodeToString
	rpHash := sha256.Sum256([]byte(rp))
	cose := must[[]byte](t)(cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: key.X.FillBytes(make([]byte, 32)), -3: key.Y.FillBytes(make([]byte, 32))}))
	attested := append(append([]byte{}, rpHash[:]...), 0x45, 0, 0, 0, 0)
	attested = append(attested, make([]byte, 16)...)
	attested = binary.BigEndian.AppendUint16(attested, uint16(len(credentialID)))
	attested = append(attested, credentialID...)
	attested = append(attested, cose...)
	obj := must[[]byte](t)(cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": attested}))
	clientData := func(kind string, challenge []byte) []byte {
		return must[[]byte](t)(json.Marshal(map[string]any{"type": kind, "origin": origin.String(), "challenge": encode(challenge), "crossOrigin": false}))
	}
	documentFor := func(response map[string]any) map[string]any {
		return map[string]any{"id": encode(credentialID), "rawId": encode(credentialID), "type": "public-key",
			"authenticatorAttachment": "platform", "response": response, "clientExtensionResults": map[string]any{}}
	}
	registration := documentFor(map[string]any{"clientDataJSON": encode(clientData("webauthn.create", challenge)),
		"attestationObject": encode(obj), "transports": []string{"internal"}})
	_, err = e.idp.CompleteWebAuthnRegistration(e.ctx, &cidp.CompleteWebAuthnRegistrationInput{AccessToken: access, Credential: document.NewLazyDocument(registration)})
	ok(t, err)
	keys := must[*cidp.ListWebAuthnCredentialsOutput](t)(e.idp.ListWebAuthnCredentials(e.ctx, &cidp.ListWebAuthnCredentialsInput{AccessToken: access}))
	if len(keys.Credentials) != 1 || aws.ToString(keys.Credentials[0].CredentialId) != encode(credentialID) {
		t.Fatalf("credentials = %+v", keys.Credentials)
	}

	choice := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: "USER_AUTH",
		AuthParameters: map[string]string{"USERNAME": username}}))
	if choice.ChallengeName != "SELECT_CHALLENGE" {
		t.Fatalf("challenge = %s", choice.ChallengeName)
	}
	selected := must[*cidp.RespondToAuthChallengeOutput](t)(e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId,
		Session: choice.Session, ChallengeName: "SELECT_CHALLENGE", ChallengeResponses: map[string]string{"USERNAME": username, "ANSWER": "WEB_AUTHN"}}))
	if selected.ChallengeName != "WEB_AUTHN" {
		t.Fatalf("challenge = %s", selected.ChallengeName)
	}
	var options wap.PublicKeyCredentialRequestOptions
	ok(t, json.Unmarshal([]byte(selected.ChallengeParameters["CREDENTIAL_REQUEST_OPTIONS"]), &options))
	collected := clientData("webauthn.get", options.Challenge)
	clientHash := sha256.Sum256(collected)
	authData := append(append([]byte{}, rpHash[:]...), 0x05, 0, 0, 0, 1)
	digest := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	signature := must[[]byte](t)(ecdsa.SignASN1(rand.NewChaCha8([32]byte{13}), key, digest[:]))
	assertion := documentFor(map[string]any{"clientDataJSON": encode(collected), "authenticatorData": encode(authData), "signature": encode(signature)})
	raw := must[[]byte](t)(json.Marshal(assertion))
	answer := &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, Session: selected.Session, ChallengeName: "WEB_AUTHN",
		ChallengeResponses: map[string]string{"USERNAME": username, "CREDENTIAL": string(raw)}}
	auth := must[*cidp.RespondToAuthChallengeOutput](t)(e.idp.RespondToAuthChallenge(e.ctx, answer))
	if auth.AuthenticationResult == nil {
		t.Fatalf("assertion result = %+v", auth)
	}
	_, err = e.idp.RespondToAuthChallenge(e.ctx, answer)
	wantErr(t, err, "NotAuthorizedException", "Invalid session")
	_, err = e.idp.DeleteWebAuthnCredential(e.ctx, &cidp.DeleteWebAuthnCredentialInput{AccessToken: access, CredentialId: aws.String(encode(credentialID))})
	ok(t, err)
}
