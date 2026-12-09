package events

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

func tagMap(tags []tag) map[string]string {
	if len(tags) == 0 {
		return nil
	}
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		m[t.Key] = t.Value
	}
	return m
}

func tagList(m map[string]string) []tag {
	out := make([]tag, 0, len(m))
	for k, v := range m {
		out = append(out, tag{k, v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

type busRec struct {
	Created     int64             `json:"created,omitempty"`
	Modified    int64             `json:"modified,omitempty"`
	Description string            `json:"description,omitempty"`
	KmsKey      string            `json:"kmsKey,omitempty"`
	DLC         json.RawMessage   `json:"dlc,omitempty"`
	LogConfig   json.RawMessage   `json:"logConfig,omitempty"`
	Policy      string            `json:"policy,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`
}

type createEventBusIn struct {
	Name             string          `json:"Name"`
	EventSourceName  string          `json:"EventSourceName"`
	Description      string          `json:"Description"`
	KmsKeyIdentifier string          `json:"KmsKeyIdentifier"`
	DeadLetterConfig json.RawMessage `json:"DeadLetterConfig"`
	LogConfig        json.RawMessage `json:"LogConfig"`
	Tags             []tag           `json:"Tags"`
}

type createEventBusOut struct {
	EventBusArn      string          `json:"EventBusArn"`
	Description      string          `json:"Description,omitempty"`
	KmsKeyIdentifier string          `json:"KmsKeyIdentifier,omitempty"`
	DeadLetterConfig json.RawMessage `json:"DeadLetterConfig,omitempty"`
	LogConfig        json.RawMessage `json:"LogConfig,omitempty"`
}

type busNameIn struct {
	Name *string `json:"Name"`
}

type eventBus struct {
	Name             string          `json:"Name"`
	Arn              string          `json:"Arn"`
	Description      string          `json:"Description,omitempty"`
	Policy           string          `json:"Policy,omitempty"`
	KmsKeyIdentifier string          `json:"KmsKeyIdentifier,omitempty"`
	DeadLetterConfig json.RawMessage `json:"DeadLetterConfig,omitempty"`
	LogConfig        json.RawMessage `json:"LogConfig,omitempty"`
	CreationTime     *protocol.Time  `json:"CreationTime,omitempty"`
	LastModifiedTime *protocol.Time  `json:"LastModifiedTime,omitempty"`
}

type listEventBusesIn struct {
	NamePrefix *string `json:"NamePrefix"`
	NextToken  *string `json:"NextToken"`
	Limit      *int32  `json:"Limit"`
}

type listEventBusesOut struct {
	EventBuses []eventBus `json:"EventBuses"`
	NextToken  *string    `json:"NextToken,omitempty"`
}

type updateEventBusIn struct {
	Name             *string         `json:"Name"`
	Description      *string         `json:"Description"`
	KmsKeyIdentifier *string         `json:"KmsKeyIdentifier"`
	DeadLetterConfig json.RawMessage `json:"DeadLetterConfig"`
	LogConfig        json.RawMessage `json:"LogConfig"`
}

type updateEventBusOut struct {
	Arn              string          `json:"Arn"`
	Name             string          `json:"Name"`
	Description      string          `json:"Description,omitempty"`
	KmsKeyIdentifier string          `json:"KmsKeyIdentifier,omitempty"`
	DeadLetterConfig json.RawMessage `json:"DeadLetterConfig,omitempty"`
	LogConfig        json.RawMessage `json:"LogConfig,omitempty"`
}

type empty struct{}

func (s *Service) registerBuses() {
	t := s.table
	protocol.Register(t, "CreateEventBus", s.createEventBus)
	protocol.Register(t, "DeleteEventBus", s.deleteEventBus)
	protocol.Register(t, "DescribeEventBus", s.describeEventBus)
	protocol.Register(t, "ListEventBuses", s.listEventBuses)
	protocol.Register(t, "UpdateEventBus", s.updateEventBus)
}

// getBus reads a bus. The default bus exists without a row until something
// (a policy, a tag) is stored on it.
func getBus(ctx context.Context, q querier, region, name string) (busRec, bool, error) {
	var b busRec
	ok, err := getRec(ctx, q, kindBus, region, "", name, &b)
	if err != nil {
		return b, false, err
	}
	if !ok && name == DefaultBus {
		return b, true, nil
	}
	return b, ok, nil
}

func requireBus(ctx context.Context, q querier, region, name string) (busRec, error) {
	b, ok, err := getBus(ctx, q, region, name)
	if err != nil {
		return b, err
	}
	if !ok {
		return b, notFound("Event bus %s does not exist.", name)
	}
	return b, nil
}

func (s *Service) createEventBus(ctx context.Context, in *createEventBusIn) (*createEventBusOut, error) {
	c := protocol.CallerFrom(ctx)
	if !busNamePattern.MatchString(in.Name) {
		return nil, validation("1 validation error detected: Value '%s' at 'name' failed to satisfy constraint: Member must satisfy regular expression pattern: [/\\.\\-_A-Za-z0-9]+", in.Name)
	}
	if in.Name == DefaultBus {
		return nil, alreadyExists("Event bus %s already exists.", in.Name)
	}
	if strings.HasPrefix(in.Name, "aws.") && in.EventSourceName == "" {
		return nil, validation("Event bus names can't start with \"aws.\".")
	}
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, ok, err := getBus(ctx, tx, c.Region, in.Name); err != nil {
		return nil, err
	} else if ok {
		return nil, alreadyExists("Event bus %s already exists.", in.Name)
	}
	now := ms(s.now())
	rec := busRec{Created: now, Modified: now, Description: in.Description, KmsKey: in.KmsKeyIdentifier, DLC: in.DeadLetterConfig, LogConfig: in.LogConfig, Tags: tagMap(in.Tags)}
	if err := putRec(ctx, tx, kindBus, c.Region, "", in.Name, rec); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &createEventBusOut{EventBusArn: busARN(c.Region, c.Account, in.Name), Description: in.Description, KmsKeyIdentifier: in.KmsKeyIdentifier, DeadLetterConfig: in.DeadLetterConfig, LogConfig: in.LogConfig}, nil
}

func (s *Service) deleteEventBus(ctx context.Context, in *busNameIn) (*empty, error) {
	name := busName(in.Name)
	if name == DefaultBus {
		return nil, validation("Cannot delete event bus %s.", name)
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
	// Rules and their targets go with the bus.
	if _, err := tx.ExecContext(ctx, `DELETE FROM events_records WHERE region = ? AND kind = ? AND parent = ?`, c.Region, kindRule, name); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events_records WHERE region = ? AND kind = ? AND parent LIKE ? ESCAPE '\'`,
		c.Region, kindTarget, likeEscape(name)+parentSep+"%"); err != nil {
		return nil, err
	}
	if _, err := delRec(ctx, tx, kindBus, c.Region, "", name); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func toEventBus(c protocol.Caller, name string, b busRec) eventBus {
	return eventBus{
		Name: name, Arn: busARN(c.Region, c.Account, name), Description: b.Description, Policy: b.Policy,
		KmsKeyIdentifier: b.KmsKey, DeadLetterConfig: b.DLC, LogConfig: b.LogConfig,
		CreationTime: tm(b.Created), LastModifiedTime: tm(b.Modified),
	}
}

func (s *Service) describeEventBus(ctx context.Context, in *busNameIn) (*eventBus, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	name := busName(in.Name)
	b, err := requireBus(ctx, db, c.Region, name)
	if err != nil {
		return nil, err
	}
	out := toEventBus(c, name, b)
	return &out, nil
}

func (s *Service) listEventBuses(ctx context.Context, in *listEventBusesIn) (*listEventBusesOut, error) {
	start, n, err := page(in.NextToken, in.Limit, 100, 100)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	recs, err := listRecs[busRec](ctx, db, kindBus, c.Region, "")
	if err != nil {
		return nil, err
	}
	all := []eventBus{}
	hasDefault := false
	for _, r := range recs {
		hasDefault = hasDefault || r.Name == DefaultBus
	}
	if !hasDefault {
		recs = append(recs, row[busRec]{Name: DefaultBus})
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].Name < recs[j].Name })
	for _, r := range recs {
		if in.NamePrefix == nil || strings.HasPrefix(r.Name, *in.NamePrefix) {
			all = append(all, toEventBus(c, r.Name, r.V))
		}
	}
	pageOut, next := slice(all, start, n)
	return &listEventBusesOut{EventBuses: pageOut, NextToken: next}, nil
}

func (s *Service) updateEventBus(ctx context.Context, in *updateEventBusIn) (*updateEventBusOut, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	name := busName(in.Name)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	b, err := requireBus(ctx, tx, c.Region, name)
	if err != nil {
		return nil, err
	}
	if in.Description != nil {
		b.Description = *in.Description
	}
	if in.KmsKeyIdentifier != nil {
		b.KmsKey = *in.KmsKeyIdentifier
	}
	if in.DeadLetterConfig != nil {
		b.DLC = in.DeadLetterConfig
	}
	if in.LogConfig != nil {
		b.LogConfig = in.LogConfig
	}
	b.Modified = ms(s.now())
	if err := putRec(ctx, tx, kindBus, c.Region, "", name, b); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &updateEventBusOut{Arn: busARN(c.Region, c.Account, name), Name: name, Description: b.Description, KmsKeyIdentifier: b.KmsKey, DeadLetterConfig: b.DLC, LogConfig: b.LogConfig}, nil
}
