package apigateway

import "strings"

// HasDNSAlias reports whether the account owns an API Gateway alias target.
func (s *Service) HasDNSAlias(account, name, zoneID string, rest, httpAPI bool) bool {
	db, err := s.dbs.For(account)
	if err != nil {
		return false
	}
	name = strings.TrimSuffix(name, ".")
	var known bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM apigw WHERE owner='' AND (
		(? AND kind='domain' AND (
			(json_extract(data, '$.regionalDomainName')=? AND json_extract(data, '$.regionalHostedZoneId')=?) OR
			(json_extract(data, '$.distributionDomainName')=? AND json_extract(data, '$.distributionHostedZoneId')=?)))
		OR (? AND kind='httpdomain' AND json_extract(data, '$._regionalDomainName')=? AND ?='Z1UJRXOUMOOFQ8')
	))`, rest, name, zoneID, name, zoneID, httpAPI, name, zoneID).Scan(&known)
	return err == nil && known
}
