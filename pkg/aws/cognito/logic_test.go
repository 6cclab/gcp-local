package cognito

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"hash"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestCheckPassword(t *testing.T) {
	all := passwordPolicy{MinimumLength: 8, RequireUppercase: pbool(true), RequireLowercase: pbool(true), RequireNumbers: pbool(true), RequireSymbols: pbool(true)}
	none := passwordPolicy{MinimumLength: 6, RequireUppercase: pbool(false), RequireLowercase: pbool(false), RequireNumbers: pbool(false), RequireSymbols: pbool(false)}
	cases := []struct {
		name   string
		policy passwordPolicy
		pw     string
		want   string
	}{
		{"fine", all, "Abcdef1!", ""},
		{"short", all, "Ab1!", "Password not long enough"},
		{"no upper", all, "abcdef1!", "Password must have uppercase characters"},
		{"no lower", all, "ABCDEF1!", "Password must have lowercase characters"},
		{"no digit", all, "Abcdefg!", "Password must have numeric characters"},
		{"no symbol", all, "Abcdefg1", "Password must have symbol characters"},
		{"space is a symbol", all, "Abcd efg1", ""},
		{"edge space", all, "Abcdefg1! ", "Password must not start or end with a space"},
		{"plus is a symbol", all, "Abcdefg1+", ""},
		{"no rules", none, "aaaaaa", ""},
		{"no rules, still a minimum", none, "aaaaa", "Password not long enough"},
	}
	for _, c := range cases {
		if got := checkPassword(c.policy, c.pw); got != c.want {
			t.Errorf("%s: checkPassword(%q) = %q, want %q", c.name, c.pw, got, c.want)
		}
	}
	// A policy that leaves its flags out requires everything.
	if got := checkPassword(passwordPolicy{MinimumLength: 8}, "abcdefgh"); got != "Password must have uppercase characters" {
		t.Errorf("default flags: %q", got)
	}
}

func TestParseFilter(t *testing.T) {
	ok := []struct {
		in     string
		attr   string
		prefix bool
		value  string
	}{
		{`email = "a@example.test"`, "email", false, "a@example.test"},
		{`email="a@example.test"`, "email", false, "a@example.test"},
		{`  username ^= "al"  `, "username", true, "al"},
		{`cognito:user_status = "CONFIRMED"`, "cognito:user_status", false, "CONFIRMED"},
		{`name = "say \"hi\""`, "name", false, `say "hi"`},
		{`status = "Enabled"`, "status", false, "Enabled"},
	}
	for _, c := range ok {
		f, err := parseFilter(c.in)
		if err != nil {
			t.Errorf("parseFilter(%q): %v", c.in, err)
			continue
		}
		if f.Attr != c.attr || f.Prefix != c.prefix || f.Value != c.value {
			t.Errorf("parseFilter(%q) = %+v", c.in, f)
		}
	}
	if f, err := parseFilter("  "); f != nil || err != nil {
		t.Errorf("empty filter = %v, %v", f, err)
	}
	bad := []string{`email`, `email =`, `email = a`, `email = "a`, `email != "a"`, `bogus = "a"`, `email = "a" and name = "b"`, `= "a"`, `email ~= "a"`}
	for _, in := range bad {
		if _, err := parseFilter(in); err == nil {
			t.Errorf("parseFilter(%q) accepted it", in)
		} else if !strings.Contains(err.Error(), "Error while parsing filter") {
			t.Errorf("parseFilter(%q) error = %v", in, err)
		}
	}
}

func TestFilterMatch(t *testing.T) {
	eq, _ := parseFilter(`name = "Al"`)
	pre, _ := parseFilter(`name ^= "Al"`)
	if !eq.Match("Al", true) || eq.Match("Alice", true) || eq.Match("", false) {
		t.Error("= matches wrongly")
	}
	if !pre.Match("Alice", true) || pre.Match("Bob", true) {
		t.Error("^= matches wrongly")
	}
	var none *userFilter
	if !none.Match("x", true) {
		t.Error("no filter should match everything")
	}
}

