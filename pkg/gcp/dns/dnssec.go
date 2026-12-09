package dns

import (
	"crypto"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/local/dnsserver"

	mdns "github.com/miekg/dns"
)

type signingKey struct {
	record *mdns.DNSKEY
	signer crypto.Signer
}

// Key material is stored alongside its zone and updated in the same transaction.
func keySpecs(zone doc) ([]doc, error) {
	config := object(zone, "dnssecConfig")
	if str(config, "state") != "on" {
		return nil, nil
	}
	specs := []doc{
		{"keyType": "keySigning", "algorithm": "rsasha256", "keyLength": 2048},
		{"keyType": "zoneSigning", "algorithm": "rsasha256", "keyLength": 1024},
	}
	seen := map[string]bool{}
	for _, spec := range objects(config, "defaultKeySpecs") {
		kind := str(spec, "keyType")
		i := slices.IndexFunc(specs, func(d doc) bool { return str(d, "keyType") == kind })
		if i < 0 || seen[kind] {
			return nil, invalidValue("entity.managedZone.dnssecConfig.defaultKeySpecs.keyType", kind)
		}
		seen[kind] = true
		algorithm := str(spec, "algorithm")
		if algorithm == "" {
			algorithm = str(specs[i], "algorithm")
		}
		length := specs[i]["keyLength"].(int)
		switch strings.ToLower(algorithm) {
		case "rsasha256":
		case "ecdsap256sha256":
			length = 256
		default:
			return nil, invalidValue("entity.managedZone.dnssecConfig.defaultKeySpecs.algorithm", algorithm)
		}
		if n, ok := spec["keyLength"]; ok {
			length, _ = strconv.Atoi(fmt.Sprint(n))
		}
		if (strings.EqualFold(algorithm, "rsasha256") && length != 1024 && length != 2048 && length != 4096) ||
			(strings.EqualFold(algorithm, "ecdsap256sha256") && length != 256) {
			return nil, invalidValue("entity.managedZone.dnssecConfig.defaultKeySpecs.keyLength", strconv.Itoa(length))
		}
		specs[i] = doc{"keyType": kind, "algorithm": strings.ToLower(algorithm), "keyLength": length}
	}
	return specs, nil
}

func ensureKeys(tx *sql.Tx, zone doc, existing []doc, created string) error {
	specs, err := keySpecs(zone)
	if err != nil {
		return err
	}
	if err := limit("dnsKeysPerManagedZone", len(specs)); err != nil {
		return err
	}
	for i, spec := range specs {
		id := strconv.Itoa(i + 1)
		if slices.ContainsFunc(existing, func(d doc) bool {
			return str(d, "id") == id && str(d, "algorithm") == str(spec, "algorithm") && fmt.Sprint(d["keyLength"]) == fmt.Sprint(spec["keyLength"])
		}) {
			continue
		}
		key := &mdns.DNSKEY{Hdr: mdns.RR_Header{Name: str(zone, "dnsName"), Rrtype: mdns.TypeDNSKEY, Class: mdns.ClassINET, Ttl: 300}, Flags: mdns.ZONE, Protocol: 3, Algorithm: mdns.RSASHA256}
		if i == 0 {
			key.Flags |= mdns.SEP
		}
		if str(spec, "algorithm") == "ecdsap256sha256" {
			key.Algorithm = mdns.ECDSAP256SHA256
		}
		var private crypto.PrivateKey
		for {
			private, err = key.Generate(spec["keyLength"].(int))
			if err != nil {
				return err
			}
			// miekg/dns reserves a zero key tag as an unset signature field.
			if key.KeyTag() != 0 {
				break
			}
		}
		der, err := x509.MarshalPKCS8PrivateKey(private)
		if err != nil {
			return err
		}
		spec["private"] = base64.StdEncoding.EncodeToString(der)
		spec["publicKey"], spec["id"], spec["isActive"] = key.PublicKey, id, true
		spec["kind"], spec["keyTag"], spec["creationTime"] = "dns#dnsKey", key.KeyTag(), created
		var digests []doc
		for _, digest := range []struct {
			id   uint8
			name string
		}{{mdns.SHA256, "sha256"}, {mdns.SHA384, "sha384"}} {
			digests = append(digests, doc{"type": digest.name, "digest": key.ToDS(digest.id).Digest})
		}
		spec["digests"] = digests
		if err := putDoc(tx, "dnsKey", str(zone, "name"), id, spec); err != nil {
			return err
		}
	}
	return nil
}

func storedKeys(db *sql.DB, zone doc) ([]doc, error) {
	if str(object(zone, "dnssecConfig"), "state") != "on" {
		return nil, nil
	}
	keys, err := listDocs(db, "dnsKey", str(zone, "name"))
	if err != nil || len(keys) == 2 {
		return keys, err
	}
	// Upgrade zones that were created before signing was supported.
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := ensureKeys(tx, zone, keys, str(zone, "creationTime")); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return listDocs(db, "dnsKey", str(zone, "name"))
}

