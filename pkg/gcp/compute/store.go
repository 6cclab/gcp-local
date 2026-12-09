package compute

// A generic store for Compute resources: every load balancer resource has a
// name, selfLink, id, creationTimestamp and kind, and lives in a scope
// (global, regional, or zonal). Changes return Compute operations.

import (
	"database/sql"
	"fmt"
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// linkPrefix starts every self link, as in Compute.
const linkPrefix = "https://www.googleapis.com/compute/v1/"

// collection describes one kind of resource.
type collection[T proto.Message] struct {
	s        *Service
	name     string // in URLs: backendServices
	kind     string // compute#backendService
	singular string // in messages: backend service
	newT     func() T
	// prepare checks a new or changed resource and fills its defaults.
	prepare func(project, scope string, res T) error
}

// scopeOf accepts an empty global scope, a region name, or a zonal scope.
func scopeOf(region string) string {
	if region == "" {
		return "global"
	}
	if strings.HasPrefix(region, "zones/") {
		return region
	}
	return "regions/" + region
}

// selfLink is a resource's full URL.
func selfLink(project, scope, coll, name string) string {
	return linkPrefix + "projects/" + project + "/" + scope + "/" + coll + "/" + name
}

// relative is a self link without its host: projects/P/global/x/y.
func relative(link string) string {
	if i := strings.Index(link, "/compute/v1/"); i >= 0 {
		return link[i+len("/compute/v1/"):]
	}
	if i := strings.Index(link, "/compute/beta/"); i >= 0 {
		return link[i+len("/compute/beta/"):]
	}
	return link
}

// canonical turns a reference (a URL, projects/P/..., or global/...) into a
// self link, as Compute does when it stores one. Bare names are left alone.
func canonical(project, ref string) string {
	if ref == "" {
		return ""
	}
	r := relative(ref)
	switch {
	case strings.HasPrefix(r, "projects/"):
	case strings.HasPrefix(r, "global/"), strings.HasPrefix(r, "regions/"), strings.HasPrefix(r, "zones/"):
		r = "projects/" + project + "/" + r
	default:
		return ref
	}
	return linkPrefix + r
}

// ref is a parsed self link.
type ref struct{ Project, Scope, Collection, Name string }

func (r ref) region() string {
	region, ok := strings.CutPrefix(r.Scope, "regions/")
	if ok {
		return region
	}
	return ""
}

// requireScopedRef checks a reference names a resource in scope: a regional
// resource's references stay in its region, a global one's are global.
func requireScopedRef(link, collection, scope, field string) error {
	r, ok := parseRef(link)
	if !ok || r.Scope != scope || (collection != "" && r.Collection != collection) {
		where := "global"
		if region, ok := strings.CutPrefix(scope, "regions/"); ok {
			where = "in " + region
		}
		return status.Errorf(codes.InvalidArgument, "Invalid value for field 'resource.%s': %q. It must name a resource that's %s, like the one referring to it.", field, link, where)
	}
	return nil
}

func parseRef(link string) (ref, bool) {
	p := strings.Split(relative(link), "/")
	switch {
	case len(p) == 5 && p[0] == "projects" && p[2] == "global":
		return ref{p[1], "global", p[3], p[4]}, true
	case len(p) == 6 && p[0] == "projects" && (p[2] == "regions" || p[2] == "zones"):
		return ref{p[1], p[2] + "/" + p[3], p[4], p[5]}, true
	}
	return ref{}, false
}

func notFound(project, scope, coll, name string) error {
	return status.Errorf(codes.NotFound, "The resource 'projects/%s/%s/%s/%s' was not found", project, scope, coll, name)
}

var namePattern = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

func checkProject(project string) error {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return status.Errorf(codes.InvalidArgument, "Invalid project ID %q.", project)
	}
	return nil
}

// ---- Fields every resource has ----

func strField(m proto.Message, name string) string {
	fd := m.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(name))
	if fd == nil || !m.ProtoReflect().Has(fd) {
		return ""
	}
	return m.ProtoReflect().Get(fd).String()
}

func setStr(m proto.Message, name, v string) {
	if fd := m.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(name)); fd != nil {
		m.ProtoReflect().Set(fd, protoreflect.ValueOfString(v))
	}
}

func setUint(m proto.Message, name string, v uint64) {
	if fd := m.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(name)); fd != nil {
		m.ProtoReflect().Set(fd, protoreflect.ValueOfUint64(v))
	}
}

func uintField(m proto.Message, name string) uint64 {
	fd := m.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(name))
	if fd == nil {
		return 0
	}
	return m.ProtoReflect().Get(fd).Uint()
}

