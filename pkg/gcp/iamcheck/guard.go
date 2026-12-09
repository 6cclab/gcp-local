package iamcheck

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	deny "cloud.google.com/go/iam/apiv2/iampb"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

// Options configures a Guard.
type Options struct {
	// ServiceEnabled checks whether a project enabled an API. Nil leaves
	// Service Usage enforcement off.
	ServiceEnabled func(project, service string) (bool, error)
	SkipIAM        bool
	// StateDir is where project databases (and their IAM policies) live.
	StateDir      string
	Now           func() time.Time
	CustomRoleHas func(role, permission string) bool
	DenyPolicies  func(project string) ([]*deny.Policy, error)
	// Tokens resolves bearer tokens.
	Tokens *Tokens
	// Account turns a service account name (by unique ID, or in project "-")
	// into projects/P/serviceAccounts/EMAIL, where its policy is kept. Nil
	// leaves names as they are.
	Account func(name string) (canonical string, ok bool)
	// Bucket returns a Cloud Storage bucket's project and IAM policy, and
	// false when there's no such bucket. Nil leaves bucket requests unchecked.
	Bucket func(bucket string) (project string, policy *iampb.Policy, ok bool)
	// Hierarchy gives the folders and organization above projects, and the
	// groups callers belong to. Nil leaves both out: a resource has only its
	// own policies and its project's.
	Hierarchy Hierarchy
}

// Guard checks requests against stored IAM policies.
type Guard struct {
	opts Options

	mu  sync.Mutex
	dbs map[string]*sql.DB
}

// New returns a Guard.
func New(opts Options) *Guard {
	return &Guard{opts: opts, dbs: map[string]*sql.DB{}}
}

// Close closes the project databases the guard opened.
func (g *Guard) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	var first error
	for _, db := range g.dbs {
		if err := db.Close(); err != nil && first == nil {
			first = err
		}
	}
	g.dbs = map[string]*sql.DB{}
	return first
}

// Error is a refused request.
type Error struct {
	// Unauthenticated is a 401: the caller sent no usable credentials.
	// Otherwise it's a 403: the caller is known and lacks the permission.
	Unauthenticated bool
	Permission      string
	Resource        string
	Principal       Principal
	message         string
}

func (e *Error) Error() string { return e.message }

// HTTPStatus is the HTTP code and Google's status name for the error.
func (e *Error) HTTPStatus() (int, string) {
	if e.Unauthenticated {
		return http.StatusUnauthorized, "UNAUTHENTICATED"
	}
	return http.StatusForbidden, "PERMISSION_DENIED"
}

// GRPC is the error as a gRPC status error.
func (e *Error) GRPC() error {
	if e.Unauthenticated {
		return status.Error(codes.Unauthenticated, e.message)
	}
	return status.Error(codes.PermissionDenied, e.message)
}

const hint = "gcp-local enforces IAM: send Authorization: Bearer gcp-local:user:EMAIL, or a token from a service account key or generateAccessToken."

const unauthenticated = "Request had invalid authentication credentials. Expected OAuth 2 access token, login cookie or other valid authentication credential. " + hint

func unauthError(perm, resource string, p Principal, msg string) *Error {
	return &Error{Unauthenticated: true, Permission: perm, Resource: resource, Principal: p, message: msg}
}