func zoneKeys(db *sql.DB, zone doc) ([]signingKey, error) {
	docs, err := storedKeys(db, zone)
	if err != nil {
		return nil, err
	}
	var keys []signingKey
	for _, d := range docs {
		key := &mdns.DNSKEY{Hdr: mdns.RR_Header{Name: str(zone, "dnsName"), Rrtype: mdns.TypeDNSKEY, Class: mdns.ClassINET, Ttl: 300}, Protocol: 3, Flags: mdns.ZONE, Algorithm: mdns.RSASHA256, PublicKey: str(d, "publicKey")}
		if str(d, "keyType") == "keySigning" {
			key.Flags |= mdns.SEP
		}
		if str(d, "algorithm") == "ecdsap256sha256" {
			key.Algorithm = mdns.ECDSAP256SHA256
		}
		der, err := base64.StdEncoding.DecodeString(str(d, "private"))
		if err != nil {
			return nil, err
		}
		private, err := x509.ParsePKCS8PrivateKey(der)
		if err != nil {
			return nil, err
		}
		signer, ok := private.(crypto.Signer)
		if !ok {
			return nil, fmt.Errorf("invalid DNSSEC signing key")
		}
		keys = append(keys, signingKey{key, signer})
	}
	return keys, nil
}

func (c *call) dnsKeys(zoneName, keyID string) (any, error) {
	zone, err := c.getZoneDoc(zoneName)
	if err != nil {
		return nil, err
	}
	keys, err := storedKeys(c.db, zone)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		key["type"] = key["keyType"]
		delete(key, "keyType")
		delete(key, "private")
		if keyID != "" && str(key, "id") == keyID {
			return key, nil
		}
	}
	if keyID != "" {
		return nil, notFound("The 'parameters.dnsKeyId' resource named '%s' does not exist.", keyID)
	}
	items, next, err := page(keys, c.q, 100)
	if err != nil {
		return nil, err
	}
	return listResponse("dns#dnsKeysListResponse", "dnsKeys", nonNil(items), next), nil
}

func (src answerSource) signResponse(resp *mdns.Msg, z dnsserver.Zone, zone doc, sets map[dnsserver.Key]dnsserver.RecordSet, name string) error {
	keys, err := zoneKeys(src.s.dbs[z.Owner], zone)
	if err != nil || len(keys) != 2 {
		return err
	}
	var denialName string
	if len(resp.Ns) > 0 {
		denialName = name
		for _, rr := range resp.Answer {
			if cname, ok := rr.(*mdns.CNAME); ok {
				denialName = strings.ToLower(cname.Target)
			}
		}
	}
	proofs := map[string]bool{}
	if denialName != "" {
		proofs[denialName] = true
	}
	for _, rr := range resp.Answer {
		owner := strings.ToLower(rr.Header().Name)
		if wildcardOwner(z.Name, owner, rr.Header().Rrtype, sets) != owner {
			proofs[owner] = true
		}
	}
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(proofs)) {
		for _, rr := range denial(z.Name, name, sets, str(object(zone, "dnssecConfig"), "nonExistence") != "nsec") {
			if !seen[rr.Header().Name] {
				resp.Ns = append(resp.Ns, rr)
				seen[rr.Header().Name] = true
			}
		}
	}
	if resp.Answer, err = signRecords(resp.Answer, z.Name, sets, keys, src.s.now()); err != nil {
		return err
	}
	resp.Ns, err = signRecords(resp.Ns, z.Name, sets, keys, src.s.now())
	return err
}

func signRecords(records []mdns.RR, apex string, sets map[dnsserver.Key]dnsserver.RecordSet, keys []signingKey, now time.Time) ([]mdns.RR, error) {
	for remaining := records; len(remaining) != 0; {
		first := remaining[0].Header()
		var group, rest []mdns.RR
		for _, rr := range remaining {
			if h := rr.Header(); h.Name == first.Name && h.Rrtype == first.Rrtype {
				group = append(group, rr)
			} else {
				rest = append(rest, rr)
			}
		}
		remaining = rest
		key := keys[1]
		if first.Rrtype == mdns.TypeDNSKEY {
			key = keys[0]
		}
		sig := &mdns.RRSIG{Algorithm: key.record.Algorithm, KeyTag: key.record.KeyTag(), SignerName: apex,
			Inception: uint32(now.Add(-time.Hour).Unix()), Expiration: uint32(now.Add(7 * 24 * time.Hour).Unix())}
		owner := wildcardOwner(apex, strings.ToLower(first.Name), first.Rrtype, sets)
		if owner != strings.ToLower(first.Name) {
			for i, rr := range group {
				group[i] = mdns.Copy(rr)
				group[i].Header().Name = owner
			}
		}
		if err := sig.Sign(key.signer, group); err != nil {
			return nil, err
		}
		sig.Hdr.Name, sig.Hdr.Ttl = first.Name, first.Ttl
		records = append(records, sig)
	}
	return records, nil
}

