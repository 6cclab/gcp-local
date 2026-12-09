package ses

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"net/mail"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type identity struct {
	Name                 string
	Type                 string
	Token                string
	Dkim                 IdentityDkimAttributes
	Notification         IdentityNotificationAttributes
	MailFrom             IdentityMailFromDomainAttributes
	ConfigurationSetName string
	Tags                 []resourceTag
	DkimSigning          document
}

func identityKey(name string) string {
	if local, domain, ok := strings.Cut(name, "@"); ok {
		return local + "@" + strings.ToLower(domain)
	}
	return strings.ToLower(name)
}

func identityToken(d dataStore, name, purpose string) string {
	hash := sha256.Sum256([]byte(d.caller.Account + "/" + d.caller.Region + "/" + name + "/" + purpose))
	return base64.RawURLEncoding.EncodeToString(hash[:])
}

func dkimToken(d dataStore, name string, n int) string {
	hash := sha256.Sum256([]byte(identityToken(d, name, fmt.Sprint(n))))
	return strings.ToLower(base32.StdEncoding.EncodeToString(hash[:20]))
}

func newIdentity(d dataStore, name string) identity {
	i := identity{Name: name, Type: "DOMAIN", Notification: IdentityNotificationAttributes{ForwardingEnabled: true},
		MailFrom: IdentityMailFromDomainAttributes{BehaviorOnMXFailure: "UseDefaultValue"}}
	if strings.Contains(name, "@") {
		i.Type = "EMAIL_ADDRESS"
	} else {
		i.Token = identityToken(d, name, "verification")
		i.Dkim = IdentityDkimAttributes{DkimEnabled: true, DkimVerificationStatus: "Success"}
		for n := 0; n < 3; n++ {
			i.Dkim.DkimTokens = append(i.Dkim.DkimTokens, dkimToken(d, name, n))
		}
	}
	return i
}

func verifyIdentity(d dataStore, name string, domain bool) (identity, error) {
	if name == "" || strings.Contains(name, "@") == domain {
		return identity{}, protocol.Invalid("Invalid identity: %s", name)
	}
	key := identityKey(name)
	var existing identity
	err := d.get("identity", key, &existing)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return existing, err
	}
	i := newIdentity(d, key)
	return i, d.put("identity", key, i)
}

func verifiedIdentity(d dataStore, source string) (identity, error) {
	return findVerifiedIdentity(source, d.caller.Region, func(key string) (identity, error) {
		var i identity
		err := d.get("identity", key, &i)
		return i, err
	})
}

func findVerifiedIdentity(source, region string, lookup func(string) (identity, error)) (identity, error) {
	address, err := mail.ParseAddress(source)
	if err != nil {
		return identity{}, protocol.Invalid("Invalid email address: %s", source)
	}
	key := identityKey(address.Address)
	_, domain, _ := strings.Cut(key, "@")
	for candidate := key; candidate != ""; {
		i, err := lookup(candidate)
		if !errors.Is(err, sql.ErrNoRows) {
			return i, err
		}
		if candidate == key {
			candidate = domain
		} else {
			_, candidate, _ = strings.Cut(candidate, ".")
		}
	}
	return identity{}, protocol.Errorf(400, "MessageRejected",
		"Email address is not verified. The following identities failed the check in region %s: %s",
		strings.ToUpper(region), address.Address)
}

func updateIdentity(d dataStore, name, code string, change func(*identity)) error {
	key := identityKey(name)
	var i identity
	if err := require(d, "identity", key, &i, code); err != nil {
		return err
	}
	change(&i)
	return d.put("identity", key, i)
}

func setMailFrom(i *identity, domain, behavior string) {
	if behavior == "" {
		behavior = "UseDefaultValue"
	}
	status := ""
	if domain != "" {
		status = "Success"
	}
	i.MailFrom = IdentityMailFromDomainAttributes{domain, status, behavior}
}

func identityAttributes[T any](d dataStore, names []string, value func(identity) (T, bool)) (map[string]T, error) {
	out := map[string]T{}
	for _, name := range names {
		var i identity
		err := d.get("identity", identityKey(name), &i)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if item, ok := value(i); ok {
			out[name] = item
		}
	}
	return out, nil
}