// RFC 6238, appendix B: the codes for each key at the listed times, in
// eight digits.
func TestHOTPandTOTPVectors(t *testing.T) {
	sha1Key := []byte("12345678901234567890")
	sha256Key := []byte("12345678901234567890123456789012")
	sha512Key := []byte("1234567890123456789012345678901234567890123456789012345678901234")
	times := []int64{59, 1111111109, 1111111111, 1234567890, 2000000000, 20000000000}
	vectors := []struct {
		name string
		key  []byte
		h    func() hash.Hash
		want []string
	}{
		{"SHA1", sha1Key, sha1.New, []string{"94287082", "07081804", "14050471", "89005924", "69279037", "65353130"}},
		{"SHA256", sha256Key, sha256.New, []string{"46119246", "68084774", "67062674", "91819424", "90698825", "77737706"}},
		{"SHA512", sha512Key, sha512.New, []string{"90693936", "25091201", "99943326", "93441116", "38618901", "47863826"}},
	}
	for _, v := range vectors {
		for i, ts := range times {
			if got := hotp(v.key, uint64(ts/30), 8, v.h); got != v.want[i] {
				t.Errorf("%s at %d = %s, want %s", v.name, ts, got, v.want[i])
			}
		}
	}
	// Six digits are the last six of the eight.
	if got := totp(sha1Key, time.Unix(59, 0)); got != "287082" {
		t.Errorf("totp at 59s = %s, want 287082", got)
	}
}

func TestCheckTOTPWindowAndReplayStep(t *testing.T) {
	key := []byte("12345678901234567890")
	now := time.Unix(1111111111, 0)
	step := totpCounter(now)
	for _, c := range []struct {
		offset int64
		ok     bool
	}{{0, true}, {-1, true}, {1, true}, {-2, false}, {2, false}} {
		code := hotp(key, uint64(step+c.offset), 6, sha1.New)
		got, ok := checkTOTP(key, code, now)
		if ok != c.ok || ok && got != step+c.offset {
			t.Errorf("offset %d: step %d ok %v, want ok %v", c.offset, got, ok, c.ok)
		}
	}
	if secret := totpSecret(key); strings.ContainsRune(secret, '=') {
		t.Errorf("secret %q is padded", secret)
	} else if back, err := parseTOTPSecret(secret); err != nil || string(back) != string(key) {
		t.Errorf("secret round trip: %q, %v", back, err)
	}
}

func TestSRPGroupIsASafePrime(t *testing.T) {
	if srpN.BitLen() != 3072 {
		t.Fatalf("N has %d bits", srpN.BitLen())
	}
	if !srpN.ProbablyPrime(10) {
		t.Fatal("N isn't prime")
	}
	q := new(big.Int).Rsh(new(big.Int).Sub(srpN, big.NewInt(1)), 1)
	if !q.ProbablyPrime(10) {
		t.Fatal("(N-1)/2 isn't prime, so N isn't a safe prime")
	}
}

// The values come from the test suite of github.com/alexrudd/cognito-srp, a
// Go port of amazon-cognito-identity-js.
func TestSRPKnownVector(t *testing.T) {
	if want := "37772559067617796309459009502931177628717927509759535181635788491848250400486"; srpK.String() != want {
		t.Errorf("k = %s, want %s", srpK, want)
	}
	a := big.NewInt(1234567890)
	A := new(big.Int).Exp(srpG, a, srpN)
	B := big.NewInt(1234567890)
	salt := big.NewInt(1234567890)
	key, err := srpClientKey("myPool", "test", "test", a, A, B, salt)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(key); got != "d96cde6c95dda17175c1293140c5a81f" {
		t.Errorf("session key = %s", got)
	}
	block := []byte("secretssecrestssecrets")
	sig := srpSignature(key, "myPool", "test", block, "Tue Jul 10 11:01:00 UTC 2018")
	if _, err := base64.StdEncoding.DecodeString(sig); err != nil {
		t.Fatal(err)
	}
	// The vector uses the other client's timestamp layout, which this one
	// reproduces for a time with a two digit hour.
	if got := time.Date(2018, 7, 10, 11, 1, 0, 0, time.UTC).Format("Mon Jan 2 03:04:05 MST 2006"); got != "Tue Jul 10 11:01:00 UTC 2018" {
		t.Fatalf("timestamp = %q", got)
	}
	if want := "tdvQu/Li/qWl8Nni0aFPs+MwY4rvKZm0kSMrGIMSUHk="; sig != want {
		t.Errorf("signature = %s, want %s", sig, want)
	}
}