// denial builds the error for a missing permission, in Google's wording for
// the service the permission belongs to.
func denial(p Principal, perm, resource string) *Error {
	if p.Anonymous() && !strings.HasPrefix(perm, "storage.") {
		return unauthError(perm, resource, p, unauthenticated)
	}
	var msg string
	_, account, isAccount := strings.Cut(resource, "/serviceAccounts/")
	switch service, _, _ := strings.Cut(perm, "."); service {
	case "iam":
		if perm == ActAsPermission && isAccount {
			msg = fmt.Sprintf("Permission '%s' denied on service account %s (or it may not exist).", perm, account)
		} else {
			msg = fmt.Sprintf("Permission '%s' denied on resource (or it may not exist).", perm)
		}
	case "compute":
		msg = fmt.Sprintf("Required '%s' permission for '%s'", perm, resource)
	case "spanner":
		msg = fmt.Sprintf("Caller is missing IAM permission %s on resource %s.", perm, resource)
	case "datastore":
		msg = "Missing or insufficient permissions."
	case "bigquery":
		project, _, _ := strings.Cut(strings.TrimPrefix(resource, "projects/"), "/")
		msg = fmt.Sprintf("Access Denied: Project %s: User does not have %s permission in project %s.", project, perm, project)
	case "secretmanager":
		msg = fmt.Sprintf("Permission '%s' denied for resource '%s' (or it may not exist).", perm, resource)
	case "cloudkms":
		msg = fmt.Sprintf("Permission '%s' denied on resource '%s' (or it may not exist).", perm, resource)
	case "cloudtasks":
		msg = fmt.Sprintf("The principal (user or service account) lacks IAM permission \"%s\" for the resource \"%s\" (or the resource may not exist).", perm, resource)
	case "pubsub":
		msg = "User not authorized to perform this action."
	case "storage":
		noun := "bucket"
		switch {
		case strings.HasPrefix(perm, "storage.objects."):
			noun = "object"
		case strings.HasPrefix(resource, "projects/") && !strings.Contains(resource, "/buckets/"):
			noun = "project"
		}
		article := "the Google Cloud Storage " + noun
		if noun == "project" {
			article = "the Google Cloud project"
		}
		msg = fmt.Sprintf("%s does not have %s access to %s. Permission '%s' denied on resource (or it may not exist).", p, perm, article, perm)
	default:
		msg = fmt.Sprintf("Permission '%s' denied on resource '//cloudresourcemanager.googleapis.com/%s' (or it may not exist).", perm, resource)
	}
	if p.Anonymous() {
		// Cloud Storage answers an anonymous caller 401, in its own words.
		return unauthError(perm, resource, p, msg+" "+hint)
	}
	return &Error{Permission: perm, Resource: resource, Principal: p, message: msg}
}

type principalKey struct{}

// WithPrincipal returns a context carrying the caller.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the caller a Guard identified; anonymous if none.
func PrincipalFrom(ctx context.Context) Principal {
	p, _ := ctx.Value(principalKey{}).(Principal)
	return p
}

// Principal identifies the caller of a request from its bearer token.
func (g *Guard) Principal(r *http.Request) (Principal, error) {
	p, err := g.opts.Tokens.Resolve(BearerToken(r))
	if err != nil {
		return Principal{}, unauthError("", "", Principal{}, unauthenticated)
	}
	return p, nil
}

// projectDB opens a project's database (creating it if needed).
func (g *Guard) projectDB(project string) (*sql.DB, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if db, ok := g.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(g.opts.StateDir, project)
	if err != nil {
		return nil, err
	}
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	g.dbs[project] = db
	return db, nil
}

// policy returns the stored policy of a "projects/P/..." resource, nil when
// it has none or can't be read (so it grants nothing).
func (g *Guard) policy(resource string) *iampb.Policy {
	project, _, _ := strings.Cut(strings.TrimPrefix(resource, "projects/"), "/")
	db, err := g.projectDB(project)
	if err != nil {
		return nil
	}
	p, err := iampolicy.Get(db, resource, nil)
	if _, email, ok := strings.Cut(resource, "/serviceAccounts/"); ok {
		p, err = iampolicy.Get(db, email, p)
	}
	if err != nil {
		return nil
	}
	return p
}

func (g *Guard) evaluator() Evaluator {
	return Evaluator{CustomRoleHas: g.opts.CustomRoleHas, Project: func(project string) *iampb.Policy { return g.policy("projects/" + project) }}
}

// projectID turns the project part of a resource name into an ID: a project
// number resolves to the ID that has it.
func (g *Guard) projectID(idOrNumber string) (string, bool) {
	return gcplocal.ResolveProject(g.opts.StateDir, idOrNumber)
}

// Check reports whether the caller holds permission on a "projects/P/..."
// resource, looking at the policies of the resource and its ancestors
// (collections name the kinds of resource that have a policy).
func (g *Guard) Check(p Principal, permission, resource string, collections []string) *Error {
	return g.check(p, permission, resource, collections, nil)
}

