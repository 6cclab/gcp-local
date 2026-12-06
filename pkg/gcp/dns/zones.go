package dns

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

const (
	zoneKind      = "dns#managedZone"
	changeKind    = "dns#change"
	operationKind = "dns#operation"
)

// zoneImmutable are the managed zone fields a client can't change.
var zoneImmutable = []string{"kind", "id", "name", "dnsName", "creationTime", "nameServers", "visibility"}

// zoneHasNoRecords reports whether a zone's records live elsewhere: forwarding,
// peering and Service Directory zones hold none of their own, not even SOA and NS.
func zoneHasNoRecords(z doc) bool {
	for _, k := range []string{"forwardingConfig", "peeringConfig", "serviceDirectoryConfig"} {
		if z[k] != nil {
			return true
		}
	}
	return false
}

// checkZone validates a managed zone's configuration and fills the defaults GCP fills.
func checkZone(z doc) error {
	switch str(z, "visibility") {
	case "public":
		// The Terraform provider sends an empty config for a public zone, and
		// GCP doesn't give it back.
		if cfg, _ := z["privateVisibilityConfig"].(map[string]any); cfg != nil {
			if networks, _ := cfg["networks"].([]any); len(networks) > 0 {
				return badRequest("Invalid value for 'entity.managedZone.privateVisibilityConfig': a public zone can't be attached to networks.")
			}
			delete(z, "privateVisibilityConfig")
		}
	case "private":
	default:
		return invalidValue("entity.managedZone.visibility", str(z, "visibility"))
	}
	if cfg, ok := z["dnssecConfig"].(map[string]any); ok {
		switch state := str(cfg, "state"); state {
		case "":
			cfg["state"] = "off"
		case "off", "on", "transfer":
		default:
			return invalidValue("entity.managedZone.dnssecConfig.state", state)
		}
		if str(cfg, "nonExistence") == "" {
			cfg["nonExistence"] = "nsec3"
		}
	}
	return nil
}

func (c *call) getZoneDoc(name string) (doc, error) {
	z, err := getDoc(c.db, "zone", "", name)
	if err != nil {
		return nil, err
	}
	if z == nil {
		return nil, zoneNotFound(name)
	}
	return z, nil
}

func (c *call) listZones() (any, error) {
	zones, err := listDocs(c.db, "zone", "")
	if err != nil {
		return nil, err
	}
	if want := strings.ToLower(c.q.Get("dnsName")); want != "" {
		zones = slices.DeleteFunc(zones, func(z doc) bool { return str(z, "dnsName") != want })
	}
	zones, next, err := page(zones, c.q, 100)
	if err != nil {
		return nil, err
	}
	return listResponse("dns#managedZonesListResponse", "managedZones", nonNil(zones), next), nil
}

// nonNil makes a list encode as [] rather than null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (c *call) getZone(name string) (any, error) { return c.getZoneDoc(name) }

