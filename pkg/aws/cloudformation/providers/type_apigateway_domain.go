package providers

import (
	"context"
	"strings"
)

// REST API custom domain names and base path mappings, which SAM's Domain
// property makes. The file's name sorts after registry.go, whose init
// replaces the registry, so that these entries are added after it runs.
func init() {
	registry["AWS::ApiGateway::DomainName"] = apiDomainName()
	registry["AWS::ApiGateway::BasePathMapping"] = apiBasePathMapping()
}

func apiDomainName() Provider {
	target := func(s State, _ Object) Object { return Object{"domainName": s.Ref} }
	settings := func(p Object) Object {
		return apiFields(p, "CertificateArn RegionalCertificateArn SecurityPolicy OwnershipVerificationCertificateArn")
	}
	p := operation{service: apiGateway, create: "CreateDomainName", read: "GetDomainName", remove: "DeleteDomainName", name: "DomainName",
		build: func(_ context.Context, name string, p Object) Object {
			in := settings(p)
			in["domainName"] = name
			if endpoint, ok := p["EndpointConfiguration"].(Object); ok {
				in["endpointConfiguration"] = Object{"types": endpoint["Types"]}
			}
			if mutual, ok := p["MutualTlsAuthentication"].(Object); ok {
				in["mutualTlsAuthentication"] = apiFields(mutual, "TruststoreUri TruststoreVersion")
			}
			in["tags"] = tags(p["Tags"])
			return in
		},
		target: target,
		result: func(_ context.Context, name string, _, out Object) State {
			return state(name, strings.ToLower(name), Object{
				"DistributionDomainName": out["distributionDomainName"], "DistributionHostedZoneId": out["distributionHostedZoneId"],
				"RegionalDomainName": out["regionalDomainName"], "RegionalHostedZoneId": out["regionalHostedZoneId"],
			})
		},
	}.provider()
	p.ReplaceOn = []string{"DomainName", "EndpointConfiguration"}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		return s, apiUpdate(ctx, c, "UpdateDomainName", target(s, next), settings(old), settings(next))
	}
	return p
}

func apiBasePathMapping() Provider {
	basePath := func(p Object) string {
		if path := str(p, "BasePath"); path != "" {
			return path
		}
		return "(none)"
	}
	target := func(_ State, p Object) Object {
		return Object{"domainName": strings.ToLower(str(p, "DomainName")), "basePath": basePath(p)}
	}
	settings := func(p Object) Object { return apiFields(p, "RestApiId Stage") }
	p := operation{service: apiGateway, create: "CreateBasePathMapping", read: "GetBasePathMapping", remove: "DeleteBasePathMapping",
		build: func(_ context.Context, _ string, p Object) Object {
			in := settings(p)
			in["domainName"], in["basePath"] = strings.ToLower(str(p, "DomainName")), basePath(p)
			return in
		},
		target: target,
		result: func(_ context.Context, name string, p, _ Object) State {
			id := strings.ToLower(str(p, "DomainName")) + "/" + basePath(p)
			return state(name, id, nil)
		},
	}.provider()
	p.ReplaceOn = []string{"DomainName", "BasePath"}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		return s, apiUpdate(ctx, c, "UpdateBasePathMapping", target(s, next), settings(old), settings(next))
	}
	return p
}