type policyChange struct {
	ctx     context.Context
	request *iampb.SetIamPolicyRequest
}

func (g *Guard) check(p Principal, permission, resource string, collections []string, change *policyChange) *Error {
	if p.Admin {
		return nil
	}
	resource = g.canonical(resource)
	if isHierarchyResource(resource) {
		return g.checkHierarchy(p, permission, resource, change)
	}
	chain, ok := ancestors(resource, collections)
	if !ok {
		return denial(p, permission, resource)
	}
	project, ok := g.projectID(strings.Split(chain[len(chain)-1], "/")[1])
	if !ok {
		return denial(p, permission, resource)
	}
	var policies []*iampb.Policy
	for _, name := range chain {
		policies = append(policies, g.policy(g.rename(name, project)))
	}
	policies = append(policies, g.inherited("projects/"+project)...)
	attrs := g.attributes(permission, resource)
	if change != nil {
		cur := policies[0]
		if cur == nil || change.request.GetPolicy() == nil {
			return denial(p, permission, resource)
		}
		attrs.ModifiedGrantsByRole = changedRoles(cur, change.request)
		iampolicy.RecordPolicyCheck(change.ctx, cur.Etag)
	}
	if !g.allowedOn(p, permission, "projects/"+project, attrs, policies...) {
		return denial(p, permission, resource)
	}
	return nil
}

// canonical rewrites the service account in a resource name to its email.
func (g *Guard) canonical(resource string) string {
	if g.opts.Account == nil {
		return resource
	}
	segs := strings.Split(resource, "/")
	for i := 2; i+1 < len(segs); i += 2 {
		if segs[i] == "serviceAccounts" {
			if canon, ok := g.opts.Account(strings.Join(segs[:i+2], "/")); ok {
				return strings.Join(append(strings.Split(canon, "/"), segs[i+2:]...), "/")
			}
		}
	}
	return resource
}

// rename puts the project ID in a resource name that has the project's number.
func (g *Guard) rename(name, project string) string {
	segs := strings.Split(name, "/")
	segs[1] = project
	return strings.Join(segs, "/")
}

// CheckHTTP is Check for a handler that isn't proto-based (the gateway's
// project policies): it identifies the caller from the request.
func (g *Guard) CheckHTTP(r *http.Request, permission, resource string, collections []string) *Error {
	p, err := g.Principal(r)
	if err != nil {
		return err.(*Error)
	}
	return g.Check(p, permission, resource, collections)
}