func TestSRPHexPadding(t *testing.T) {
	for in, want := range map[string]string{"123abc": "123abc", "123abcd": "0123abcd", "8123abcd": "008123abcd", "ff": "00ff"} {
		if got := padHex(in); got != want {
			t.Errorf("padHex(%s) = %s, want %s", in, got, want)
		}
	}
	// A and B hash as their padded hex, from the same vector.
	A, _ := new(big.Int).SetString("6D797365637265746861736841", 16)
	B, _ := new(big.Int).SetString("6D797365637265746861736842", 16)
	want, _ := new(big.Int).SetString("39743664823761398449876968619416475559594078623923024211668626611155104513539", 10)
	if got := srpU(A, B); got.Cmp(want) != 0 {
		t.Errorf("u = %s", got)
	}
}

// Server and client derive the same session key from the password and what
// they exchange, and a wrong password gives a different one.
func TestSRPClientAndServerAgree(t *testing.T) {
	salt, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	v := srpVerifier("AbCdEfGhI", "alice", "Passw0rd!", salt)
	client, err := NewSRPClient("us-east-1_AbCdEfGhI", rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := rand.Int(rand.Reader, srpN)
	B := srpServerB(v, b)
	serverKey, err := srpServerKey(v, client.A, b, B)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, err := srpClientKey("AbCdEfGhI", "alice", "Passw0rd!", client.a, client.A, B, salt)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(serverKey) != hex.EncodeToString(clientKey) {
		t.Fatal("the keys differ for the right password")
	}
	wrong, _ := srpClientKey("AbCdEfGhI", "alice", "Passw0rd?", client.a, client.A, B, salt)
	if hex.EncodeToString(wrong) == hex.EncodeToString(serverKey) {
		t.Fatal("a wrong password gave the same key")
	}
	if _, err := srpServerKey(v, new(big.Int), b, B); err == nil {
		t.Error("the server accepted A = 0")
	}
	if _, err := srpClientKey("p", "u", "x", client.a, client.A, new(big.Int).Set(srpN), salt); err == nil {
		t.Error("the client accepted B = 0 mod N")
	}
}

func TestJWTSignAndVerify(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{"sub": "u1", "iss": "http://localhost:4566/us-east-1_AbCdEfGhI", "token_use": "id",
		"cognito:username": "alice", "exp": 2000000000, "email_verified": true, "cognito:groups": []string{"admins"}}
	token, err := signJWT(key, "kid-1", claims)
	if err != nil {
		t.Fatal(err)
	}
	// An independent JWT library accepts the signature and reads the claims.
	parsed, err := jwt.Parse(token, func(tok *jwt.Token) (any, error) {
		if tok.Header["kid"] != "kid-1" || tok.Method.Alg() != "RS256" {
			t.Errorf("header = %v", tok.Header)
		}
		return &key.PublicKey, nil
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithTimeFunc(func() time.Time { return time.Unix(1700000000, 0) }))
	if err != nil {
		t.Fatalf("golang-jwt rejected the token: %v", err)
	}
	got := parsed.Claims.(jwt.MapClaims)
	if got["cognito:username"] != "alice" || got["email_verified"] != true || got["sub"] != "u1" {
		t.Errorf("claims = %v", got)
	}

	if _, err := verifyJWT(&key.PublicKey, "kid-1", token); err != nil {
		t.Errorf("verifyJWT: %v", err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	if _, err := verifyJWT(&other.PublicKey, "kid-1", token); err == nil {
		t.Error("another key's signature verified")
	}
	if _, err := verifyJWT(&key.PublicKey, "kid-2", token); err == nil {
		t.Error("a token with another kid verified")
	}
	parts := strings.Split(token, ".")
	forged := parts[0] + "." + b64.EncodeToString([]byte(`{"sub":"admin","exp":2000000000}`)) + "." + parts[2]
	if _, err := verifyJWT(&key.PublicKey, "kid-1", forged); err == nil {
		t.Error("a token with changed claims verified")
	}
	none := b64.EncodeToString([]byte(`{"alg":"none","kid":"kid-1"}`)) + "." + parts[1] + "."
	if _, err := verifyJWT(&key.PublicKey, "kid-1", none); err == nil {
		t.Error("an unsigned token verified")
	}
	if _, err := verifyJWT(&key.PublicKey, "", "not.a.jwt"); err == nil {
		t.Error("garbage verified")
	}
}

func TestMask(t *testing.T) {
	for in, want := range map[string]string{
		"jane@example.com": "j***@e***.com",
		"+15551234567":     "+*******4567",
		"a@b.co.uk":        "a***@b***.co.uk",
		"+1234":            "+1234",
	} {
		if got := mask(in); got != want {
			t.Errorf("mask(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestPoolIDShape(t *testing.T) {
	for id, want := range map[string]bool{"us-east-1_AbCdEfGhI": true, "eu-west-2_a1b2c3d4e": true, "us-east-1_short": false,
		"my-bucket": false, "us-east-1_AbCdEfGhIj": false, "": false, "console": false} {
		if got := isPoolID(id); got != want {
			t.Errorf("isPoolID(%q) = %v", id, got)
		}
	}
	if !HTTPMatch("/us-east-1_AbCdEfGhI/.well-known/jwks.json") || HTTPMatch("/bucket/key") || HTTPMatch("/") {
		t.Error("HTTPMatch picks the wrong paths")
	}
}

func TestSchemaDefaults(t *testing.T) {
	schema, err := defaultSchema([]schemaAttr{
		{Name: "email", Required: pbool(true)},
		{Name: "tenant", AttributeDataType: "String", Mutable: pbool(false), StringAttributeConstraints: &strConstraints{MinLength: "1", MaxLength: "20"}},
		{Name: "level", AttributeDataType: "Number"},
	})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]schemaAttr{}
	for _, a := range schema {
		by[a.Name] = a
	}
	if !*by["email"].Required || *by["sub"].Mutable || !*by["sub"].Required {
		t.Error("standard attribute settings are wrong")
	}
	tenant := by["custom:tenant"]
	if tenant.Name == "" || *tenant.Mutable || tenant.StringAttributeConstraints.MaxLength != "20" {
		t.Errorf("custom attribute = %+v", tenant)
	}
	if by["custom:level"].NumberAttributeConstraints == nil {
		t.Error("a number attribute has no constraints")
	}
	if _, err := defaultSchema([]schemaAttr{{Name: "x", AttributeDataType: "Blob"}}); err == nil {
		t.Error("an unknown data type was accepted")
	}
	if _, err := defaultSchema([]schemaAttr{{Name: "x"}, {Name: "x"}}); err == nil {
		t.Error("a duplicate attribute was accepted")
	}
}

func TestCheckAttrs(t *testing.T) {
	schema, _ := defaultSchema([]schemaAttr{{Name: "email", Required: pbool(true)},
		{Name: "tenant", AttributeDataType: "String", Mutable: pbool(false)},
		{Name: "level", AttributeDataType: "Number", NumberAttributeConstraints: &numConstraints{MinValue: "1", MaxValue: "5"}}})
	p := &poolRecord{Pool: userPool{SchemaAttributes: schema}}
	cases := []struct {
		name    string
		set     map[string]string
		current map[string]string
		all     bool
		want    string
	}{
		{"fine", map[string]string{"email": "a@b.test", "custom:level": "3"}, nil, true, ""},
		{"missing required", map[string]string{"name": "A"}, nil, true, "email: The attribute is required"},
		{"unknown", map[string]string{"email": "a@b.test", "custom:nope": "x"}, nil, true, "Type for attribute {custom:nope} could not be determined"},
		{"not a number", map[string]string{"custom:level": "high"}, nil, false, "custom:level: Value is not a number"},
		{"too big", map[string]string{"custom:level": "9"}, nil, false, "custom:level: Value must be at most 5"},
		{"immutable change", map[string]string{"custom:tenant": "b"}, map[string]string{"custom:tenant": "a"}, false, "user.custom:tenant: Attribute cannot be updated. (changing an immutable attribute)"},
		{"immutable first set", map[string]string{"custom:tenant": "a"}, map[string]string{}, false, ""},
		{"sub", map[string]string{"sub": "x"}, nil, false, "Cannot modify the non-mutable attribute sub."},
	}
	for _, c := range cases {
		err := p.checkAttrs(c.set, c.current, c.all)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: error = %v, want %q", c.name, err, c.want)
		}
	}
}

func TestRoleMapping(t *testing.T) {
	roles := &poolRoles{Roles: map[string]string{"authenticated": "arn:aws:iam::000000000000:role/auth"}, RoleMappings: map[string]roleMapping{
		"p:c": {Type: "Rules", AmbiguousRoleResolution: "Deny", RulesConfiguration: &struct {
			Rules []mappingRule `json:"Rules"`
		}{Rules: []mappingRule{
			{Claim: "cognito:groups", MatchType: "Equals", Value: "admins", RoleARN: "arn:aws:iam::000000000000:role/admin"},
			{Claim: "email", MatchType: "StartsWith", Value: "ops-", RoleARN: "arn:aws:iam::000000000000:role/ops"},
			{Claim: "email", MatchType: "Contains", Value: "@corp", RoleARN: "arn:aws:iam::000000000000:role/corp"},
		}}},
		"t:c": {Type: "Token", AmbiguousRoleResolution: "AuthenticatedRole"},
	}}
	pick := func(key string, claims map[string]any) (string, error) {
		return chooseRole(roles, map[string]map[string]any{key: claims}, nil, "id1")
	}
	if r, err := pick("p:c", map[string]any{"cognito:groups": []any{"users", "admins"}}); err != nil || !strings.HasSuffix(r, "/admin") {
		t.Errorf("group rule = %s, %v", r, err)
	}
	if r, _ := pick("p:c", map[string]any{"email": "ops-1@x.test"}); !strings.HasSuffix(r, "/ops") {
		t.Errorf("starts-with rule = %s", r)
	}
	if r, _ := pick("p:c", map[string]any{"email": "a@corp.test"}); !strings.HasSuffix(r, "/corp") {
		t.Errorf("contains rule = %s", r)
	}
	if _, err := pick("p:c", map[string]any{"email": "a@other.test"}); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("no rule with Deny = %v", err)
	}
	if r, _ := pick("t:c", map[string]any{"cognito:preferred_role": "arn:aws:iam::000000000000:role/pref", "cognito:roles": []any{"a", "b"}}); !strings.HasSuffix(r, "/pref") {
		t.Errorf("preferred role = %s", r)
	}
	if r, _ := pick("t:c", map[string]any{"cognito:roles": []any{"arn:aws:iam::000000000000:role/only"}}); !strings.HasSuffix(r, "/only") {
		t.Errorf("single role = %s", r)
	}
	if r, _ := pick("t:c", map[string]any{"cognito:roles": []any{"a", "b"}}); !strings.HasSuffix(r, "/auth") {
		t.Errorf("ambiguous roles = %s", r)
	}
	if r, _ := pick("unmapped:c", nil); !strings.HasSuffix(r, "/auth") {
		t.Errorf("no mapping = %s", r)
	}
	if !ruleMatches(mappingRule{Claim: "email", MatchType: "NotEqual", Value: "x"}, map[string]any{"email": "y"}) ||
		ruleMatches(mappingRule{Claim: "email", MatchType: "NotEqual", Value: "x"}, map[string]any{}) {
		t.Error("NotEqual matches wrongly")
	}
}

func TestMFAPreference(t *testing.T) {
	u := &user{Attrs: map[string]string{"phone_number": "+15551234567", "phone_number_verified": "true"}}
	if err := applyMFAPreference(u, &mfaSettings{Enabled: true}, &mfaSettings{Enabled: true}); err == nil {
		t.Error("enabled TOTP with no verified secret")
	}
	if err := applyMFAPreference(u, &mfaSettings{Enabled: true}, nil); err != nil || u.PreferredMFA != chSMS {
		t.Errorf("SMS only: %v, preferred %q", err, u.PreferredMFA)
	}
	u.TOTPSecret, u.TOTPVerified = []byte("k"), true
	if err := applyMFAPreference(u, nil, &mfaSettings{Enabled: true, PreferredMfa: true}); err != nil || u.PreferredMFA != chTOTP {
		t.Errorf("TOTP preferred: %v, preferred %q", err, u.PreferredMFA)
	}
	if err := applyMFAPreference(u, &mfaSettings{Enabled: true, PreferredMfa: true}, &mfaSettings{Enabled: true, PreferredMfa: true}); err == nil {
		t.Error("two preferred types")
	}
	if err := applyMFAPreference(u, nil, &mfaSettings{Enabled: false}); err != nil || u.PreferredMFA != chSMS || u.TOTPEnabled {
		t.Errorf("TOTP off: %v, preferred %q", err, u.PreferredMFA)
	}
	noPhone := &user{Attrs: map[string]string{}}
	if err := applyMFAPreference(noPhone, &mfaSettings{Enabled: true}, nil); err == nil {
		t.Error("enabled SMS with no phone number")
	}
}

func TestSecretHash(t *testing.T) {
	c := &userPoolClient{ClientId: "123abd", clientSettings: clientSettings{}, ClientSecret: "clientSecret"}
	// The value alexrudd/cognito-srp's tests expect for the same inputs.
	if got := secretHashOf(c, "test"); got != "LoIX/oPJWZzFYv8liJYRo+CHv16FNDY10JlZEDjL3Vg=" {
		t.Errorf("secret hash = %s", got)
	}
	if err := checkSecretHash(c, "test", "wrong"); err == nil || !strings.Contains(err.Error(), "Unable to verify secret hash for client 123abd") {
		t.Errorf("wrong hash: %v", err)
	}
	if err := checkSecretHash(&userPoolClient{}, "test", ""); err != nil {
		t.Errorf("a client without a secret needs no hash: %v", err)
	}
}

func TestPagination(t *testing.T) {
	items := []int{1, 2, 3, 4, 5}
	page, next, err := paginate(items, 2, "")
	if err != nil || len(page) != 2 || next == "" {
		t.Fatalf("first page = %v %q %v", page, next, err)
	}
	page, next, _ = paginate(items, 2, next)
	if page[0] != 3 || next == "" {
		t.Fatalf("second page = %v %q", page, next)
	}
	page, next, _ = paginate(items, 2, next)
	if len(page) != 1 || next != "" {
		t.Fatalf("last page = %v %q", page, next)
	}
	if _, _, err := paginate(items, 2, "!!"); err == nil {
		t.Error("a bad token was accepted")
	}
}
