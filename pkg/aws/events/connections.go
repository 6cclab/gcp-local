package events

import (
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Connections and API destinations are stored and described; aws-local
// doesn't call the endpoints, so an API destination target fails delivery
// with an error naming it.

type object = map[string]any

// storedObject is a connection or API destination: the fields it was created
// with, merged with later updates.
type storedObject struct {
	ID       string `json:"id"`
	Fields   object `json:"fields"`
	Created  int64  `json:"created"`
	Modified int64  `json:"modified"`
}

func (s *Service) registerConnections() {
	t := s.table
	protocol.Register(t, "CreateConnection", func(ctx context.Context, in *object) (*object, error) {
		return s.createObject(ctx, kindConn, in)
	})
	protocol.Register(t, "UpdateConnection", func(ctx context.Context, in *object) (*object, error) {
		return s.updateObject(ctx, kindConn, in)
	})
	protocol.Register(t, "DescribeConnection", func(ctx context.Context, in *object) (*object, error) {
		return s.describeObject(ctx, kindConn, in)
	})
	protocol.Register(t, "ListConnections", func(ctx context.Context, in *object) (*object, error) {
		return s.listObjects(ctx, kindConn, in)
	})
	protocol.Register(t, "DeleteConnection", func(ctx context.Context, in *object) (*object, error) {
		return s.deleteObject(ctx, kindConn, in)
	})
	protocol.Register(t, "CreateApiDestination", func(ctx context.Context, in *object) (*object, error) {
		return s.createObject(ctx, kindAPIDest, in)
	})
	protocol.Register(t, "UpdateApiDestination", func(ctx context.Context, in *object) (*object, error) {
		return s.updateObject(ctx, kindAPIDest, in)
	})
	protocol.Register(t, "DescribeApiDestination", func(ctx context.Context, in *object) (*object, error) {
		return s.describeObject(ctx, kindAPIDest, in)
	})
	protocol.Register(t, "ListApiDestinations", func(ctx context.Context, in *object) (*object, error) {
		return s.listObjects(ctx, kindAPIDest, in)
	})
	protocol.Register(t, "DeleteApiDestination", func(ctx context.Context, in *object) (*object, error) {
		return s.deleteObject(ctx, kindAPIDest, in)
	})
}

// objectNames holds the names AWS gives each kind's fields.
type objectNames struct {
	what, arnKey, stateKey, activeState, arnPath string
}

func namesOf(kind string) objectNames {
	if kind == kindConn {
		return objectNames{"Connection", "ConnectionArn", "ConnectionState", "AUTHORIZED", "connection"}
	}
	return objectNames{"ApiDestination", "ApiDestinationArn", "ApiDestinationState", "ACTIVE", "api-destination"}
}

func str(o object, key string) string {
	s, _ := o[key].(string)
	return s
}

func (s *Service) createObject(ctx context.Context, kind string, in *object) (*object, error) {
	n := namesOf(kind)
	name := str(*in, "Name")
	if !ruleNamePattern.MatchString(name) {
		return nil, validation("1 validation error detected: Value '%s' at 'name' failed to satisfy constraint: Member must satisfy regular expression pattern: [\\.\\-_A-Za-z0-9]+", name)
	}
	switch kind {
	case kindConn:
		if !slices.Contains([]string{"API_KEY", "BASIC", "OAUTH_CLIENT_CREDENTIALS"}, str(*in, "AuthorizationType")) {
			return nil, validation("AuthorizationType must be API_KEY, BASIC or OAUTH_CLIENT_CREDENTIALS.")
		}
		if _, ok := (*in)["AuthParameters"].(object); !ok {
			return nil, validation("AuthParameters is required.")
		}
	default:
		for _, k := range []string{"ConnectionArn", "InvocationEndpoint", "HttpMethod"} {
			if str(*in, k) == "" {
				return nil, validation("%s is required.", k)
			}
		}
		if _, ok := (*in)["InvocationRateLimitPerSecond"]; !ok {
			(*in)["InvocationRateLimitPerSecond"] = 300
		}
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var old storedObject
	if ok, err := getRec(ctx, tx, kind, c.Region, "", name, &old); err != nil {
		return nil, err
	} else if ok {
		return nil, alreadyExists("%s %s already exists.", n.what, name)
	}
	now := ms(s.now())
	rec := storedObject{ID: uuid.NewString(), Fields: *in, Created: now, Modified: now}
	delete(rec.Fields, "Tags")
	if err := putRec(ctx, tx, kind, c.Region, "", name, rec); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &object{n.arnKey: objectARN(n, c, name, rec.ID), n.stateKey: n.activeState, "CreationTime": tm(now), "LastModifiedTime": tm(now)}, nil
}

func objectARN(n objectNames, c protocol.Caller, name, id string) string {
	return awslocal.MakeARN("events", c.Region, c.Account, n.arnPath+"/"+name+"/"+id)
}

// view is the description of a stored object. Secrets in a connection's
// AuthParameters are dropped, as DescribeConnection does.
func view(n objectNames, c protocol.Caller, name string, r storedObject, summary bool) object {
	out := object{
		n.arnKey: objectARN(n, c, name, r.ID), "Name": name, n.stateKey: n.activeState,
		"CreationTime": tm(r.Created), "LastModifiedTime": tm(r.Modified),
	}
	for k, v := range r.Fields {
		if k == "Name" || k == "AuthParameters" || (summary && k == "Description") {
			continue
		}
		out[k] = v
	}
	if n.what == "Connection" {
		out["LastAuthorizedTime"] = tm(r.Created)
		if !summary {
			out["SecretArn"] = awslocal.MakeARN("secretsmanager", c.Region, c.Account, "secret:events!connection/"+name+"/"+r.ID)
			out["AuthParameters"] = redact(r.Fields["AuthParameters"])
		}
	}
	return out
}

func redact(v any) any {
	p, ok := v.(object)
	if !ok {
		return v
	}
	out := object{}
	for k, val := range p {
		sub, isObj := val.(object)
		if !isObj {
			out[k] = val
			continue
		}
		clean := object{}
		for sk, sv := range sub {
			switch sk {
			case "ApiKeyValue", "Password", "ClientSecret":
			default:
				clean[sk] = sv
			}
		}
		if cp, ok := clean["ClientParameters"].(object); ok {
			cc := object{}
			for ck, cv := range cp {
				if ck != "ClientSecret" {
					cc[ck] = cv
				}
			}
			clean["ClientParameters"] = cc
		}
		out[k] = clean
	}
	return out
}

func (s *Service) updateObject(ctx context.Context, kind string, in *object) (*object, error) {
	n := namesOf(kind)
	name := str(*in, "Name")
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var rec storedObject
	if ok, err := getRec(ctx, tx, kind, c.Region, "", name, &rec); err != nil {
		return nil, err
	} else if !ok {
		return nil, notFound("%s '%s' does not exist.", n.what, name)
	}
	for k, v := range *in {
		if k != "Name" {
			rec.Fields[k] = v
		}
	}
	rec.Modified = ms(s.now())
	if err := putRec(ctx, tx, kind, c.Region, "", name, rec); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &object{n.arnKey: objectARN(n, c, name, rec.ID), n.stateKey: n.activeState, "CreationTime": tm(rec.Created), "LastModifiedTime": tm(rec.Modified)}, nil
}

func (s *Service) describeObject(ctx context.Context, kind string, in *object) (*object, error) {
	n := namesOf(kind)
	name := str(*in, "Name")
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	var rec storedObject
	if ok, err := getRec(ctx, db, kind, c.Region, "", name, &rec); err != nil {
		return nil, err
	} else if !ok {
		return nil, notFound("%s '%s' does not exist.", n.what, name)
	}
	out := view(n, c, name, rec, false)
	return &out, nil
}

func (s *Service) listObjects(ctx context.Context, kind string, in *object) (*object, error) {
	n := namesOf(kind)
	var token *string
	if t := str(*in, "NextToken"); t != "" {
		token = &t
	}
	var limit *int32
	if l, ok := (*in)["Limit"].(float64); ok {
		v := int32(l)
		limit = &v
	}
	start, count, err := page(token, limit, 100, 100)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	recs, err := listRecs[storedObject](ctx, db, kind, c.Region, "")
	if err != nil {
		return nil, err
	}
	prefix := str(*in, "NamePrefix")
	all := []object{}
	for _, r := range recs {
		if strings.HasPrefix(r.Name, prefix) {
			all = append(all, view(n, c, r.Name, r.V, true))
		}
	}
	pageOut, next := slice(all, start, count)
	key := "Connections"
	if kind == kindAPIDest {
		key = "ApiDestinations"
	}
	out := object{key: pageOut}
	if next != nil {
		out["NextToken"] = *next
	}
	return &out, nil
}

func (s *Service) deleteObject(ctx context.Context, kind string, in *object) (*object, error) {
	n := namesOf(kind)
	name := str(*in, "Name")
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var rec storedObject
	if ok, err := getRec(ctx, tx, kind, c.Region, "", name, &rec); err != nil {
		return nil, err
	} else if !ok {
		return nil, notFound("%s '%s' does not exist.", n.what, name)
	}
	if _, err := delRec(ctx, tx, kind, c.Region, "", name); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if kind == kindAPIDest {
		return &object{}, nil
	}
	return &object{n.arnKey: objectARN(n, c, name, rec.ID), n.stateKey: "DELETING", "CreationTime": tm(rec.Created), "LastModifiedTime": tm(rec.Modified)}, nil
}
