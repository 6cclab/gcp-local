package elbv2

import (
	"cmp"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

var compare = cmp.Compare[string]

func invalid(format string, v ...any) error {
	return protocol.Errorf(400, "ValidationError", format, v...)
}
func fault(code, format string, v ...any) error { return protocol.Errorf(400, code, format, v...) }
func notFound(kind, arn string) error {
	return protocol.Errorf(400, kind+"NotFound", "%s '%s' not found", kind, arn)
}

var validName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,30}[A-Za-z0-9])?$`)

func (q session) get(kind, arn string) (*resource, error) {
	if r := q.items[arn]; r != nil && (kind == "" || r.Kind == kind) {
		return r, nil
	}
	if kind == "" {
		kind = "LoadBalancer"
	}
	return nil, notFound(kind, arn)
}

func (q session) arn(path string) string { return awslocal.MakeARN(Name, q.Region, q.Account, path) }

func (q session) add(kind, arn, parent, name string, data fields) *resource {
	r := &resource{Kind: kind, ARN: arn, Parent: parent, Name: name, Data: maps.Clone(data), Tags: map[string]string{}, Attributes: defaultAttributes(kind, data)}
	r.Data[kind+"Arn"] = arn
	assignPairs(r.Tags, data.list("Tags"))
	delete(r.Data, "Tags")
	q.items[arn] = r
	return r
}

func assignPairs(dst map[string]string, values []any) {
	for _, v := range values {
		if pair, ok := v.(map[string]any); ok {
			dst[fields(pair).str("Key")] = fields(pair).str("Value")
		}
	}
}

func pairs(values map[string]string) []fields {
	result := make([]fields, 0, len(values))
	for _, k := range slices.Sorted(maps.Keys(values)) {
		result = append(result, fields{"Key": k, "Value": values[k]})
	}
	return result
}

func isRead(op string) bool                  { return strings.HasPrefix(op, "Describe") }
func result(kind string, r *resource) fields { return fields{kind + "s": []fields{publicData(r)}} }

func publicData(r *resource) fields {
	key := "Actions"
	if r.Kind == "Listener" {
		key = "DefaultActions"
	} else if r.Kind != "Rule" {
		return r.Data
	}
	value := maps.Clone(r.Data)
	value[key] = publicActions(r.Data.list(key))
	return value
}

func (q session) call(op string, d fields) (fields, error) {
	switch op {
	case "CreateLoadBalancer":
		return q.createLB(d)
	case "CreateTargetGroup":
		return q.createGroup(d)
	case "CreateListener":
		return q.createListener(d)
	case "CreateRule":
		return q.createRule(d)
	case "CreateTrustStore":
		return q.createTrust(d)
	case "SetRulePriorities":
		return q.priorities(d)
	case "RegisterTargets", "DeregisterTargets", "DescribeTargetHealth":
		return q.targetOperation(op, d)
	case "AddTags", "RemoveTags", "DescribeTags":
		return q.tags(op, d)
	case "AddListenerCertificates", "RemoveListenerCertificates", "DescribeListenerCertificates":
		return q.certificates(op, d)
	}
	for _, kind := range []string{"LoadBalancer", "Listener", "Rule", "TargetGroup", "TrustStore"} {
		switch op {
		case "Describe" + kind + "s":
			return q.describe(kind, d)
		case "Delete" + kind:
			return nil, q.remove(kind, d.str(kind+"Arn"))
		case "Modify" + kind, "SetIpAddressType", "SetSubnets", "SetSecurityGroups":
			if strings.HasPrefix(op, "Set") && kind != "LoadBalancer" {
				continue
			}
			r, err := q.get(kind, d.str(kind+"Arn"))
			if err != nil {
				return nil, err
			}
			return q.modify(op, r, d)
		case "Describe" + kind + "Attributes", "Modify" + kind + "Attributes":
			r, err := q.get(kind, d.str(kind+"Arn"))
			if err != nil {
				return nil, err
			}
			assignPairs(r.Attributes, d.list("Attributes"))
			return fields{"Attributes": pairs(r.Attributes)}, nil
		}
	}
	return nil, invalid("Unknown operation %s", op)
}

func (q session) checkName(kind string, d fields) error {
	name := d.str("Name")
	if !validName.MatchString(name) {
		return invalid("The %s name '%s' is invalid", kind, name)
	}
	for _, r := range q.items.sorted(kind) {
		if r.Name == name {
			return fault("Duplicate"+kind+"Name", "A %s with the same name '%s' exists", kind, name)
		}
	}
	return nil
}

func (q session) createLB(d fields) (fields, error) {
	d.defaults(fields{"Type": "application", "Scheme": "internet-facing", "IpAddressType": "ipv4"})
	typ := d.str("Type")
	slug := "app"
	if typ == "network" {
		slug = "net"
	} else if typ != "application" {
		return nil, invalid("Unsupported load balancer type '%s'", typ)
	}
	name := d.str("Name")
	if strings.HasPrefix(name, "internal-") {
		return nil, invalid("Load balancer names cannot start with 'internal-'")
	}
	if scheme := d.str("Scheme"); scheme != "internet-facing" && scheme != "internal" {
		return nil, invalid("Invalid load balancer scheme '%s'", scheme)
	}
	for _, r := range q.items.sorted("LoadBalancer") {
		if r.Name == name && sameFields(r.Data, d, "Tags") {
			return result("LoadBalancer", r), nil
		}
	}
	if err := q.checkName("LoadBalancer", d); err != nil {
		return nil, err
	}
	suffix := id()[:16]
	r := q.add("LoadBalancer", q.arn("loadbalancer/"+slug+"/"+name+"/"+suffix), "", name, d)
	r.Data["LoadBalancerName"] = name
	r.Data["DNSName"] = name + "-" + suffix + "." + q.Region + ".elb.amazonaws.com"
	r.Data["CanonicalHostedZoneId"] = "ZLOCAL"
	r.Data["CreatedTime"] = protocol.At(q.now())
	r.Data["State"] = fields{"Code": "active"}
	r.Data["VpcId"] = "vpc-00000000000000000"
	r.Data["AvailabilityZones"] = zones(q.Region, d)
	if typ == "network" && len(d.list("SecurityGroups")) > 0 {
		r.Data["EnforceSecurityGroupInboundRulesOnPrivateLinkTraffic"] = "on"
	}
	return result("LoadBalancer", r), nil
}

func zones(region string, d fields) []fields {
	var result []fields
	for _, subnet := range d.list("Subnets") {
		result = append(result, fields{"SubnetId": subnet})
	}
	for _, item := range d.list("SubnetMappings") {
		m := item.(map[string]any)
		address := maps.Clone(m)
		delete(address, "SubnetId")
		zone := fields{"SubnetId": m["SubnetId"]}
		if len(address) != 0 {
			zone["LoadBalancerAddresses"] = []fields{address}
		}
		result = append(result, zone)
	}
	for i, z := range result {
		z["ZoneName"] = region + string(rune('a'+i))
	}
	return result
}

func (q session) createGroup(d fields) (fields, error) {
	d.defaults(fields{"TargetType": "instance"})
	typ := d.str("TargetType")
	if typ != "lambda" && typ != "ip" && typ != "instance" {
		return nil, invalid("Unsupported target type '%s'", typ)
	}
	p := d.str("Protocol")
	if typ != "lambda" && (!slices.Contains([]string{"HTTP", "HTTPS", "TCP", "TLS"}, p) ||
		d.num("Port") < 1 || d.num("Port") > 65535) {
		return nil, invalid("A valid protocol and port are required")
	}
	health := "HTTP"
	if typ != "lambda" && p != "HTTP" && p != "HTTPS" {
		health = "TCP"
	}
	interval, timeout, unhealthy := 30, 10, 2
	if p == "HTTP" {
		timeout = 6
	}
	if typ == "lambda" {
		interval, timeout, unhealthy = 35, 30, 5
	}
	d.defaults(fields{"HealthCheckEnabled": typ != "lambda", "HealthCheckIntervalSeconds": float64(interval), "HealthCheckTimeoutSeconds": float64(timeout), "HealthyThresholdCount": float64(5), "UnhealthyThresholdCount": float64(unhealthy), "HealthCheckProtocol": health})
	if typ != "lambda" {
		d.defaults(fields{"HealthCheckPort": "traffic-port", "IpAddressType": "ipv4"})
	}
	if p == "HTTP" || p == "HTTPS" {
		d.defaults(fields{"ProtocolVersion": "HTTP1"})
	}
	if d.str("HealthCheckProtocol") != "TCP" {
		matcher := "200"
		if health == "TCP" {
			matcher = "200-399"
		}
		d.defaults(fields{"HealthCheckPath": "/", "Matcher": fields{"HttpCode": matcher}})
	}
	if err := validateHealth(d); err != nil {
		return nil, err
	}
	name := d.str("Name")
	for _, r := range q.items.sorted("TargetGroup") {
		if r.Name != name {
			continue
		}
		if sameFields(r.Data, d, "Tags") {
			return q.groupResult(r), nil
		}
	}
	if err := q.checkName("TargetGroup", d); err != nil {
		return nil, err
	}
	r := q.add("TargetGroup", q.arn("targetgroup/"+name+"/"+id()[:16]), "", name, d)
	r.Data["TargetGroupName"] = name
	return q.groupResult(r), nil
}

func (q session) createListener(d fields) (fields, error) {
	lb, err := q.get("LoadBalancer", d.str("LoadBalancerArn"))
	if err != nil {
		return nil, err
	}
	data := maps.Clone(d)
	if err := q.validateListener(lb, "", data); err != nil {
		return nil, err
	}
	for _, r := range q.items.sorted("Listener") {
		if r.Parent == lb.ARN && r.Data.num("Port") == d.num("Port") {
			if sameFields(r.Data, data, "Tags") {
				return result("Listener", r), nil
			}
			return nil, fault("DuplicateListener", "A listener already exists on this port")
		}
	}
	r := q.add("Listener", strings.Replace(lb.ARN, ":loadbalancer/", ":listener/", 1)+"/"+id()[:16], lb.ARN, "", data)
	return result("Listener", r), nil
}

func (q session) validateListener(lb *resource, arn string, d fields) error {
	p := d.str("Protocol")
	network := lb.Data.str("Type") == "network"
	if d.num("Port") < 1 || d.num("Port") > 65535 {
		return invalid("Port must be between 1 and 65535")
	}
	if network && p != "TCP" && p != "TLS" || !network && p != "HTTP" && p != "HTTPS" {
		return fault("UnsupportedProtocol", "Protocol '%s' is not supported", p)
	}
	for _, r := range q.items.sorted("Listener") {
		if arn != "" && r.ARN != arn && r.Parent == lb.ARN && r.Data.num("Port") == d.num("Port") {
			return fault("DuplicateListener", "A listener already exists on this port")
		}
	}
	if p == "HTTPS" || p == "TLS" {
		d.defaults(fields{"SslPolicy": "ELBSecurityPolicy-2016-08"})
		certificates := d.list("Certificates")
		if len(certificates) != 1 {
			return invalid("Exactly one certificate must be specified for a secure listener")
		}
		if err := q.checkCertificate(fields(certificates[0].(map[string]any)).str("CertificateArn")); err != nil {
			return err
		}
	}
	if p == "HTTPS" {
		d.defaults(fields{"MutualAuthentication": fields{"Mode": "off"}})
		if mutual := d.obj("MutualAuthentication"); mutual.str("Mode") == "verify" {
			store, err := q.get("TrustStore", mutual.str("TrustStoreArn"))
			if err != nil {
				return err
			}
			mutual["TrustStoreAssociationStatus"] = "active"
			mutual["TrustStoreArn"] = store.ARN
		}
	}
	return q.validateActions(d.list("DefaultActions"), network)
}

func (q session) createRule(d fields) (fields, error) {
	l, err := q.get("Listener", d.str("ListenerArn"))
	if err != nil {
		return nil, err
	}
	if !httpProtocol(l.Data.str("Protocol")) {
		return nil, fault("UnsupportedProtocol", "Rules are supported only for application load balancers")
	}
	priority := d.num("Priority")
	if err := q.checkPriority(l.ARN, "", priority); err != nil {
		return nil, err
	}
	if err := validateConditions(d.list("Conditions")); err != nil {
		return nil, err
	}
	if err := q.validateActions(d.list("Actions"), false); err != nil {
		return nil, err
	}
	r := q.add("Rule", strings.Replace(l.ARN, ":listener/", ":listener-rule/", 1)+"/"+id()[:16], l.ARN, "", d)
	r.Data["Priority"], r.Data["IsDefault"] = strconv.Itoa(priority), false
	return result("Rule", r), nil
}

func (q session) createTrust(d fields) (fields, error) {
	if err := q.checkName("TrustStore", d); err != nil {
		return nil, err
	}
	name := d.str("Name")
	if q.opts.Objects == nil {
		return nil, fault("CaCertificatesBundleNotFound", "S3 is unavailable")
	}
	bundle, err := q.opts.Objects.GetObject(q.ctx, q.Account, q.Region, d.str("CaCertificatesBundleS3Bucket"),
		d.str("CaCertificatesBundleS3Key"), d.str("CaCertificatesBundleS3ObjectVersion"))
	if err != nil {
		return nil, fault("CaCertificatesBundleNotFound", "%v", err)
	}
	count := 0
	for remaining := bundle; len(remaining) != 0; {
		block, rest := pem.Decode(remaining)
		if block == nil {
			break
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if block.Type != "CERTIFICATE" || err != nil || !cert.IsCA {
			return nil, fault("InvalidCaCertificatesBundle", "The bundle must contain PEM-encoded CA certificates")
		}
		count++
		remaining = rest
	}
	if count == 0 {
		return nil, fault("InvalidCaCertificatesBundle", "No CA certificates found")
	}
	r := q.add("TrustStore", q.arn("truststore/"+name+"/"+id()[:16]), "", name, d)
	r.Data["Status"] = "ACTIVE"
	r.Data["NumberOfCaCertificates"] = count
	r.Data["CABundle"] = string(bundle)
	return result("TrustStore", r), nil
}

func (q session) defaultRule(l *resource) *resource {
	arn := strings.Replace(l.ARN, ":listener/", ":listener-rule/", 1) + "/0000000000000000"
	return &resource{Kind: "Rule", ARN: arn, Parent: l.ARN, Data: fields{"RuleArn": arn, "Priority": "default", "IsDefault": true, "Actions": l.Data["DefaultActions"]}}
}

func (q session) describe(kind string, d fields) (fields, error) {
	arns := d.list(kind + "Arns")
	names := d.list("Names")
	parent := d.str("LoadBalancerArn")
	parentKind := "LoadBalancer"
	if kind == "Rule" {
		parent = d.str("ListenerArn")
		parentKind = "Listener"
	}
	if parent != "" {
		if _, err := q.get(parentKind, parent); err != nil {
			return nil, err
		}
	}
	list := q.items.sorted(kind)
	if kind == "Rule" {
		for _, l := range q.items.sorted("Listener") {
			if httpProtocol(l.Data.str("Protocol")) {
				list = append(list, q.defaultRule(l))
			}
		}
		slices.SortFunc(list, func(a, b *resource) int {
			if n := cmp.Compare(a.Parent, b.Parent); n != 0 {
				return n
			}
			return cmp.Compare(rulePriority(a), rulePriority(b))
		})
	}
	if len(arns) > 0 || len(names) > 0 {
		for _, key := range append(slices.Clone(arns), names...) {
			if !slices.ContainsFunc(list, func(r *resource) bool { return r.ARN == key || r.Name == key }) {
				return nil, notFound(kind, key.(string))
			}
		}
	}
	var data []fields
	var ids []string
	for _, r := range list {
		if len(arns) > 0 && !slices.Contains(arns, any(r.ARN)) || len(names) > 0 && !slices.Contains(names, any(r.Name)) {
			continue
		}
		value := publicData(r)
		if kind == "TargetGroup" {
			value = q.groupData(r)
			if parent != "" && !slices.Contains(value["LoadBalancerArns"].([]string), parent) {
				continue
			}
		} else if parent != "" && r.Parent != parent {
			continue
		}
		data = append(data, value)
		ids = append(ids, r.ARN)
	}
	start := 0
	if marker := d.str("Marker"); marker != "" {
		start = slices.Index(ids, marker) + 1
		if start == 0 {
			return nil, invalid("Invalid marker")
		}
	}
	end := len(data)
	out := fields{}
	if size := d.num("PageSize"); size > 0 && start+size < end {
		end = start + size
		out["NextMarker"] = ids[end-1]
	}
	out[kind+"s"] = data[start:end]
	return out, nil
}

func (q session) groupData(r *resource) fields {
	value := maps.Clone(r.Data)
	arns := map[string]bool{}
	for _, item := range q.items {
		switch item.Kind {
		case "Listener":
			if references(item.Data.list("DefaultActions"), r.ARN) {
				arns[item.Parent] = true
			}
		case "Rule":
			if references(item.Data.list("Actions"), r.ARN) {
				arns[q.items[item.Parent].Parent] = true
			}
		}
	}
	value["LoadBalancerArns"] = slices.Sorted(maps.Keys(arns))
	return value
}

func (q session) groupResult(r *resource) fields {
	return fields{"TargetGroups": []fields{q.groupData(r)}}
}

func (q session) remove(kind, arn string) error {
	r := q.items[arn]
	if r == nil || r.Kind != kind {
		return nil
	}
	if kind == "TargetGroup" && len(q.groupData(r)["LoadBalancerArns"].([]string)) > 0 {
		return fault("ResourceInUse", "Target group '%s' is currently in use by a listener or a rule", arn)
	}
	if kind == "LoadBalancer" && r.Attributes["deletion_protection.enabled"] == "true" {
		return fault("OperationNotPermitted", "Load balancer '%s' cannot be deleted because deletion protection is enabled", arn)
	}
	if kind == "TrustStore" {
		for _, l := range q.items.sorted("Listener") {
			if l.Data.obj("MutualAuthentication").str("TrustStoreArn") == arn {
				return fault("TrustStoreInUse", "Trust store '%s' is in use", arn)
			}
		}
	}
	for _, child := range q.items {
		if child.Parent == arn {
			if err := q.remove(child.Kind, child.ARN); err != nil {
				return err
			}
		}
	}
	delete(q.items, arn)
	return nil
}

func (q session) modify(op string, r *resource, d fields) (fields, error) {
	for _, key := range []string{"DefaultActions", "Actions"} {
		keepOIDCSecret(r.Data.list(key), d.list(key))
	}
	wasChecking := r.Data.flag("HealthCheckEnabled")
	maps.Copy(r.Data, d)
	switch op {
	case "ModifyListener":
		lb := q.items[r.Parent]
		if err := q.validateListener(lb, r.ARN, r.Data); err != nil {
			return nil, err
		}
	case "ModifyRule":
		if d.flag("ResetTransforms") {
			delete(r.Data, "Transforms")
		}
		if err := validateConditions(r.Data.list("Conditions")); err != nil {
			return nil, err
		}
		if err := q.validateActions(r.Data.list("Actions"), false); err != nil {
			return nil, err
		}
	case "ModifyTargetGroup":
		if err := validateHealth(r.Data); err != nil {
			return nil, err
		}
		if r.Data.flag("HealthCheckEnabled") != wasChecking {
			for _, t := range r.Targets {
				if t.State == "draining" {
					continue
				}
				t.Next, t.Successes, t.Failures = q.now(), 0, 0
				if wasChecking {
					t.State, t.Reason = "unavailable", "Target.HealthCheckDisabled"
				} else {
					t.State, t.Reason = "initial", "Elb.InitialHealthChecking"
				}
			}
		}
		return q.groupResult(r), nil
	case "SetIpAddressType":
		return fields{"IpAddressType": r.Data["IpAddressType"]}, nil
	case "SetSubnets":
		r.Data["AvailabilityZones"] = zones(q.Region, d)
		for _, key := range []string{"Subnets", "SubnetMappings"} {
			if _, ok := d[key]; !ok {
				delete(r.Data, key)
			}
		}
		return r.Data, nil
	case "SetSecurityGroups":
		return fields{"SecurityGroupIds": r.Data["SecurityGroups"], "EnforceSecurityGroupInboundRulesOnPrivateLinkTraffic": r.Data["EnforceSecurityGroupInboundRulesOnPrivateLinkTraffic"]}, nil
	}
	return result(r.Kind, r), nil
}

func rulePriority(r *resource) int {
	if r.Data.flag("IsDefault") {
		return 50001
	}
	n, _ := strconv.Atoi(r.Data.str("Priority"))
	return n
}

func (q session) checkPriority(listener, except string, n int) error {
	if n < 1 || n > 50000 {
		return invalid("Priority must be between 1 and 50000")
	}
	for _, r := range q.items.sorted("Rule") {
		if r.Parent == listener && r.ARN != except && rulePriority(r) == n {
			return fault("PriorityInUse", "Priority '%d' is currently in use", n)
		}
	}
	return nil
}

func (q session) priorities(d fields) (fields, error) {
	var rules []*resource
	for _, entry := range d.list("RulePriorities") {
		p := fields(entry.(map[string]any))
		r, err := q.get("Rule", p.str("RuleArn"))
		if err != nil {
			return nil, err
		}
		r.Data["Priority"] = strconv.Itoa(p.num("Priority"))
		rules = append(rules, r)
	}
	var out []fields
	for _, r := range rules {
		if err := q.checkPriority(r.Parent, r.ARN, rulePriority(r)); err != nil {
			return nil, err
		}
		out = append(out, publicData(r))
	}
	return fields{"Rules": out}, nil
}

func (q session) tags(op string, d fields) (fields, error) {
	var descriptions []fields
	for _, value := range d.list("ResourceArns") {
		r, err := q.get("", value.(string))
		if err != nil {
			return nil, err
		}
		switch op {
		case "AddTags":
			assignPairs(r.Tags, d.list("Tags"))
		case "RemoveTags":
			for _, key := range d.list("TagKeys") {
				delete(r.Tags, key.(string))
			}
		}
		descriptions = append(descriptions, fields{"ResourceArn": r.ARN, "Tags": pairs(r.Tags)})
	}
	return fields{"TagDescriptions": descriptions}, nil
}

func (q session) certificates(op string, d fields) (fields, error) {
	r, err := q.get("Listener", d.str("ListenerArn"))
	if err != nil {
		return nil, err
	}
	var out []fields
	defaults := r.Data.list("Certificates")
	if len(defaults) > 0 {
		out = append(out, fields{"CertificateArn": fields(defaults[0].(map[string]any)).str("CertificateArn"), "IsDefault": true})
	}
	extra := r.Data.obj("ExtraCertificates")
	if extra == nil {
		extra = fields{}
		r.Data["ExtraCertificates"] = extra
	}
	for _, v := range d.list("Certificates") {
		arn := fields(v.(map[string]any)).str("CertificateArn")
		switch op {
		case "AddListenerCertificates":
			if !secure(r.Data.str("Protocol")) {
				return nil, invalid("Listener does not support certificates")
			}
			if err := q.checkCertificate(arn); err != nil {
				return nil, err
			}
			extra[arn] = true
		case "RemoveListenerCertificates":
			delete(extra, arn)
		}
	}
	for _, arn := range slices.Sorted(maps.Keys(extra)) {
		if len(out) == 0 || out[0].str("CertificateArn") != arn {
			out = append(out, fields{"CertificateArn": arn, "IsDefault": false})
		}
	}
	return fields{"Certificates": out}, nil
}

func defaultAttributes(kind string, d fields) map[string]string {
	switch kind {
	case "LoadBalancer":
		m := map[string]string{"deletion_protection.enabled": "false", "access_logs.s3.enabled": "false", "access_logs.s3.bucket": "", "access_logs.s3.prefix": "", "load_balancing.cross_zone.enabled": "true", "zonal_shift.config.enabled": "false"}
		if d.str("Type") == "application" {
			maps.Copy(m, map[string]string{"idle_timeout.timeout_seconds": "60", "client_keep_alive.seconds": "3600", "routing.http2.enabled": "true", "routing.http.drop_invalid_header_fields.enabled": "false", "routing.http.desync_mitigation_mode": "defensive", "routing.http.preserve_host_header.enabled": "false", "routing.http.xff_header_processing.mode": "append", "routing.http.xff_client_port.enabled": "false", "routing.http.x_amzn_tls_version_and_cipher_suite.enabled": "false", "waf.fail_open.enabled": "false", "connection_logs.s3.enabled": "false", "connection_logs.s3.bucket": "", "connection_logs.s3.prefix": ""})
		} else {
			m["load_balancing.cross_zone.enabled"] = "false"
			m["dns_record.client_routing_policy"] = "any_availability_zone"
		}
		return m
	case "TargetGroup":
		if d.str("TargetType") == "lambda" {
			return map[string]string{"lambda.multi_value_headers.enabled": "false"}
		}
		m := map[string]string{"deregistration_delay.timeout_seconds": "300", "stickiness.enabled": "false", "load_balancing.cross_zone.enabled": "use_load_balancer_configuration"}
		if httpProtocol(d.str("Protocol")) {
			maps.Copy(m, map[string]string{"stickiness.type": "lb_cookie", "stickiness.lb_cookie.duration_seconds": "86400", "stickiness.app_cookie.duration_seconds": "86400", "stickiness.app_cookie.cookie_name": "", "slow_start.duration_seconds": "0", "load_balancing.algorithm.type": "round_robin", "load_balancing.algorithm.anomaly_mitigation": "off"})
		} else {
			maps.Copy(m, map[string]string{"stickiness.type": "source_ip", "proxy_protocol_v2.enabled": "false", "preserve_client_ip.enabled": strconv.FormatBool(d.str("TargetType") == "instance"), "deregistration_delay.connection_termination.enabled": "false", "target_health_state.unhealthy.connection_termination.enabled": "true", "target_health_state.unhealthy.draining_interval_seconds": "0"})
		}
		return m
	default:
		return map[string]string{}
	}
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func sameFields(stored, requested fields, except string) bool {
	for key, value := range requested {
		if key != except && !sameJSON(stored[key], value) {
			return false
		}
	}
	return true
}

func (q session) checkCertificate(arn string) error {
	if q.opts.Certificate != nil {
		if _, err := q.opts.Certificate(q.Caller, arn); err == nil {
			return nil
		}
	}
	return fault("CertificateNotFound", "Certificate '%s' not found", arn)
}
