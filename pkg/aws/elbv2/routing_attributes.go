package elbv2

import (
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"strconv"
	"strings"
)

var validALBHeader = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

func proxyHeaders(p *httputil.ProxyRequest, lb, listener *resource) {
	mode := lb.Attributes["routing.http.xff_header_processing.mode"]
	if mode == "append" || mode == "" {
		p.Out.Header["X-Forwarded-For"] = p.In.Header.Values("X-Forwarded-For")
	}
	p.SetXForwarded()
	switch mode {
	case "preserve":
		p.Out.Header.Del("X-Forwarded-For")
		for _, value := range p.In.Header.Values("X-Forwarded-For") {
			p.Out.Header.Add("X-Forwarded-For", value)
		}
	case "remove":
		p.Out.Header.Del("X-Forwarded-For")
	default:
		if lb.Attributes["routing.http.xff_client_port.enabled"] == "true" {
			values := p.Out.Header.Values("X-Forwarded-For")
			if len(values) != 0 {
				last := values[len(values)-1]
				prefix := ""
				if index := strings.LastIndex(last, ", "); index >= 0 {
					prefix = last[:index+2]
				}
				p.Out.Header.Set("X-Forwarded-For", prefix+p.In.RemoteAddr)
			}
		}
	}
	port := listener.Data.num("Port")
	p.Out.Header.Set("X-Forwarded-Port", strconv.Itoa(port))
	if lb.Attributes["routing.http.preserve_host_header.enabled"] != "true" {
		host := p.In.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
			if strings.Contains(h, ":") {
				host = "[" + h + "]"
			}
		}
		if port != 80 && port != 443 {
			host = net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
		}
		p.Out.Host = host
	}
}

const appStickyName = "AWSALBAPP-0"

func (s *Service) appSticky(w http.ResponseWriter, g *resource, t *target, response *http.Response) {
	if g.Attributes["stickiness.enabled"] != "true" || g.Attributes["stickiness.type"] != "app_cookie" {
		return
	}
	name := g.Attributes["stickiness.app_cookie.cookie_name"]
	for _, cookie := range response.Cookies() {
		if cookie.Name == name && cookie.Value != "" && cookie.MaxAge >= 0 {
			ttl, _ := strconv.Atoi(g.Attributes["stickiness.app_cookie.duration_seconds"])
			s.setSticky(w, appStickyName, g.ARN+"."+cookie.Value, targetKey(t.Description), ttl)
			return
		}
	}
}
