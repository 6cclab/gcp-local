package identitycenter

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

const startPath = "/aws-local/sso/start"
const deviceGrant = "urn:ietf:params:oauth:grant-type:device_code"

type portal struct {
	service *Service
	sts     *sts.Service
	mu      sync.Mutex
	clients map[string]client
	devices map[string]grant
	tokens  map[string]grant
}

type client struct {
	secret  string
	expires time.Time
}

type grant struct {
	client, organization, user string
	expires                    time.Time
}

// Portal serves the local device-code OIDC flow and role credential exchange.
// The start URL names an Identity Store user and device approval is automatic.
func (s *Service) Portal(stsService *sts.Service) (http.Handler, http.Handler) {
	p := &portal{service: s, sts: stsService, clients: map[string]client{}, devices: map[string]grant{}, tokens: map[string]grant{}}
	oidc := http.NewServeMux()
	oidc.HandleFunc("POST /client/register", p.json(p.registerClient))
	oidc.HandleFunc("POST /device_authorization", p.json(p.startDeviceAuthorization))
	oidc.HandleFunc("POST /token", p.json(p.createToken))
	oidc.HandleFunc("GET "+startPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte("aws-local approves device authorization automatically.\n"))
	})
	sso := http.NewServeMux()
	sso.HandleFunc("GET /federation/credentials", p.json(p.roleCredentials))
	return oidc, sso
}

func (p *portal) json(handler func(*http.Request, fields) (fields, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in fields
		if r.Method == http.MethodPost {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
				protocol.WriteJSONError(w, "application/json", protocol.Errorf(400, "InvalidRequestException", "The request body is invalid."))
				return
			}
		}
		out, err := handler(r, in)
		if err != nil {
			protocol.WriteJSONError(w, "application/json", protocol.AsError(err))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(out)
	}
}

func secret() string {
	var bytes [32]byte
	rand.Read(bytes[:])
	return hex.EncodeToString(bytes[:])
}

func (p *portal) cleanup(now time.Time) {
	for id, c := range p.clients {
		if !now.Before(c.expires) {
			delete(p.clients, id)
		}
	}
	for _, grants := range []map[string]grant{p.devices, p.tokens} {
		for id, g := range grants {
			if !now.Before(g.expires) {
				delete(grants, id)
			}
		}
	}
}