func wildcardOwner(apex, name string, typ uint16, sets map[dnsserver.Key]dnsserver.RecordSet) string {
	if typ == mdns.TypeNSEC || typ == mdns.TypeNSEC3 {
		return name
	}
	if matched, ok := dnsserver.Lookup(sets, apex, name); ok {
		if r, ok := matched[dnsserver.Key{Name: name, Type: mdns.TypeToString[typ]}]; ok {
			return r.Name
		}
	}
	return name
}

func dnsParent(name string) string {
	if i, end := mdns.NextLabel(name, 0); !end && i < len(name) {
		return name[i:]
	}
	return "."
}

func canonicalLess(a, b string) bool {
	aLabels, bLabels := mdns.SplitDomainName(a), mdns.SplitDomainName(b)
	for i := 1; i <= min(len(aLabels), len(bLabels)); i++ {
		x, y := aLabels[len(aLabels)-i], bLabels[len(bLabels)-i]
		if x != y {
			return x < y
		}
	}
	return len(aLabels) < len(bLabels)
}

func belowCut(key dnsserver.Key, apex string, cuts map[string]bool) bool {
	if cuts[key.Name] && key.Type != "NS" && key.Type != "DS" {
		return true
	}
	if key.Name == apex {
		return false
	}
	for parent := dnsParent(key.Name); parent != apex; parent = dnsParent(parent) {
		if cuts[parent] {
			return true
		}
	}
	return false
}

func denial(apex, name string, sets map[dnsserver.Key]dnsserver.RecordSet, useNSEC3 bool) []mdns.RR {
	cuts := map[string]bool{}
	for key := range sets {
		if key.Type == "NS" && key.Name != apex {
			cuts[key.Name] = true
		}
	}
	types := map[string][]uint16{}
	for key := range sets {
		if belowCut(key, apex, cuts) {
			continue
		}
		types[key.Name] = append(types[key.Name], mdns.StringToType[key.Type])
		for parent := key.Name; parent != apex; {
			parent = dnsParent(parent)
			if _, ok := types[parent]; !ok {
				types[parent] = nil
			}
		}
	}
	closest, nextCloser := name, name
	for {
		if _, ok := types[closest]; ok || closest == apex {
			break
		}
		nextCloser, closest = closest, dnsParent(closest)
	}
	candidates := []string{name}
	if closest != name {
		candidates = []string{closest, nextCloser, "*." + closest, name}
	}
	var owners []string
	hash := func(s string) string { return s }
	if useNSEC3 {
		hash = func(s string) string { return mdns.HashName(s, mdns.SHA1, 0, "") }
	}
	byHash := map[string]string{}
	for owner := range types {
		h := hash(owner)
		byHash[h] = owner
		owners = append(owners, h)
	}
	slices.SortFunc(owners, func(a, b string) int {
		if useNSEC3 {
			return strings.Compare(a, b)
		}
		if a == b {
			return 0
		}
		if canonicalLess(a, b) {
			return -1
		}
		return 1
	})
	var records []mdns.RR
	for _, candidate := range candidates {
		target := hash(candidate)
		i := slices.Index(owners, target)
		if i < 0 {
			i = len(owners) - 1
			for j, owner := range owners {
				if (useNSEC3 && owner > target) || (!useNSEC3 && canonicalLess(target, owner)) {
					i = (j + len(owners) - 1) % len(owners)
					break
				}
			}
		}
		owner, next := owners[i], owners[(i+1)%len(owners)]
		bitmap := slices.Clone(types[byHash[owner]])
		if len(bitmap) != 0 && (!cuts[byHash[owner]] || slices.Contains(bitmap, mdns.TypeDS)) {
			bitmap = append(bitmap, mdns.TypeRRSIG)
		}
		hdr := mdns.RR_Header{Name: owner, Rrtype: mdns.TypeNSEC, Class: mdns.ClassINET, Ttl: 300}
		if useNSEC3 {
			hdr.Name, hdr.Rrtype = strings.ToLower(owner)+"."+apex, mdns.TypeNSEC3
			slices.Sort(bitmap)
			records = append(records, &mdns.NSEC3{Hdr: hdr, Hash: mdns.SHA1, HashLength: 20, NextDomain: next, TypeBitMap: bitmap})
		} else {
			bitmap = append(bitmap, mdns.TypeNSEC, mdns.TypeRRSIG)
			slices.Sort(bitmap)
			records = append(records, &mdns.NSEC{Hdr: hdr, NextDomain: next, TypeBitMap: slices.Compact(bitmap)})
		}
	}
	return records
}
