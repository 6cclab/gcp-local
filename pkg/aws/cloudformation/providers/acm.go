package providers

import (
	"context"
	"strings"
)

func acmCertificate() Provider {
	return Provider{
		NameProperty: "DomainName",
		ReplaceOn:    []string{"DomainName", "SubjectAlternativeNames", "ValidationMethod", "DomainValidationOptions", "KeyAlgorithm"},
		Create: func(ctx context.Context, c Client, name string, props Object) (State, error) {
			in := pick(props, "DomainName SubjectAlternativeNames ValidationMethod KeyAlgorithm")
			if values := tags(props["Tags"]); len(values) != 0 {
				in["Tags"] = tagList(values)
			}
			if in["ValidationMethod"] == nil {
				in["ValidationMethod"] = "EMAIL"
			}
			if preference := props["CertificateTransparencyLoggingPreference"]; preference != nil {
				in["Options"] = Object{"CertificateTransparencyLoggingPreference": preference}
			}
			out, err := c.Call(ctx, "acm", "RequestCertificate", in)
			if err != nil {
				return State{}, err
			}
			ref, _ := out["CertificateArn"].(string)
			resource := state(name, ref, Object{"CertificateArn": ref})
			if in["ValidationMethod"] == "DNS" {
				if err := createCertificateValidationRecords(ctx, c, ref, props); err != nil {
					return resource, err
				}
			}
			return resource, nil
		},
		Read: func(ctx context.Context, c Client, s State, _ Object) (Object, error) {
			out, err := c.Call(ctx, "acm", "DescribeCertificate", Object{"CertificateArn": s.Ref})
			if err != nil {
				return nil, err
			}
			detail, _ := out["Certificate"].(Object)
			tags, err := c.Call(ctx, "acm", "ListTagsForCertificate", Object{"CertificateArn": s.Ref})
			if err != nil {
				return nil, err
			}
			if tags["Tags"] != nil {
				detail["Tags"] = tags["Tags"]
			}
			return detail, nil
		},
		Update: func(ctx context.Context, c Client, s State, before, after Object) (State, error) {
			if !equal(before["CertificateTransparencyLoggingPreference"], after["CertificateTransparencyLoggingPreference"]) {
				preference := after["CertificateTransparencyLoggingPreference"]
				if preference == nil {
					preference = "ENABLED"
				}
				_, err := c.Call(ctx, "acm", "UpdateCertificateOptions", Object{"CertificateArn": s.Ref,
					"Options": Object{"CertificateTransparencyLoggingPreference": preference}})
				if err != nil {
					return s, err
				}
			}
			add, remove := tagChanges(before, after)
			if len(remove) != 0 {
				var tags []Object
				for _, key := range remove {
					tags = append(tags, Object{"Key": key})
				}
				if _, err := c.Call(ctx, "acm", "RemoveTagsFromCertificate", Object{"CertificateArn": s.Ref, "Tags": tags}); err != nil {
					return s, err
				}
			}
			if len(add) != 0 {
				if _, err := c.Call(ctx, "acm", "AddTagsToCertificate", Object{"CertificateArn": s.Ref, "Tags": tagList(add)}); err != nil {
					return s, err
				}
			}
			return s, nil
		},
		Delete: func(ctx context.Context, c Client, s State, _ Object) error {
			_, err := c.Call(ctx, "acm", "DeleteCertificate", Object{"CertificateArn": s.Ref})
			return err
		},
	}
}

func createCertificateValidationRecords(ctx context.Context, c Client, arn string, props Object) error {
	options, _ := props["DomainValidationOptions"].([]any)
	zones := map[string]string{}
	for _, entry := range options {
		if option, ok := entry.(Object); ok {
			domain := strings.TrimSuffix(strings.ToLower(str(option, "DomainName")), ".")
			zones[domain] = str(option, "HostedZoneId")
		}
	}
	if len(zones) == 0 {
		return nil
	}
	in := Object{"CertificateArn": arn}
	out, err := c.Call(ctx, "acm", "DescribeCertificate", in)
	if err != nil {
		return err
	}
	validations, _ := nested(out, "Certificate.DomainValidationOptions").([]any)
	for _, entry := range validations {
		validation, _ := entry.(Object)
		domain := str(validation, "DomainName")
		zone := zones[domain]
		if zone == "" {
			zone = zones[strings.TrimPrefix(domain, "*.")]
		}
		if zone == "" {
			continue
		}
		record, ok := validation["ResourceRecord"].(Object)
		if !ok {
			continue
		}
		change := Object{"Action": "UPSERT", "ResourceRecordSet": Object{
			"Name": record["Name"], "Type": record["Type"], "TTL": 60, "ResourceRecords": []Object{{"Value": record["Value"]}},
		}}
		if _, err := c.Call(ctx, "route53", "ChangeResourceRecordSets", Object{
			"HostedZoneId": zone, "ChangeBatch": Object{"Changes": []Object{change}},
		}); err != nil {
			return err
		}
	}
	_, err = c.Call(ctx, "acm", "DescribeCertificate", in)
	return err
}