// Authorize implements rest.Authorizer, and checks gRPC requests too.
func (g *Guard) Authorize(ctx context.Context, fullMethod string, in proto.Message) error {
	if err := g.checkService(ctx, fullMethod, in); err != nil {
		return err
	}
	p := PrincipalFrom(ctx)
	if p.Admin || g.opts.SkipIAM {
		return nil
	}
	mt, ok := lookup(fullMethod)
	if hint, _ := ctx.Value(apiHintKey{}).(string); hint != "" && strings.HasPrefix(fullMethod, "google.iam.v1.IAMPolicy.") {
		mt, ok = hintedIAM(hint, fullMethod)
	}
	if !ok {
		// Long-running operations, testIamPermissions: any known caller.
		if p.Anonymous() {
			return unauthError("", "", p, unauthenticated).GRPC()
		}
		return nil
	}
	resource := resourceName(in)
	if mt.compute {
		resource = computeResource(in)
	}
	if strings.HasPrefix(fullMethod, "google.iam.v2.Policies.") {
		attachment, _, ok := DenyAttachment(resource)
		if !ok {
			return status.Error(codes.InvalidArgument, "Invalid deny policy attachment point.")
		}
		resource = attachment
	}
	if strings.HasPrefix(mt.Perm, "iam.roles.") && (resource == "" || strings.HasPrefix(resource, "roles/")) {
		if !p.Anonymous() && (mt.Perm == "iam.roles.get" || mt.Perm == "iam.roles.list") {
			return nil
		}
	}
	perms := []string{mt.permissionFor(resource)}
	if mt.Dynamic != nil {
		perms = mt.Dynamic(in)
	}
	if perms[0] == "" {
		return denial(p, mt.Perm, resource).GRPC()
	}
	// A bucket, or a folder in one (the Storage Control API), is checked
	// against the bucket's policy, as the JSON API's requests are.
	if rest, isBucket := strings.CutPrefix(resource, "projects/_/buckets/"); isBucket && g.opts.Bucket != nil {
		bucket, _, _ := strings.Cut(rest, "/")
		for _, perm := range perms {
			if allowed, res := g.storageAllowed(p, storageCheck{perm: perm, bucket: bucket}, nil); !allowed {
				return denial(p, perm, res).GRPC()
			}
		}
		return nil
	}
	var change *policyChange
	if request, ok := in.(*iampb.SetIamPolicyRequest); ok {
		change = &policyChange{ctx, request}
	}
	for _, perm := range perms {
		if e := g.check(p, perm, resource, mt.Collections, change); e != nil {
			return e.GRPC()
		}
	}
	// A subscription can live in another project than its topic: attaching
	// it is checked on the topic, against the topic's own project.
	if fullMethod == createSubscription {
		topic := in.ProtoReflect().Get(in.ProtoReflect().Descriptor().Fields().ByName("topic")).String()
		if e := g.Check(p, "pubsub.topics.attachSubscription", topic, pubsubCollections); e != nil {
			return e.GRPC()
		}
	}
	if e := g.checkSharedVPCUse(p, in); e != nil {
		return e
	}
	if e := g.checkActAs(ctx, p, fullMethod, in); e != nil {
		return e.GRPC()
	}
	return nil
}

const createSubscription = "google.pubsub.v1.Subscriber.CreateSubscription"

var _ rest.Authorizer = (*Guard)(nil)

// Wrap guards a service whose API is proto-based (gRPC and REST on one
// port): it identifies the caller, rejects a bad token, checks gRPC requests
// and has the REST handlers check theirs.
func (g *Guard) Wrap(next http.Handler) http.Handler {
	return g.wrap(next, nil, "")
}

// WrapStorage guards Cloud Storage, whose JSON and XML routes are written
// by hand, so storageRoute maps them to permissions.
func (g *Guard) WrapStorage(next http.Handler) http.Handler {
	return g.wrap(next, g.checkStorage, "storage")
}