func (p *portal) registerClient(_ *http.Request, in fields) (fields, error) {
	if str(in, "clientType") != "public" || str(in, "clientName") == "" {
		return nil, fail(400, "InvalidClientMetadataException", "Only public device clients are supported.")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.service.now()
	p.cleanup(now)
	id := secret()
	c := client{secret(), now.Add(24 * time.Hour)}
	p.clients[id] = c
	return fields{"clientId": id, "clientSecret": c.secret, "clientIdIssuedAt": now.Unix(), "clientSecretExpiresAt": c.expires.Unix()}, nil
}

func (p *portal) authenticatedClient(in fields) bool {
	c, ok := p.clients[str(in, "clientId")]
	return ok && subtle.ConstantTimeCompare([]byte(c.secret), []byte(str(in, "clientSecret"))) == 1
}

func (p *portal) startDeviceAuthorization(r *http.Request, in fields) (fields, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.service.now()
	p.cleanup(now)
	if !p.authenticatedClient(in) {
		return nil, fail(401, "InvalidClientException", "The client credentials are invalid.")
	}
	start, err := url.Parse(str(in, "startUrl"))
	if err != nil || start.Path != startPath || start.Host != r.Host || start.Scheme != "http" && start.Scheme != "https" {
		return nil, fail(400, "InvalidRequestException", "Use the local edge's /aws-local/sso/start URL with a user query parameter.")
	}
	d, _, org, err := p.directory(r.Context())
	if err != nil {
		return nil, err
	}
	user := ""
	for id, u := range d.Users {
		if str(u, "UserName") == start.Query().Get("user") {
			user = id
			break
		}
	}
	if user == "" {
		return nil, fail(400, "InvalidRequestException", "The start URL must name an Identity Store user.")
	}
	code := secret()
	p.devices[code] = grant{client: str(in, "clientId"), organization: org, user: user, expires: now.Add(10 * time.Minute)}
	verification := start.Scheme + "://" + start.Host + startPath
	return fields{"deviceCode": code, "userCode": strings.ToUpper(code[:8]), "expiresIn": 600, "interval": 1,
		"verificationUri": verification, "verificationUriComplete": verification}, nil
}

func (p *portal) createToken(_ *http.Request, in fields) (fields, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.service.now()
	p.cleanup(now)
	if !p.authenticatedClient(in) {
		return nil, fail(401, "InvalidClientException", "The client credentials are invalid.")
	}
	if str(in, "grantType") != deviceGrant {
		return nil, fail(400, "UnsupportedGrantTypeException", "Use the device-code grant.")
	}
	code := str(in, "deviceCode")
	g, ok := p.devices[code]
	if !ok || g.client != str(in, "clientId") {
		return nil, fail(400, "InvalidGrantException", "The device code is invalid or expired.")
	}
	delete(p.devices, code)
	token := secret()
	g.expires = now.Add(time.Hour)
	p.tokens[token] = g
	return fields{"accessToken": token, "tokenType": "Bearer", "expiresIn": 3600}, nil
}

func (p *portal) directory(ctx context.Context) (*directory, instance, string, error) {
	org, owner, _, err := p.service.org.IdentityCenter(ctx)
	if err != nil {
		return nil, instance{}, "", err
	}
	if org == "" {
		return nil, instance{}, "", notFound()
	}
	d, i, err := p.service.readDirectory(ctx, org, owner)
	return d, i, org, err
}

func (p *portal) roleCredentials(r *http.Request, _ fields) (fields, error) {
	p.mu.Lock()
	p.cleanup(p.service.now())
	g, ok := p.tokens[r.Header.Get("X-Amz-Sso_bearer_token")]
	p.mu.Unlock()
	unauthorized := func() error { return fail(401, "UnauthorizedException", "The access token is invalid or expired.") }
	if !ok {
		return nil, unauthorized()
	}
	p.service.mu.Lock()
	defer p.service.mu.Unlock()
	d, i, org, err := p.directory(r.Context())
	if err != nil {
		return nil, err
	}
	if g.organization != org || d.Users[g.user] == nil {
		return nil, unauthorized()
	}
	account, role := r.URL.Query().Get("account_id"), r.URL.Query().Get("role_name")
	active, err := p.service.org.ActiveAccount(r.Context(), account)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, notFound()
	}
	for _, a := range d.Assignments {
		if a.AccountId != account {
			continue
		}
		if a.PrincipalType == "USER" && a.PrincipalId != g.user ||
			a.PrincipalType == "GROUP" && membership(d, a.PrincipalId, g.user) == "" {
			continue
		}
		ps := d.PermissionSets[a.PermissionSetArn]
		name, path := roleLocation(i, ps)
		if role != ps.Name && role != name {
			continue
		}
		arn := "arn:aws:iam::" + account + ":role" + path + name
		// STS uses the role's immutable ID and independently checks its trust.
		if _, exists := p.service.iam.RoleID(r.Context(), account, name); !exists {
			return nil, notFound()
		}
		credentials, err := p.sts.IssueIdentityCenterCredentials(r.Context(), arn, account, "sso-"+g.user, duration(ps.SessionDuration))
		if err != nil {
			return nil, err
		}
		return fields{"roleCredentials": fields{"accessKeyId": credentials.AccessKeyId, "secretAccessKey": credentials.SecretAccessKey,
			"sessionToken": credentials.SessionToken, "expiration": credentials.Expiration.UnixMilli()}}, nil
	}
	return nil, fail(403, "ForbiddenException", "The user has no assignment for this account and role.")
}