func (c *call) createZone() (int, any, error) {
	z, err := c.params()
	if err != nil {
		return 0, nil, err
	}
	name := str(z, "name")
	if !resourceName.MatchString(name) {
		return 0, nil, invalidValue("entity.managedZone.name", name)
	}
	dnsName, ok := normalizeDomain(str(z, "dnsName"))
	if !ok || dnsName == "." {
		return 0, nil, invalidValue("entity.managedZone.dnsName", str(z, "dnsName"))
	}
	if err := c.checkCount("managedZones", "zone", ""); err != nil {
		return 0, nil, err
	}
	if existing, err := getDoc(c.db, "zone", "", name); err != nil {
		return 0, nil, err
	} else if existing != nil {
		return 0, nil, alreadyExists("The resource 'entity.managedZone' named '%s' already exists", name)
	}
	if str(z, "visibility") == "" {
		z["visibility"] = "public"
	}
	z["dnsName"] = dnsName
	if err := c.validateZone(z); err != nil {
		return 0, nil, err
	}
	id := c.s.nextID()
	z["kind"] = zoneKind
	z["id"] = strconv.FormatInt(id, 10)
	z["creationTime"] = timestamp(c.s.now())
	servers := []string{privateNameServer}
	if str(z, "visibility") == "public" {
		servers = nameServers(id)
		z["nameServers"] = slices.Clone(toAny(servers))
	}
	tx, err := c.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	if err := putDoc(tx, "zone", "", name, z); err != nil {
		return 0, nil, err
	}
	if err := ensureKeys(tx, z, nil, str(z, "creationTime")); err != nil {
		return 0, nil, err
	}
	if !zoneHasNoRecords(z) {
		for _, r := range []RRSet{
			{Name: dnsName, Type: "NS", TTL: 21600, Rrdatas: servers},
			{Name: dnsName, Type: "SOA", TTL: 21600, Rrdatas: []string{soaFor(servers[0], 1)}},
		} {
			r.Kind = rrsetKind
			if err := putRRSet(tx, name, r); err != nil {
				return 0, nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, z, nil
}

func toAny(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func (c *call) patchZone(name string) (int, any, error) { return c.changeZone(name, true) }

func (c *call) updateZone(name string) (int, any, error) { return c.changeZone(name, false) }

// changeZone updates a zone from PATCH (merge: true) or PUT (the body replaces
// every field a client can set). Both answer with an operation, as GCP does.
func (c *call) changeZone(name string, merge bool) (int, any, error) {
	old, err := c.getZoneDoc(name)
	if err != nil {
		return 0, nil, err
	}
	body, err := c.params()
	if err != nil {
		return 0, nil, err
	}
	var next doc
	if merge {
		next = mergePatch(old, body, zoneImmutable...)
	} else {
		next = doc{}
		for _, k := range zoneImmutable {
			if v, ok := old[k]; ok {
				next[k] = v
			}
		}
		for k, v := range body {
			if !slices.Contains(zoneImmutable, k) && v != nil {
				next[k] = v
			}
		}
	}
	if err := c.validateZone(next); err != nil {
		return 0, nil, err
	}
	keys, err := listDocs(c.db, "dnsKey", name)
	if err != nil {
		return 0, nil, err
	}
	op := c.newOperation(name, "update", old, next)
	tx, err := c.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	if err := putDoc(tx, "zone", "", name, next); err != nil {
		return 0, nil, err
	}
	if err := ensureKeys(tx, next, keys, timestamp(c.s.now())); err != nil {
		return 0, nil, err
	}
	if err := putDoc(tx, "operation", name, str(op, "id"), op); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, op, nil
}

func (c *call) newOperation(zone, typ string, old, next doc) doc {
	return doc{
		"kind": operationKind, "id": strconv.FormatInt(c.s.nextID(), 10),
		"startTime": timestamp(c.s.now()), "status": "DONE", "type": typ,
		"zoneContext": doc{"oldValue": old, "newValue": next},
	}
}

func (c *call) deleteZone(name string) error {
	z, err := c.getZoneDoc(name)
	if err != nil {
		return err
	}
	rrsets, err := loadRRSets(c.db, name)
	if err != nil {
		return err
	}
	apex := str(z, "dnsName")
	for k := range rrsets {
		if k.name != apex || (k.typ != "NS" && k.typ != "SOA") {
			return notEmpty("The managed zone '%s' can't be deleted while it has record sets other than its NS and SOA records.", name)
		}
	}
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM rrsets WHERE zone = ?`, `DELETE FROM changes WHERE zone = ?`, `DELETE FROM docs WHERE kind IN ('operation', 'dnsKey') AND parent = ?`} {
		if _, err := tx.Exec(q, name); err != nil {
			return err
		}
	}
	if err := deleteDoc(tx, "zone", "", name); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- Operations ----

func (c *call) listOperations(zone string) (any, error) {
	if _, err := c.getZoneDoc(zone); err != nil {
		return nil, err
	}
	ops, err := listDocs(c.db, "operation", zone)
	if err != nil {
		return nil, err
	}
	ops, next, err := page(ops, c.q, 100)
	if err != nil {
		return nil, err
	}
	return listResponse("dns#operationsListResponse", "operations", nonNil(ops), next), nil
}

func (c *call) getOperation(zone, id string) (any, error) {
	if _, err := c.getZoneDoc(zone); err != nil {
		return nil, err
	}
	op, err := getDoc(c.db, "operation", zone, id)
	if err != nil {
		return nil, err
	}
	if op == nil {
		return nil, notFound("The 'parameters.operation' resource named '%s' does not exist.", id)
	}
	return op, nil
}

// ---- Record sets ----

func putRRSet(db execer, zone string, r RRSet) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO rrsets (zone, name, type, doc) VALUES (?, ?, ?, ?)
		ON CONFLICT (zone, name, type) DO UPDATE SET doc = excluded.doc`, zone, r.Name, r.Type, string(b))
	return err
}

func loadRRSets(db *sql.DB, zone string) (map[rrKey]RRSet, error) {
	rows, err := db.Query(`SELECT doc FROM rrsets WHERE zone = ?`, zone)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[rrKey]RRSet{}
	for rows.Next() {
		var raw string
		var r RRSet
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return nil, err
		}
		out[r.key()] = r
	}
	return out, rows.Err()
}

// sortedRRSets orders record sets with the apex first, then by name and type.
func sortedRRSets(m map[rrKey]RRSet, apex string) []RRSet {
	out := make([]RRSet, 0, len(m))
	for _, r := range m {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b RRSet) int {
		if (a.Name == apex) != (b.Name == apex) {
			if a.Name == apex {
				return -1
			}
			return 1
		}
		if d := strings.Compare(a.Name, b.Name); d != 0 {
			return d
		}
		return strings.Compare(a.Type, b.Type)
	})
	return out
}

func (c *call) listRRSets(zone string) (any, error) {
	z, err := c.getZoneDoc(zone)
	if err != nil {
		return nil, err
	}
	all, err := loadRRSets(c.db, zone)
	if err != nil {
		return nil, err
	}
	name, typ := c.q.Get("name"), strings.ToUpper(c.q.Get("type"))
	if typ != "" && name == "" {
		return nil, badRequest("Invalid value for 'parameters.name': the type filter needs a name.")
	}
	if name != "" {
		var ok bool
		if name, ok = normalizeDomain(name); !ok {
			return nil, invalidValue("parameters.name", c.q.Get("name"))
		}
	}
	items := sortedRRSets(all, str(z, "dnsName"))
	items = slices.DeleteFunc(items, func(r RRSet) bool {
		return (name != "" && r.Name != name) || (typ != "" && r.Type != typ)
	})
	items, next, err := page(items, c.q, 100)
	if err != nil {
		return nil, err
	}
	return listResponse("dns#resourceRecordSetsListResponse", "rrsets", nonNil(items), next), nil
}

// rrsetAt finds the record set at a name and type in a zone.
func (c *call) rrsetAt(zone, name, typ string) (RRSet, error) {
	n, ok := normalizeDomain(name)
	if !ok {
		return RRSet{}, invalidValue("parameters.name", name)
	}
	all, err := loadRRSets(c.db, zone)
	if err != nil {
		return RRSet{}, err
	}
	r, ok := all[rrKey{n, strings.ToUpper(typ)}]
	if !ok {
		return RRSet{}, notFound("The 'parameters.name' resource named '%s (%s)' does not exist.", n, strings.ToUpper(typ))
	}
	return r, nil
}

func (c *call) getRRSet(zone, name, typ string) (any, error) {
	if _, err := c.getZoneDoc(zone); err != nil {
		return nil, err
	}
	return c.rrsetAt(zone, name, typ)
}

func (c *call) createRRSet(zone string) (int, any, error) {
	var r RRSet
	if err := json.Unmarshal(c.body, &r); err != nil {
		return 0, nil, badRequest("Could not parse the request body as JSON: %v.", err)
	}
	ch, err := c.commit(zone, &Change{Additions: []RRSet{r}})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, ch.Additions[0], nil
}

func (c *call) patchRRSet(zone, name, typ string) (int, any, error) {
	if _, err := c.getZoneDoc(zone); err != nil {
		return 0, nil, err
	}
	old, err := c.rrsetAt(zone, name, typ)
	if err != nil {
		return 0, nil, err
	}
	next := old
	next.Rrdatas, next.SignatureRrdatas = slices.Clone(old.Rrdatas), slices.Clone(old.SignatureRrdatas)
	if err := json.Unmarshal(c.body, &next); err != nil {
		return 0, nil, badRequest("Could not parse the request body as JSON: %v.", err)
	}
	next.Name, next.Type = old.Name, old.Type
	ch, err := c.commit(zone, &Change{Deletions: []RRSet{old}, Additions: []RRSet{next}})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, ch.Additions[0], nil
}

func (c *call) deleteRRSet(zone, name, typ string) error {
	if _, err := c.getZoneDoc(zone); err != nil {
		return err
	}
	old, err := c.rrsetAt(zone, name, typ)
	if err != nil {
		return err
	}
	_, err = c.commit(zone, &Change{Deletions: []RRSet{old}})
	return err
}

// ---- Changes ----

func (c *call) createChange(zone string) (int, any, error) {
	var ch Change
	if err := json.Unmarshal(c.body, &ch); err != nil {
		return 0, nil, badRequest("Could not parse the request body as JSON: %v.", err)
	}
	done, err := c.commit(zone, &ch)
	if err != nil {
		return 0, nil, err
	}
	// The change has been applied; GCP answers a new change as pending.
	out := *done
	out.Status = "pending"
	return http.StatusOK, out, nil
}

// commit applies a change to a zone and records it, all or nothing.
func (c *call) commit(zone string, ch *Change) (*Change, error) {
	z, err := c.getZoneDoc(zone)
	if err != nil {
		return nil, err
	}
	if zoneHasNoRecords(z) {
		return nil, badRequest("The managed zone '%s' holds no records of its own.", zone)
	}
	if len(ch.Additions) == 0 && len(ch.Deletions) == 0 {
		return nil, badRequest("Invalid value for 'entity.change': a change needs at least one addition or deletion.")
	}
	if err := checkChangeQuota(ch); err != nil {
		return nil, err
	}
	apex := str(z, "dnsName")
	current, err := loadRRSets(c.db, zone)
	if err != nil {
		return nil, err
	}
	next, err := applyChange(apex, current, ch)
	if err != nil {
		return nil, err
	}
	if len(next) > len(current) {
		if err := limit("rrsetsPerManagedZone", len(next)); err != nil {
			return nil, err
		}
	}
	// Every change moves the zone's SOA serial on, unless it replaces the SOA itself.
	soa := rrKey{apex, "SOA"}
	if s, ok := next[soa]; ok && !slices.ContainsFunc(ch.Additions, func(r RRSet) bool { return r.key() == soa }) {
		next[soa] = bumpSerial(s)
	}

	var id int64
	if err := c.db.QueryRow(`SELECT COALESCE(MAX(id), 0) + 1 FROM changes WHERE zone = ?`, zone).Scan(&id); err != nil {
		return nil, err
	}
	ch.Kind, ch.ID, ch.StartTime, ch.Status, ch.IsServing = changeKind, strconv.FormatInt(id, 10), timestamp(c.s.now()), "done", true
	raw, err := json.Marshal(ch)
	if err != nil {
		return nil, err
	}
	tx, err := c.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for k := range current {
		if _, kept := next[k]; !kept {
			if _, err := tx.Exec(`DELETE FROM rrsets WHERE zone = ? AND name = ? AND type = ?`, zone, k.name, k.typ); err != nil {
				return nil, err
			}
		}
	}
	for _, r := range next {
		if err := putRRSet(tx, zone, r); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`INSERT INTO changes (zone, id, doc) VALUES (?, ?, ?)`, zone, id, string(raw)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ch, nil
}

func (c *call) loadChanges(zone string) ([]Change, error) {
	rows, err := c.db.Query(`SELECT doc FROM changes WHERE zone = ? ORDER BY id`, zone)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var raw string
		var ch Change
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &ch); err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

func (c *call) listChanges(zone string) (any, error) {
	if _, err := c.getZoneDoc(zone); err != nil {
		return nil, err
	}
	changes, err := c.loadChanges(zone)
	if err != nil {
		return nil, err
	}
	switch order := c.q.Get("sortOrder"); order {
	case "", "ascending":
	case "descending":
		slices.Reverse(changes)
	default:
		return nil, invalidValue("parameters.sortOrder", order)
	}
	changes, next, err := page(changes, c.q, 100)
	if err != nil {
		return nil, err
	}
	return listResponse("dns#changesListResponse", "changes", nonNil(changes), next), nil
}

func (c *call) getChange(zone, id string) (any, error) {
	if _, err := c.getZoneDoc(zone); err != nil {
		return nil, err
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return nil, notFound("The 'parameters.changeId' resource named '%s' does not exist.", id)
	}
	var raw string
	if err := c.db.QueryRow(`SELECT doc FROM changes WHERE zone = ? AND id = ?`, zone, n).Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return nil, notFound("The 'parameters.changeId' resource named '%s' does not exist.", id)
		}
		return nil, err
	}
	var ch Change
	if err := json.Unmarshal([]byte(raw), &ch); err != nil {
		return nil, err
	}
	return ch, nil
}
