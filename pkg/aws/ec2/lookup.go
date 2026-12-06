package ec2

import (
	"encoding/json"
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
