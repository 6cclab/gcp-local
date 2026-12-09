package route53

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/miekg/dns"
)

func testService(t *testing.T) (*Service, *awstest.Stack, func(time.Duration)) {
	t.Helper()
	edge := awstest.New(t)
	var seconds atomic.Int64
	start := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return start.Add(time.Duration(seconds.Load()) * time.Second) }
	s := Open(edge.StateDir, clock)
	t.Cleanup(func() { s.Close() })
	edge.Edge.Handle("route53", s.Handler())
	return s, edge, func(d time.Duration) { seconds.Add(int64(d / time.Second)) }
}

func zoneFor(t *testing.T, c *sdk.Client, name string) *sdk.CreateHostedZoneOutput {
	t.Helper()
	out, err := c.CreateHostedZone(t.Context(), &sdk.CreateHostedZoneInput{Name: aws.String(name), CallerReference: aws.String(name)})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func change(t *testing.T, c *sdk.Client, zone *string, items ...types.Change) (*sdk.ChangeResourceRecordSetsOutput, error) {
	t.Helper()
	return c.ChangeResourceRecordSets(t.Context(), &sdk.ChangeResourceRecordSetsInput{HostedZoneId: zone, ChangeBatch: &types.ChangeBatch{Changes: items}})
}

func address(name, data string) *types.ResourceRecordSet {
	return &types.ResourceRecordSet{Name: aws.String(name), Type: types.RRTypeA, TTL: aws.Int64(60), ResourceRecords: []types.ResourceRecord{{Value: aws.String(data)}}}
}

func TestSDKZonesAndChanges(t *testing.T) {
	_, edge, step := testService(t)
	ctx := t.Context()
	client := sdk.NewFromConfig(edge.Config())
	zone := zoneFor(t, client, "Example.Test")
	zid := zone.HostedZone.Id
	if aws.ToString(zone.HostedZone.Name) != "example.test." || len(zone.DelegationSet.NameServers) != 4 {
		t.Fatalf("created zone: %+v, %+v", zone.HostedZone, zone.DelegationSet)
	}
	checkStatus := func(want types.ChangeStatus) {
		t.Helper()
		out, err := client.GetChange(ctx, &sdk.GetChangeInput{Id: zone.ChangeInfo.Id})
		if err != nil || out.ChangeInfo.Status != want {
			t.Fatalf("GetChange wanted %s: %+v, %v", want, out, err)
		}
	}
	checkStatus(types.ChangeStatusPending)
	step(time.Second)
	checkStatus(types.ChangeStatusInsync)
	waiter := sdk.NewResourceRecordSetsChangedWaiter(client)
	if err := waiter.Wait(ctx, &sdk.GetChangeInput{Id: zone.ChangeInfo.Id}, time.Second); err != nil {
		t.Fatal(err)
	}

	apex, err := client.ListResourceRecordSets(ctx, &sdk.ListResourceRecordSetsInput{HostedZoneId: zid})
	if err != nil || len(apex.ResourceRecordSets) != 2 || apex.ResourceRecordSets[0].Type != types.RRTypeNs || apex.ResourceRecordSets[1].Type != types.RRTypeSoa {
		t.Fatalf("apex records: %+v, %v", apex, err)
	}
	for i, record := range apex.ResourceRecordSets[0].ResourceRecords {
		if aws.ToString(record.Value) != zone.DelegationSet.NameServers[i]+"." {
			t.Fatal("delegation and NS record differ")
		}
	}

	a := address("a.example.test.", "192.0.2.1")
	b := address("b.example.test.", "192.0.2.2")
	ca := types.Change{Action: types.ChangeActionCreate, ResourceRecordSet: a}
	cb := types.Change{Action: types.ChangeActionCreate, ResourceRecordSet: b}
	if _, err := change(t, client, zid, ca); err != nil {
		t.Fatal(err)
	}
	if _, err := change(t, client, zid, cb, ca); err == nil {
		t.Fatal("duplicate create succeeded")
	} else {
		var invalid *types.InvalidChangeBatch
		if !errors.As(err, &invalid) || !strings.Contains(aws.ToString(invalid.Message), "but it already exists") || len(invalid.Messages) != 1 {
			t.Fatalf("duplicate create: %v", err)
		}
	}
	_, err = change(t, client, zid, types.Change{Action: types.ChangeActionDelete, ResourceRecordSet: b})
	var invalid *types.InvalidChangeBatch
	if !errors.As(err, &invalid) || !strings.Contains(aws.ToString(invalid.Message), "but it was not found") {
		t.Fatalf("batch was not atomic: %v", err)
	}

	updated := address("a.example.test.", "192.0.2.3")
	if _, err := change(t, client, zid, types.Change{Action: types.ChangeActionUpsert, ResourceRecordSet: updated}, cb); err != nil {
		t.Fatal(err)
	}
	first, err := client.ListResourceRecordSets(ctx, &sdk.ListResourceRecordSetsInput{HostedZoneId: zid, MaxItems: aws.Int32(1), StartRecordName: a.Name, StartRecordType: types.RRTypeA})
	if err != nil || !first.IsTruncated || len(first.ResourceRecordSets) != 1 || aws.ToString(first.ResourceRecordSets[0].ResourceRecords[0].Value) != "192.0.2.3" || aws.ToString(first.NextRecordName) != aws.ToString(b.Name) {
		t.Fatalf("first record page: %+v, %v", first, err)
	}
	last, err := client.ListResourceRecordSets(ctx, &sdk.ListResourceRecordSetsInput{HostedZoneId: zid, StartRecordName: first.NextRecordName, StartRecordType: first.NextRecordType})
	if err != nil || last.IsTruncated || len(last.ResourceRecordSets) != 1 || aws.ToString(last.ResourceRecordSets[0].Name) != aws.ToString(b.Name) {
		t.Fatalf("last record page: %+v, %v", last, err)
	}
	_, err = client.DeleteHostedZone(ctx, &sdk.DeleteHostedZoneInput{Id: zid})
	var nonempty *types.HostedZoneNotEmpty
	if !errors.As(err, &nonempty) {
		t.Fatalf("delete nonempty: %v", err)
	}

	other := sdk.NewFromConfig(edge.ConfigAs("123456789012", "test", ""))
	_, err = other.GetHostedZone(ctx, &sdk.GetHostedZoneInput{Id: zid})
	var missing *types.NoSuchHostedZone
	if !errors.As(err, &missing) {
		t.Fatalf("cross-account GetHostedZone: %v", err)
	}
	if _, err := change(t, client, zid, types.Change{Action: types.ChangeActionDelete, ResourceRecordSet: updated}, types.Change{Action: types.ChangeActionDelete, ResourceRecordSet: b}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.DeleteHostedZone(ctx, &sdk.DeleteHostedZoneInput{Id: zid}); err != nil {
		t.Fatal(err)
	}
}

func TestHealthFailoverUDP(t *testing.T) {
	s, edge, step := testService(t)
	client := sdk.NewFromConfig(edge.ConfigAs("123456789012", "test", ""))
	ctx := t.Context()
	var passing atomic.Bool
	passing.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !passing.Load() {
			w.WriteHeader(503)
		}
	}))
	t.Cleanup(server.Close)
	host, portString, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portString)
	h, err := client.CreateHealthCheck(ctx, &sdk.CreateHealthCheckInput{CallerReference: aws.String("check"), HealthCheckConfig: &types.HealthCheckConfig{
		Type: types.HealthCheckTypeHttp, IPAddress: aws.String(host), Port: aws.Int32(int32(port)), FailureThreshold: aws.Int32(1), RequestInterval: aws.Int32(10),
	}})
	if err != nil {
		t.Fatal(err)
	}
	child := aws.ToString(h.HealthCheck.Id)
	calc, err := client.CreateHealthCheck(ctx, &sdk.CreateHealthCheckInput{CallerReference: aws.String("calculated"), HealthCheckConfig: &types.HealthCheckConfig{
		Type: types.HealthCheckTypeCalculated, HealthThreshold: aws.Int32(1), ChildHealthChecks: []string{child},
	}})
	if err != nil {
		t.Fatal(err)
	}
	zone := zoneFor(t, client, "udp.example")
	primary := address("www.udp.example.", "192.0.2.10")
	secondary := address("www.udp.example.", "192.0.2.20")
	primary.SetIdentifier, primary.Failover, primary.HealthCheckId = aws.String("primary"), types.ResourceRecordSetFailoverPrimary, calc.HealthCheck.Id
	secondary.SetIdentifier, secondary.Failover = aws.String("secondary"), types.ResourceRecordSetFailoverSecondary
	alias := &types.ResourceRecordSet{Name: aws.String("alias.udp.example."), Type: types.RRTypeA, AliasTarget: &types.AliasTarget{DNSName: primary.Name, HostedZoneId: zone.HostedZone.Id, EvaluateTargetHealth: false}}
	_, err = change(t, client, zone.HostedZone.Id, types.Change{Action: types.ChangeActionCreate, ResourceRecordSet: primary},
		types.Change{Action: types.ChangeActionCreate, ResourceRecordSet: secondary}, types.Change{Action: types.ChangeActionCreate, ResourceRecordSet: alias})
	if err != nil {
		t.Fatal(err)
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop, err := s.ServeUDP(pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
	resolver := &dns.Client{Timeout: time.Second}
	ask := func(name string) *dns.Msg {
		t.Helper()
		msg, _, err := resolver.Exchange(new(dns.Msg).SetQuestion(name, dns.TypeA), pc.LocalAddr().String())
		if err != nil {
			t.Fatal(err)
		}
		return msg
	}
	assertAddress := func(name, want string) {
		t.Helper()
		out := ask(name)
		if !out.Authoritative || len(out.Answer) != 1 || !strings.HasSuffix(out.Answer[0].String(), "\t"+want) {
			t.Fatalf("query %s got %s, want %s", name, out, want)
		}
	}
	metrics := new(metricRecorder)
	s.SetMetricSink(metrics)
	s.Tick(ctx)
	assertAddress("www.udp.example.", "192.0.2.10")
	assertAddress("alias.udp.example.", "192.0.2.10")
	passing.Store(false)
	step(9 * time.Second)
	s.Tick(ctx)
	assertAddress("www.udp.example.", "192.0.2.10")
	step(time.Second)
	s.Tick(ctx)
	assertAddress("www.udp.example.", "192.0.2.20")
	assertAddress("alias.udp.example.", "192.0.2.20")
	status, err := client.GetHealthCheckStatus(ctx, &sdk.GetHealthCheckStatusInput{HealthCheckId: h.HealthCheck.Id})
	if err != nil || len(status.HealthCheckObservations) != 1 || !strings.Contains(aws.ToString(status.HealthCheckObservations[0].StatusReport.Status), "HTTP status 503") {
		t.Fatalf("health observations: %+v, %v", status, err)
	}
	if !slices.ContainsFunc(metrics.metrics, func(m awslocal.Metric) bool {
		return m.Namespace == "AWS/Route53" && m.Name == "HealthCheckStatus" && m.Value == 0 && m.Dimensions["HealthCheckId"] == child
	}) {
		t.Fatalf("missing failed health metric: %+v", metrics.metrics)
	}
	if out := ask("outside.example."); out.Rcode != dns.RcodeRefused || out.Authoritative {
		t.Fatalf("outside query: %s", out)
	}
}

func TestSDKZoneSettings(t *testing.T) {
	s, edge, _ := testService(t)
	ctx := t.Context()
	c := sdk.NewFromConfig(edge.Config())
	public := zoneFor(t, c, "public.example")
	vpc := &types.VPC{VPCId: aws.String("vpc-123"), VPCRegion: types.VPCRegionUsWest2}
	private, err := c.CreateHostedZone(ctx, &sdk.CreateHostedZoneInput{Name: aws.String("private.example"), CallerReference: aws.String("private"), VPC: vpc})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AssociateVPCWithHostedZone(ctx, &sdk.AssociateVPCWithHostedZoneInput{
		HostedZoneId: private.HostedZone.Id, VPC: &types.VPC{VPCId: aws.String("vpc-456"), VPCRegion: types.VPCRegionUsEast1},
	}); err != nil {
		t.Fatal(err)
	}
	z, err := c.GetHostedZone(ctx, &sdk.GetHostedZoneInput{Id: private.HostedZone.Id})
	if err != nil || !z.HostedZone.Config.PrivateZone || len(z.VPCs) != 2 || z.DelegationSet != nil {
		t.Fatalf("private zone: %+v, %v", z, err)
	}
	if out := s.Answer(new(dns.Msg).SetQuestion("private.example.", dns.TypeNS)); out.Rcode != dns.RcodeRefused {
		t.Fatalf("private DNS query: %s", out)
	}
	first, err := c.ListHostedZonesByName(ctx, &sdk.ListHostedZonesByNameInput{MaxItems: aws.Int32(1)})
	if err != nil || !first.IsTruncated || aws.ToString(first.NextDNSName) != "public.example." {
		t.Fatalf("zone page: %+v, %v", first, err)
	}
	last, err := c.ListHostedZonesByName(ctx, &sdk.ListHostedZonesByNameInput{DNSName: first.NextDNSName, HostedZoneId: first.NextHostedZoneId})
	if err != nil || len(last.HostedZones) != 1 || aws.ToString(last.HostedZones[0].Id) != aws.ToString(public.HostedZone.Id) {
		t.Fatalf("next zone page: %+v, %v", last, err)
	}
	key, err := c.CreateKeySigningKey(ctx, &sdk.CreateKeySigningKeyInput{
		CallerReference: aws.String("key"), HostedZoneId: public.HostedZone.Id, Name: aws.String("local_key"),
		KeyManagementServiceArn: aws.String("arn:aws:kms:us-east-1:000000000000:key/local"), Status: aws.String("ACTIVE"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnableHostedZoneDNSSEC(ctx, &sdk.EnableHostedZoneDNSSECInput{HostedZoneId: public.HostedZone.Id}); err != nil {
		t.Fatal(err)
	}
	signing, err := c.GetDNSSEC(ctx, &sdk.GetDNSSECInput{HostedZoneId: public.HostedZone.Id})
	if err != nil || aws.ToString(signing.Status.ServeSignature) != "SIGNING" || len(signing.KeySigningKeys) != 1 ||
		aws.ToString(signing.KeySigningKeys[0].Name) != aws.ToString(key.KeySigningKey.Name) {
		t.Fatalf("DNSSEC config: %+v, %v", signing, err)
	}
	group := aws.String("arn:aws:logs:us-east-1:000000000000:log-group:route53-example")
	created, err := c.CreateQueryLoggingConfig(ctx, &sdk.CreateQueryLoggingConfigInput{HostedZoneId: public.HostedZone.Id, CloudWatchLogsLogGroupArn: group})
	if err != nil {
		t.Fatal(err)
	}
	logs, err := c.ListQueryLoggingConfigs(ctx, &sdk.ListQueryLoggingConfigsInput{HostedZoneId: public.HostedZone.Id})
	if err != nil || len(logs.QueryLoggingConfigs) != 1 || aws.ToString(logs.QueryLoggingConfigs[0].Id) != aws.ToString(created.QueryLoggingConfig.Id) ||
		aws.ToString(logs.QueryLoggingConfigs[0].CloudWatchLogsLogGroupArn) != aws.ToString(group) {
		t.Fatalf("query logging: %+v, %v", logs, err)
	}
}