// fingerprint is a short hash of a resource, which Compute returns so
// updates can check nothing changed since the read.
func fingerprint(m proto.Message) string {
	c := proto.Clone(m)
	setStr(c, "fingerprint", "")
	data, _ := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	h := fnv.New64a()
	h.Write(data)
	return strconv.FormatUint(h.Sum64(), 36)
}

// newID is a resource ID: unique enough, and stable once stored.
func (s *Service) newID() uint64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%d-%d", s.opts.Now().UnixNano(), s.seq.Add(1))
	return h.Sum64() >> 1
}

func setResourceScope(project, scope string, res proto.Message) {
	link := linkPrefix + "projects/" + project + "/" + scope
	if strings.HasPrefix(scope, "zones/") {
		setStr(res, "zone", link)
	} else if strings.HasPrefix(scope, "regions/") {
		setStr(res, "region", link)
	}
}

type resourceWriter interface {
	Exec(string, ...any) (sql.Result, error)
}

// ---- Storage ----

func (c collection[T]) database(project string) (*sql.DB, error) {
	if c.name == hierarchyFirewallStore {
		return c.s.hierarchicalFirewallDB()
	}
	return c.s.db(project)
}

func (c collection[T]) load(db resourceReader, scope, name string) (T, bool, error) {
	var spec string
	err := db.QueryRow(`SELECT spec FROM compute_resources WHERE collection = ? AND scope = ? AND name = ?`, c.name, scope, name).Scan(&spec)
	res := c.newT()
	if err == sql.ErrNoRows {
		return res, false, nil
	}
	if err != nil {
		return res, false, err
	}
	return res, true, protojson.Unmarshal([]byte(spec), res)
}