// wrap is Wrap with a check for the REST routes that aren't proto-based,
// and the permission prefix of the API behind it (apiHintKey), for the IAM
// policy methods several APIs share.
func (g *Guard) wrap(next http.Handler, check func(Principal, *http.Request) error, hint string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isGRPC := r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
		p := Principal{Admin: true}
		if !g.opts.SkipIAM {
			var err error
			p, err = g.Principal(r)
			if err != nil {
				writeDenied(w, err.(*Error), isGRPC)
				return
			}
		}
		ctx := rest.WithAuthorizer(iampolicy.WithTester(WithPrincipal(r.Context(), p), g), g)
		if hint != "" {
			ctx = context.WithValue(ctx, apiHintKey{}, hint)
		}
		r = r.WithContext(iampolicy.WithPolicyCheck(ctx))
		switch {
		case isGRPC:
			if e := g.checkGRPC(w, r, p); e != nil {
				writeRequestStatus(w, e, true)
				return
			}
		case check != nil:
			if e := check(p, r); e != nil {
				writeRequestStatus(w, e, false)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// maxGRPCMessage is the largest request message read to find its resource.
const maxGRPCMessage = 64 << 20

// checkGRPC reads the request's first message, checks it, and puts it back.
func (g *Guard) checkGRPC(w http.ResponseWriter, r *http.Request, p Principal) error {
	if p.Admin && g.opts.ServiceEnabled == nil {
		return nil
	}
	service, method, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	full := service + "." + method
	var in proto.Message
	if _, ok := lookup(full); ok || g.opts.ServiceEnabled != nil {
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service))
		sd, isService := desc.(protoreflect.ServiceDescriptor)
		if err != nil || !isService || sd.Methods().ByName(protoreflect.Name(method)) == nil {
			return nil // not a method this build knows: the server answers Unimplemented
		}
		mt, err := protoregistry.GlobalTypes.FindMessageByName(sd.Methods().ByName(protoreflect.Name(method)).Input().FullName())
		if err != nil {
			return nil
		}
		var head [5]byte
		if _, err := io.ReadFull(r.Body, head[:]); err != nil {
			return nil // no message: the server rejects it
		}
		n := binary.BigEndian.Uint32(head[1:])
		if head[0] != 0 || n > maxGRPCMessage {
			return &Error{Permission: "", Principal: p, message: "gcp-local checks IAM on uncompressed requests under 64 MB only."}
		}
		buf := make([]byte, 5+n)
		copy(buf, head[:])
		if _, err := io.ReadFull(r.Body, buf[5:]); err != nil {
			return nil
		}
		in = mt.New().Interface()
		if err := proto.Unmarshal(buf[5:], in); err != nil {
			return nil
		}
		r.Body = readCloser{io.MultiReader(bytes.NewReader(buf), r.Body), r.Body}
	}
	if err := g.Authorize(r.Context(), full, in); err != nil {
		st := status.Convert(err)
		if len(st.Details()) > 0 {
			return err
		}
		return &Error{Unauthenticated: st.Code() == codes.Unauthenticated, Principal: p, message: st.Message()}
	}
	return nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// checkStorage checks a Cloud Storage request.
func (g *Guard) checkStorage(p Principal, r *http.Request) error {
	if (p.Admin && g.opts.ServiceEnabled == nil) || g.opts.Bucket == nil {
		return nil
	}
	checks, covered := storageRoute(r)
	if !covered {
		return nil
	}
	if g.opts.ServiceEnabled != nil {
		for _, c := range checks {
			project := c.project
			if c.bucket != "" {
				project, _, _ = g.opts.Bucket(c.bucket)
			}
			if err := g.checkServiceResource("storage", "projects/"+project); err != nil {
				return err
			}
		}
	}
	if p.Admin {
		return nil
	}
	if len(checks) == 0 && p.Anonymous() {
		return unauthError("", "", p, unauthenticated)
	}
	for _, c := range checks {
		if c.perm == "storage.objects.create" && c.object == "" && strings.HasPrefix(r.URL.Path, "/upload/storage/v1/") {
			c.object = storage.UploadObjectName(r)
		}
		var change *policyChange
		if c.perm == "storage.buckets.setIamPolicy" && strings.HasSuffix(r.URL.Path, "/iam") && r.Method == http.MethodPut {
			data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				return denial(p, c.perm, c.bucket)
			}
			r.Body = readCloser{bytes.NewReader(data), r.Body}
			var policy iampb.Policy
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, &policy); err == nil {
				change = &policyChange{r.Context(), &iampb.SetIamPolicyRequest{Policy: &policy}}
			}
		}
		if allowed, resource := g.storageAllowed(p, c, change); !allowed {
			return denial(p, c.perm, resource)
		}
	}
	return nil
}

// storageAllowed reports whether p holds c's permission, on its bucket and
// the bucket's project (or on its project), and names the resource. A
// bucket that doesn't exist is allowed: the service answers 404.
func (g *Guard) storageAllowed(p Principal, c storageCheck, change *policyChange) (bool, string) {
	var policies []*iampb.Policy
	resource, project := "projects/"+c.project, c.project
	if c.bucket != "" {
		var pol *iampb.Policy
		var ok bool
		if project, pol, ok = g.opts.Bucket(c.bucket); !ok {
			return true, ""
		}
		resource = "projects/_/buckets/" + c.bucket
		if c.object != "" {
			resource += "/objects/" + c.object
		}
		policies = append(policies, pol)
	}
	id, ok := g.projectID(project)
	scope := ""
	if ok {
		scope = "projects/" + id
		policies = append(policies, g.policy(scope))
		policies = append(policies, g.inherited(scope)...)
	}
	attrs := g.attributes(c.perm, resource)
	if change != nil {
		attrs.ModifiedGrantsByRole = changedRoles(policies[0], change.request)
		iampolicy.RecordPolicyCheck(change.ctx, policies[0].Etag)
	}
	return g.allowedOn(p, c.perm, scope, attrs, policies...), resource
}

