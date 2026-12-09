package ec2

import (
	"encoding/json"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// VPCEndpointVPC returns the VPC a VPC endpoint is in, and whether the
// endpoint exists in the account and region. Other services use it to check
// the endpoint a request names, as API Gateway does for private APIs.
func (s *Service) VPCEndpointVPC(account, region, id string) (vpcID string, ok bool) {
	db, err := s.dbs.For(account)
	if err != nil {
		return "", false
	}
	var body []byte
	if db.QueryRow(`SELECT body FROM ec2_resources WHERE region=? AND kind=? AND id=?`, region, endpoints.kind, id).Scan(&body) != nil {
		return "", false
	}
	var v VpcEndpoint
	if json.Unmarshal(body, &v) != nil {
		return "", false
	}
	return v.VpcId, true
}

// LookupVPCEndpoint finds a VPC endpoint by id in any account, as a request
// through the endpoint's name can come from another account's principal. The
// edge uses it to tell a request is through an endpoint and which one.
func (s *Service) LookupVPCEndpoint(region, id string) (awslocal.VPCEndpoint, bool) {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return awslocal.VPCEndpoint{}, false
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			continue
		}
		var body []byte
		if db.QueryRow(`SELECT body FROM ec2_resources WHERE region=? AND kind=? AND id=?`, region, endpoints.kind, id).Scan(&body) != nil {
			continue
		}
		var v VpcEndpoint
		if json.Unmarshal(body, &v) == nil {
			return awslocal.VPCEndpoint{ID: v.VpcEndpointId, VPC: v.VpcId, Policy: v.PolicyDocument}, true
		}
	}
	return awslocal.VPCEndpoint{}, false
}
