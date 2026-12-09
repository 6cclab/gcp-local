package dns

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/local/dnsserver"

	mdns "github.com/miekg/dns"
)

func object(d doc, key string) doc {
	value, _ := d[key].(map[string]any)
	return value
}

func objects(d doc, key string) []doc {
	items, _ := d[key].([]any)
	var result []doc
	for _, item := range items {
		if d, ok := item.(map[string]any); ok {
			result = append(result, d)
		}
	}
	return result
}

func networkID(link string) string {
	if _, rel, ok := strings.Cut(link, "/projects/"); ok {
		return "projects/" + rel
	}
	return link
}

func networkMatches(config doc, network string) bool {
	if network == "" {
		return true
	}
	for _, n := range objects(config, "networks") {
		if networkID(str(n, "networkUrl")) == network {
			return true
		}
	}
	return false
}

func (c *call) checkNetworks(config doc, field string) error {
	for _, network := range objects(config, "networks") {
		if err := c.checkNetwork(network, field); err != nil {
			return err
		}
	}
	return nil
}

func (c *call) checkNetwork(network doc, field string) error {
	link := str(network, "networkUrl")
	if c.s.options.NetworkExists != nil && !c.s.options.NetworkExists(link) {
		return badRequest("Invalid value for '%s.networkUrl': network '%s' does not exist.", field, link)
	}
	return nil
}

func selectRule(rules []doc, name string) doc {
	var best doc
	for _, rule := range rules {
		pattern := str(rule, "dnsName")
		if pattern == name {
			return rule
		}
		if suffix, wild := strings.CutPrefix(pattern, "*"); wild &&
			strings.HasSuffix(name, suffix) && len(name) > len(suffix) && len(pattern) > len(str(best, "dnsName")) {
			best = rule
		}
	}
	return best
}

func (src answerSource) responsePolicy(req *mdns.Msg, name string) *mdns.Msg {
	var candidates []doc
	for _, policy := range src.policies("responsePolicy") {
		rules, _ := listDocs(policy.db, "rule", str(policy.doc, "responsePolicyName"))
		candidates = append(candidates, rules...)
	}
	rule := selectRule(candidates, name)
	if rule == nil || str(rule, "behavior") == "bypassResponsePolicy" {
		return nil
	}
	local := objects(object(rule, "localData"), "localDatas")
	if len(local) == 0 {
		return replyCode(req, mdns.RcodeNameError)
	}
	resp := replyCode(req, mdns.RcodeSuccess)
	q := req.Question[0]
	for _, item := range local {
		raw, _ := json.Marshal(item)
		var r RRSet
		if json.Unmarshal(raw, &r) != nil {
			continue
		}
		typ := mdns.StringToType[r.Type]
		if typ != q.Qtype && typ != mdns.TypeCNAME && q.Qtype != mdns.TypeANY {
			continue
		}
		rrs, _ := dnsserver.ParseRecords(answerSet(r), false)
		for _, rr := range rrs {
			rr.Header().Name = q.Name
		}
		resp.Answer = append(resp.Answer, rrs...)
	}
	return resp
}

func upstreams(config doc) []string {
	var targets []string
	for _, server := range objects(config, "targetNameServers") {
		ip := str(server, "ipv4Address")
		if ip == "" {
			ip = str(server, "ipv6Address")
		}
		if net.ParseIP(ip) != nil {
			targets = append(targets, net.JoinHostPort(ip, "53"))
			continue
		}
		// An explicit port lets local upstreams bind an unprivileged socket.
		if host, _, err := net.SplitHostPort(ip); err == nil && net.ParseIP(host) != nil {
			targets = append(targets, ip)
		}
	}
	return targets
}

func hostResolvers() []string {
	config, err := mdns.ClientConfigFromFile("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	var targets []string
	for _, server := range config.Servers {
		targets = append(targets, net.JoinHostPort(server, config.Port))
	}
	return targets
}

func (s *Service) forward(req *mdns.Msg, targets []string) *mdns.Msg {
	// An upstream can be slow, or be another listener on this stack.
	s.mu.Unlock()
	defer s.mu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, addr := range targets {
		for _, transport := range []string{"udp", "tcp"} {
			client := mdns.Client{Net: transport, Timeout: 750 * time.Millisecond}
			answer, _, err := client.ExchangeContext(ctx, req, addr)
			if err == nil && !answer.Truncated {
				answer.RecursionAvailable = true
				return answer
			}
		}
	}
	return replyCode(req, mdns.RcodeServerFailure)
}