// Holds answers testIamPermissions when IAM is enforced: the permissions
// the caller holds on resource (a bucket's projects/_/buckets/B, or any
// projects/P/... name), checked as a request needing each would be.
// Allowed reports whether member ("serviceAccount:…") holds permission on
// resource, for a service acting as that member: Cloud Storage publishing
// notifications as its service agent.
func (g *Guard) Allowed(member, permission, resource string) bool {
	return g.Check(Principal{Member: member}, permission, resource, allCollections) == nil
}

func (g *Guard) Holds(ctx context.Context, resource string, permissions []string) []string {
	p := PrincipalFrom(ctx)
	if p.Admin {
		return permissions
	}
	held := []string{}
	for _, perm := range permissions {
		ok := false
		if bucket, isBucket := strings.CutPrefix(resource, "projects/_/buckets/"); isBucket {
			ok = g.opts.Bucket != nil && !strings.Contains(bucket, "/")
			if ok {
				ok, _ = g.storageAllowed(p, storageCheck{perm: perm, bucket: bucket}, nil)
			}
		} else {
			ok = g.Check(p, perm, resource, allCollections) == nil
		}
		if ok {
			held = append(held, perm)
		}
	}
	return held
}

// writeDenied answers a refused request in the protocol it came in.
func writeDenied(w http.ResponseWriter, e *Error, isGRPC bool) {
	if isGRPC {
		code := codes.PermissionDenied
		if e.Unauthenticated {
			code = codes.Unauthenticated
		}
		h := w.Header()
		h.Set("Content-Type", "application/grpc")
		h.Set("Grpc-Status", fmt.Sprint(int(code)))
		h.Set("Grpc-Message", encodeGRPCMessage(e.message))
		w.WriteHeader(http.StatusOK)
		return
	}
	code, name := e.HTTPStatus()
	reason := "forbidden"
	if e.Unauthenticated {
		reason = "required"
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if e.Unauthenticated {
		w.Header().Set("WWW-Authenticate", `Bearer realm="gcp-local"`)
	}
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": code, "message": e.message, "status": name,
		"errors": []map[string]string{{"message": e.message, "domain": "global", "reason": reason}},
	}})
}

// encodeGRPCMessage percent-encodes a grpc-message value.
func encodeGRPCMessage(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7e || c == '%' {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// CheckPolicyHTTP authorizes a change to a gateway project policy.
func (g *Guard) CheckPolicyHTTP(r *http.Request, req *iampb.SetIamPolicyRequest) *Error {
	return g.CheckSetPolicyHTTP(r, "resourcemanager.projects.setIamPolicy", req)
}

// CheckSetPolicyHTTP authorizes a change to the policy of a project, folder
// or organization, which needs permission on req's resource.
func (g *Guard) CheckSetPolicyHTTP(r *http.Request, permission string, req *iampb.SetIamPolicyRequest) *Error {
	p, err := g.Principal(r)
	if err != nil {
		return err.(*Error)
	}
	return g.check(p, permission, req.GetResource(), nil, &policyChange{r.Context(), req})
}

func changedRoles(cur *iampb.Policy, req *iampb.SetIamPolicyRequest) []string {
	// Merge validates requests at the write. For authorization, an invalid
	// request cannot change any grants, and is still rejected by the writer.
	if len(req.GetUpdateMask().GetPaths()) != 0 && !slices.Contains(req.GetUpdateMask().GetPaths(), "bindings") {
		return []string{}
	}
	return iampolicy.ModifiedRoles(cur, req.GetPolicy())
}

// AllowedOnBucket reports whether a service principal can act on a bucket.
func (g *Guard) AllowedOnBucket(member, permission, bucket string) bool {
	ok, _ := g.storageAllowed(Principal{Member: member}, storageCheck{perm: permission, bucket: bucket}, nil)
	return ok
}