func (c collection[T]) save(db resourceWriter, scope string, res T) error {
	if cert, ok := any(res).(*computepb.SslCertificate); ok && cert.GetPrivateKey() != "" {
		sealed, err := c.s.sealComputeCertificate(cert)
		if err != nil {
			return err
		}
		res = any(sealed).(T)
	}
	data, err := protojson.Marshal(res)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO compute_resources (collection, scope, name, spec) VALUES (?, ?, ?, ?)
		ON CONFLICT (collection, scope, name) DO UPDATE SET spec = excluded.spec`, c.name, scope, strField(res, "name"), string(data))
	return err
}

func (c collection[T]) get(project, region, name string) (T, error) {
	var zero T
	if err := checkProject(project); err != nil {
		return zero, err
	}
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	db, err := c.database(project)
	if err != nil {
		return zero, err
	}
	res, found, err := c.load(db, scopeOf(region), name)
	if err == nil && !found {
		err = notFound(project, scopeOf(region), c.name, name)
	}
	return res, err
}

func (c collection[T]) list(project, region string) ([]T, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	db, err := c.database(project)
	if err != nil {
		return nil, err
	}
	return c.listLocked(db, scopeOf(region))
}

func (c collection[T]) listAll(project string) ([]T, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	db, err := c.database(project)
	if err != nil {
		return nil, err
	}
	return c.listLocked(db, "")
}

// An empty scope lists all scopes.
func (c collection[T]) listLocked(db resourceReader, scope string) ([]T, error) {
	query := `SELECT spec FROM compute_resources WHERE collection = ?`
	args := []any{c.name}
	if scope != "" {
		query += " AND scope = ?"
		args = append(args, scope)
	}
	rows, err := db.Query(query+" ORDER BY scope, name", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		res := c.newT()
		if err := protojson.Unmarshal([]byte(spec), res); err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, rows.Err()
}

// insert stores a new resource.
func (c collection[T]) insert(project, region string, in T) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	if any(in) == nil || !in.ProtoReflect().IsValid() {
		return nil, status.Errorf(codes.InvalidArgument, "The request needs a %s.", c.singular)
	}
	res := proto.Clone(in).(T)
	scope := scopeOf(region)
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	db, err := c.database(project)
	if err != nil {
		return nil, err
	}
	if err := c.initResource(db, project, scope, res); err != nil {
		return nil, err
	}
	link := strField(res, "self_link")
	if c.prepare != nil {
		if err := c.prepare(project, scope, res); err != nil {
			return nil, err
		}
	}
	if err := c.s.checkRefsLocked(project, res); err != nil {
		return nil, err
	}
	if fd := res.ProtoReflect().Descriptor().Fields().ByName("fingerprint"); fd != nil {
		setStr(res, "fingerprint", fingerprint(res))
	}
	if err := c.save(db, scope, res); err != nil {
		return nil, err
	}
	return c.s.opLocked(db, project, region, "insert", link, uintField(res, "id"))
}

// change applies fn to a stored resource and saves it.
func (c collection[T]) change(project, region, name, opType string, fn func(res T) error) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	scope := scopeOf(region)
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	db, err := c.database(project)
	if err != nil {
		return nil, err
	}
	res, found, err := c.load(db, scope, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, notFound(project, scope, c.name, name)
	}
	if err := fn(res); err != nil {
		return nil, err
	}
	canonicalize(project, res)
	if c.prepare != nil {
		if err := c.prepare(project, scope, res); err != nil {
			return nil, err
		}
	}
	if err := c.s.checkRefsLocked(project, res); err != nil {
		return nil, err
	}
	if fd := res.ProtoReflect().Descriptor().Fields().ByName("fingerprint"); fd != nil {
		setStr(res, "fingerprint", fingerprint(res))
	}
	if err := c.save(db, scope, res); err != nil {
		return nil, err
	}
	return c.s.opLocked(db, project, region, opType, strField(res, "self_link"), uintField(res, "id"))
}

// update replaces a resource (PUT), or merges into it (PATCH), keeping what
// the server manages.
func (c collection[T]) update(project, region, name string, in T, patch bool) (*computepb.Operation, error) {
	return c.updateWith(project, region, name, in, patch, mergePatch)
}

func (c collection[T]) updateWith(project, region, name string, in T, patch bool, merge func(dst, in protoreflect.Message)) (*computepb.Operation, error) {
	if any(in) == nil || !in.ProtoReflect().IsValid() {
		return nil, status.Errorf(codes.InvalidArgument, "The request needs a %s.", c.singular)
	}
	return c.change(project, region, name, map[bool]string{true: "patch", false: "update"}[patch], func(res T) error {
		if fp := strField(in, "fingerprint"); fp != "" && fp != strField(res, "fingerprint") {
			return status.Errorf(codes.FailedPrecondition, "The %s %s has changed since it was read (its fingerprint doesn't match). Read it again and retry.", c.singular, name)
		}
		keep := map[string]string{}
		for _, f := range []string{"kind", "self_link", "creation_timestamp", "region", "name"} {
			keep[f] = strField(res, f)
		}
		id := uintField(res, "id")
		if !patch {
			proto.Reset(res)
		}
		merge(res.ProtoReflect(), in.ProtoReflect())
		for f, v := range keep {
			if v != "" {
				setStr(res, f, v)
			}
		}
		setUint(res, "id", id)
		return nil
	})
}

// mergePatch applies a JSON merge patch, as Compute's PATCH does: fields set
// in patch replace those in dst, except messages, which merge field by field.
// A list replaces the whole list (proto.Merge would append to it).
func mergePatch(dst, patch protoreflect.Message) {
	patch.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() == protoreflect.MessageKind && !fd.IsList() && !fd.IsMap() && dst.Has(fd) {
			mergePatch(dst.Mutable(fd).Message(), v.Message())
			return true
		}
		dst.Set(fd, v)
		return true
	})
}

// delete removes a resource that nothing uses.
func (c collection[T]) delete(project, region, name string) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	scope := scopeOf(region)
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	db, err := c.database(project)
	if err != nil {
		return nil, err
	}
	res, found, err := c.load(db, scope, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, notFound(project, scope, c.name, name)
	}
	link := strField(res, "self_link")
	if policy, ok := any(res).(*computepb.FirewallPolicy); ok && len(policy.Associations) != 0 {
		return nil, status.Error(codes.FailedPrecondition, "Remove the firewall policy associations before deleting it.")
	}
	if user, err := c.s.userOfLocked(db, link); err != nil {
		return nil, err
	} else if user != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "The %s resource 'projects/%s/%s/%s/%s' is already being used by '%s'",
			strings.ReplaceAll(strings.ToLower(c.singular), " ", "_"), project, scope, c.name, name, relative(user))
	}
	if _, err := db.Exec(`DELETE FROM compute_resources WHERE collection = ? AND scope = ? AND name = ?`, c.name, scope, name); err != nil {
		return nil, err
	}
	return c.s.opLocked(db, project, region, "delete", link, uintField(res, "id"))
}

// ---- References ----

// refFields are the fields that point at other resources.
var refFields = map[string]bool{
	"target": true, "default_service": true, "service": true, "backend_service": true, "group": true,
	"url_map": true, "ssl_certificates": true, "ssl_policy": true, "health_checks": true, "security_policy": true, "edge_security_policy": true, "backup_pool": true,
	"vpn_gateway": true, "target_vpn_gateway": true, "peer_gcp_gateway": true, "peer_external_gateway": true,
	"router": true, "interconnect_attachment": true, "linked_vpn_tunnel": true, "linked_interconnect_attachment": true, "interconnect": true, "target_service": true, "nat_subnets": true, "attachment_target": true,
	"network": true, "subnetwork": true, "instance_template": true,
}

// canonicalize turns every reference in a resource into a self link.
func canonicalize(project string, m proto.Message) {
	walkRefs(m.ProtoReflect(), func(get func() string, set func(string)) { set(canonical(project, get())) })
}

// walkRefs calls fn for each reference field set in m, recursively.
func walkRefs(m protoreflect.Message, fn func(get func() string, set func(string))) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case refFields[string(fd.Name())] && fd.Kind() == protoreflect.StringKind && fd.IsList():
			list := v.List()
			for i := 0; i < list.Len(); i++ {
				i := i
				fn(func() string { return list.Get(i).String() }, func(s string) { list.Set(i, protoreflect.ValueOfString(s)) })
			}
		case refFields[string(fd.Name())] && fd.Kind() == protoreflect.StringKind:
			fn(func() string { return m.Get(fd).String() }, func(s string) { m.Set(fd, protoreflect.ValueOfString(s)) })
		case fd.Kind() == protoreflect.MessageKind && fd.IsList():
			list := v.List()
			for i := 0; i < list.Len(); i++ {
				walkRefs(list.Get(i).Message(), fn)
			}
		case fd.Kind() == protoreflect.MessageKind && !fd.IsMap():
			walkRefs(v.Message(), fn)
		}
		return true
	})
}

// managed lists the collections gcp-local stores, whose references it
// can check.
var managed = map[string]bool{
	"interconnects":           true,
	"serviceAttachments":      true,
	"interconnectAttachments": true,
	"vpnTunnels":              true,
	"externalVpnGateways":     true,
	"targetVpnGateways":       true,
	"vpnGateways":             true,
	"addresses":               true, "forwardingRules": true, "targetHttpProxies": true, "targetHttpsProxies": true,
	"targetTcpProxies": true, "targetSslProxies": true, "targetGrpcProxies": true, "targetPools": true, "securityPolicies": true,
	"urlMaps": true, "backendServices": true, "backendBuckets": true, "networkEndpointGroups": true, "sslCertificates": true,
	"healthChecks": true, "httpHealthChecks": true, "httpsHealthChecks": true, "sslPolicies": true, "instanceGroups": true,
	"networks": true, "subnetworks": true, "firewalls": true, "routers": true, "routes": true,
}

// checkRefsLocked makes sure a resource's references to other resources
// gcp-local stores point at ones that exist.
func (s *Service) checkRefsLocked(project string, m proto.Message) error {
	var missing string
	walkRefs(m.ProtoReflect(), func(get func() string, _ func(string)) {
		r, ok := parseRef(get())
		if !ok || !managed[r.Collection] || missing != "" {
			return
		}
		db, err := s.db(r.Project)
		if err != nil {
			missing = relative(get())
			return
		}
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM compute_resources WHERE collection = ? AND scope = ? AND name = ?`, r.Collection, r.Scope, r.Name).Scan(&n)
		if n == 0 {
			// Templates can refer to a project's implicit default VPC or
			// the default VPC's per-region subnet.
			if _, template := m.(*computepb.InstanceTemplate); template && r.Project == project && r.Name == "default" &&
				(r.Collection == "networks" || r.Collection == "subnetworks") {
				return
			}
			missing = relative(get())
		}
	})
	if missing != "" {
		return status.Errorf(codes.NotFound, "The resource '%s' was not found", missing)
	}
	return nil
}

