package s3

import (
	"context"
	"strings"
)

// HasWebsiteEndpoint reports whether the DNS name identifies a configured
// website in this account.
func (s *Service) HasWebsiteEndpoint(account, name string) bool {
	name = strings.TrimSuffix(name, ".")
	for _, separator := range []string{".s3-website-", ".s3-website."} {
		pos := strings.LastIndex(name, separator)
		if pos < 0 {
			continue
		}
		ctx := context.Background()
		b, err := s.st.bucket(ctx, s.st.db, name[:pos])
		if err != nil || b.Account != account {
			continue
		}
		suffix := ".amazonaws.com"
		if strings.HasPrefix(b.Region, "cn-") {
			suffix += ".cn"
		}
		if name[pos+len(separator):] != b.Region+suffix {
			continue
		}
		_, exists, err := s.st.config(ctx, s.st.db, b.Name, "website")
		return err == nil && exists
	}
	return false
}