// userOfLocked returns a resource in the project that references link, or "".
func (s *Service) userOfLocked(db *sql.DB, link string) (string, error) {
	return s.userOfExceptLocked(db, link, nil)
}

func (s *Service) userOfExceptLocked(db *sql.DB, link string, ignored map[string]bool) (string, error) {
	rows, err := db.Query(`SELECT collection, spec FROM compute_resources`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var coll, spec string
		if err := rows.Scan(&coll, &spec); err != nil {
			return "", err
		}
		if !strings.Contains(spec, link) {
			continue
		}
		m, ok := newOf(coll)
		if !ok || protojson.Unmarshal([]byte(spec), m) != nil {
			continue
		}
		used := false
		walkRefs(m.ProtoReflect(), func(get func() string, _ func(string)) { used = used || get() == link })
		if user := strField(m, "self_link"); used && !ignored[user] {
			return user, nil
		}
	}
	return "", rows.Err()
}

// newOf makes an empty resource of a collection.
func newOf(coll string) (proto.Message, bool) {
	switch coll {
	case "interconnects":
		return &computepb.Interconnect{}, true
	case "firewallPolicies":
		return &computepb.FirewallPolicy{}, true
	case "serviceAttachments":
		return &computepb.ServiceAttachment{}, true
	case "interconnectAttachments":
		return &computepb.InterconnectAttachment{}, true
	case "vpnTunnels":
		return &computepb.VpnTunnel{}, true
	case "externalVpnGateways":
		return &computepb.ExternalVpnGateway{}, true
	case "targetVpnGateways":
		return &computepb.TargetVpnGateway{}, true
	case "vpnGateways":
		return &computepb.VpnGateway{}, true
	case "addresses":
		return &computepb.Address{}, true
	case "instances":
		return &computepb.Instance{}, true
	case "instanceGroupManagers":
		return &computepb.InstanceGroupManager{}, true
	case "instanceTemplates":
		return &computepb.InstanceTemplate{}, true
	case "forwardingRules":
		return &computepb.ForwardingRule{}, true
	case "targetHttpProxies":
		return &computepb.TargetHttpProxy{}, true
	case "targetHttpsProxies":
		return &computepb.TargetHttpsProxy{}, true
	case "urlMaps":
		return &computepb.UrlMap{}, true
	case "backendServices":
		return &computepb.BackendService{}, true
	case "backendBuckets":
		return &computepb.BackendBucket{}, true
	case "networkEndpointGroups":
		return &computepb.NetworkEndpointGroup{}, true
	case "sslCertificates":
		return &computepb.SslCertificate{}, true
	case "healthChecks":
		return &computepb.HealthCheck{}, true
	case "sslPolicies":
		return &computepb.SslPolicy{}, true
	case "networks":
		return &computepb.Network{}, true
	case "subnetworks":
		return &computepb.Subnetwork{}, true
	case "firewalls":
		return &computepb.Firewall{}, true
	case "routers":
		return &computepb.Router{}, true
	case "routes":
		return &computepb.Route{}, true
	}
	return nil, false
}

// ---- Operations ----

// timeFormat is how Compute writes times.
const timeFormat = "2006-01-02T15:04:05.000-07:00"

// opLocked records a finished operation on a resource.
func (s *Service) opLocked(db resourceWriter, project, region, opType, target string, targetID uint64) (*computepb.Operation, error) {
	now := s.opts.Now().Format(timeFormat)
	scope := scopeOf(region)
	name := fmt.Sprintf("operation-%d-%x", s.opts.Now().UnixMilli(), s.newID()&0xffffffff)
	op := &computepb.Operation{
		Kind: proto.String("compute#operation"), Id: proto.Uint64(s.newID()), Name: proto.String(name),
		OperationType: proto.String(opType), TargetLink: proto.String(target), TargetId: proto.Uint64(targetID),
		Status: computepb.Operation_DONE.Enum(), Progress: proto.Int32(100), User: proto.String("gcp-local"),
		InsertTime: proto.String(now), StartTime: proto.String(now), EndTime: proto.String(now),
		SelfLink: proto.String(selfLink(project, scope, "operations", name)),
	}
	setResourceScope(project, scope, op)
	if project == hierarchyFirewallStore {
		op.SelfLink = proto.String(linkPrefix + "locations/global/operations/" + name)
	}
	data, err := protojson.Marshal(op)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`INSERT INTO compute_operations (scope, name, spec, created) VALUES (?, ?, ?, ?)`, scope, name, string(data), s.opts.Now().Unix()); err != nil {
		return nil, err
	}
	// Operations are kept a day, as Compute keeps them for a while.
	db.Exec(`DELETE FROM compute_operations WHERE created < ?`, s.opts.Now().Add(-24*time.Hour).Unix())
	return op, nil
}

func (s *Service) getOp(project, region, name string) (*computepb.Operation, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return readOperation(db, project, scopeOf(region), name)
}

func readOperation(db resourceReader, project, scope, name string) (*computepb.Operation, error) {
	var spec string
	err := db.QueryRow(`SELECT spec FROM compute_operations WHERE scope = ? AND name = ?`, scope, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return nil, notFound(project, scope, "operations", name)
	}
	if err != nil {
		return nil, err
	}
	op := &computepb.Operation{}
	return op, protojson.Unmarshal([]byte(spec), op)
}
