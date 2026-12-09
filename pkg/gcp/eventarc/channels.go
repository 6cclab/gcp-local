package eventarc

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

const channels = "channels"
const connections = "channelConnections"

func resourceParts(name, collection string) (string, string, error) {
	parent, id, found := strings.Cut(name, "/"+collection+"/")
	if !found || !triggerIDPattern.MatchString(id) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid resource name %q.", name)
	}
	return parseLocation(parent)
}

type channelReader interface{ QueryRow(string, ...any) *sql.Row }

func readChannelResource(db channelReader, name string, out proto.Message) error {
	var spec []byte
	err := db.QueryRow("SELECT spec FROM eventarc_channels WHERE name = ?", name).Scan(&spec)
	if errors.Is(err, sql.ErrNoRows) {
		return status.Errorf(codes.NotFound, "Resource %s was not found.", name)
	}
	if err != nil {
		return err
	}
	return proto.Unmarshal(spec, out)
}

type channelWriter interface {
	Exec(string, ...any) (sql.Result, error)
}

func writeChannelResource(tx channelWriter, name string, value proto.Message) error {
	spec, err := proto.Marshal(value)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO eventarc_channels (name, spec) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET spec = excluded.spec", name, spec)
	return err
}

func (s *Service) readResourceLocked(name, collection string, out proto.Message) error {
	project, _, err := resourceParts(name, collection)
	if err != nil {
		return err
	}
	db, err := s.db(project)
	if err != nil {
		return err
	}
	return readChannelResource(db, name, out)
}

func (s *Service) channelLocked(name string) (*eventarcpb.Channel, error) {
	out := &eventarcpb.Channel{}
	return out, s.readResourceLocked(name, channels, out)
}

func (s *Service) GetChannel(_ context.Context, r *eventarcpb.GetChannelRequest) (*eventarcpb.Channel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.channelLocked(r.GetName())
}

func (s *Service) GetChannelConnection(_ context.Context, r *eventarcpb.GetChannelConnectionRequest) (*eventarcpb.ChannelConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &eventarcpb.ChannelConnection{}
	return out, s.readResourceLocked(r.GetName(), connections, out)
}

func listChannelResources[T proto.Message](s *Service, parent, collection string, size int32, token string, makeResource func() T) ([]T, string, error) {
	project, _, err := parseLocation(parent)
	if err != nil {
		return nil, "", err
	}
	offset := 0
	if token != "" {
		offset, err = strconv.Atoi(token)
		if err != nil || offset < 0 {
			return nil, "", status.Error(codes.InvalidArgument, "Invalid page token.")
		}
	}
	if size < 0 {
		return nil, "", status.Error(codes.InvalidArgument, "Page size must be nonnegative.")
	}
	if size == 0 {
		size = 50
	}
	size = min(size, 1000)
	prefix := parent + "/" + collection + "/"
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, "", err
	}
	rows, err := db.Query("SELECT spec FROM eventarc_channels WHERE name >= ? AND name < ? ORDER BY name LIMIT ? OFFSET ?", prefix, strings.TrimSuffix(prefix, "/")+"0", size+1, offset)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var spec []byte
		if err := rows.Scan(&spec); err != nil {
			return nil, "", err
		}
		item := makeResource()
		if err := proto.Unmarshal(spec, item); err != nil {
			return nil, "", err
		}
		out = append(out, item)
	}
	next := ""
	if len(out) > int(size) {
		out = out[:size]
		next = strconv.Itoa(offset + int(size))
	}
	return out, next, rows.Err()
}

func (s *Service) ListChannels(_ context.Context, r *eventarcpb.ListChannelsRequest) (*eventarcpb.ListChannelsResponse, error) {
	items, next, err := listChannelResources(s, r.GetParent(), channels, r.GetPageSize(), r.GetPageToken(), func() *eventarcpb.Channel { return &eventarcpb.Channel{} })
	return &eventarcpb.ListChannelsResponse{Channels: items, NextPageToken: next}, err
}

func (s *Service) ListChannelConnections(_ context.Context, r *eventarcpb.ListChannelConnectionsRequest) (*eventarcpb.ListChannelConnectionsResponse, error) {
	items, next, err := listChannelResources(s, r.GetParent(), connections, r.GetPageSize(), r.GetPageToken(), func() *eventarcpb.ChannelConnection { return &eventarcpb.ChannelConnection{} })
	return &eventarcpb.ListChannelConnectionsResponse{ChannelConnections: items, NextPageToken: next}, err
}

func (s *Service) mutateChannelResource(name, collection, verb string, value proto.Message, validate bool) (*longrunningpb.Operation, error) {
	project, location, err := resourceParts(name, collection)
	if err != nil {
		return nil, err
	}
	if validate {
		return &longrunningpb.Operation{Done: true, Result: &longrunningpb.Operation_Response{Response: mustAny(value)}}, nil
	}
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	switch verb {
	case "create":
		probe := value.ProtoReflect().New().Interface()
		err = readChannelResource(tx, name, probe)
		if err == nil {
			return nil, status.Errorf(codes.AlreadyExists, "Resource %s already exists.", name)
		}
		if status.Code(err) != codes.NotFound {
			return nil, err
		}
	case "delete":
		res, err := tx.Exec("DELETE FROM eventarc_channels WHERE name = ?", name)
		if err != nil {
			return nil, err
		}
		if count, err := res.RowsAffected(); err != nil || count == 0 {
			if err != nil {
				return nil, err
			}
			return nil, status.Errorf(codes.NotFound, "Resource %s was not found.", name)
		}
	}
	if verb != "delete" {
		if err := writeChannelResource(tx, name, value); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.resourceOperation(db, project, location, name, verb, value)
}

func (s *Service) CreateChannel(_ context.Context, r *eventarcpb.CreateChannelRequest) (*longrunningpb.Operation, error) {
	if r.GetChannel() == nil {
		return nil, status.Error(codes.InvalidArgument, "Channel is required.")
	}
	c := proto.Clone(r.GetChannel()).(*eventarcpb.Channel)
	c.Name = r.GetParent() + "/" + channels + "/" + r.GetChannelId()
	c.Uid, c.ActivationToken = randomID(), randomID()
	c.CreateTime = timestamppb.New(s.opts.Now())
	c.UpdateTime = c.CreateTime
	c.State = eventarcpb.Channel_PENDING
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateChannelResource(c.Name, channels, "create", c, r.GetValidateOnly())
}

func (s *Service) UpdateChannel(_ context.Context, r *eventarcpb.UpdateChannelRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.channelLocked(r.GetChannel().GetName())
	if err != nil {
		return nil, err
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"crypto_key_name", "labels"}
	}
	if err := rest.ApplyMask(c, r.GetChannel(), paths, "name", "uid", "create_time", "update_time", "state", "provider", "pubsub_topic", "activation_token"); err != nil {
		return nil, err
	}
	c.UpdateTime = timestamppb.New(s.opts.Now())
	return s.mutateChannelResource(c.Name, channels, "update", c, r.GetValidateOnly())
}

func (s *Service) DeleteChannel(_ context.Context, r *eventarcpb.DeleteChannelRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mutateChannelResource(r.GetName(), channels, "delete", &emptypb.Empty{}, r.GetValidateOnly())
}

func (s *Service) CreateChannelConnection(_ context.Context, r *eventarcpb.CreateChannelConnectionRequest) (*longrunningpb.Operation, error) {
	if r.GetChannelConnection() == nil {
		return nil, status.Error(codes.InvalidArgument, "Channel connection is required.")
	}
	c := proto.Clone(r.GetChannelConnection()).(*eventarcpb.ChannelConnection)
	c.Name = r.GetParent() + "/" + connections + "/" + r.GetChannelConnectionId()
	s.mu.Lock()
	defer s.mu.Unlock()
	channel, err := s.channelLocked(c.Channel)
	if err != nil {
		return nil, err
	}
	if c.ActivationToken == "" || c.ActivationToken != channel.ActivationToken {
		return nil, status.Error(codes.InvalidArgument, "Invalid channel activation token.")
	}
	c.ActivationToken = ""
	c.Uid = randomID()
	c.CreateTime = timestamppb.New(s.opts.Now())
	c.UpdateTime = c.CreateTime
	op, err := s.mutateChannelResource(c.Name, connections, "create", c, false)
	if err != nil {
		return nil, err
	}
	if err := s.setChannelStateLocked(channel, eventarcpb.Channel_ACTIVE); err != nil {
		project, _, _ := resourceParts(c.Name, connections)
		db, dbErr := s.db(project)
		if dbErr != nil {
			return nil, errors.Join(err, dbErr)
		}
		_, rollbackErr := db.Exec("DELETE FROM eventarc_channels WHERE name = ?", c.Name)
		return nil, errors.Join(err, rollbackErr)
	}
	return op, nil
}

func (s *Service) DeleteChannelConnection(_ context.Context, r *eventarcpb.DeleteChannelConnectionRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &eventarcpb.ChannelConnection{}
	if err := s.readResourceLocked(r.GetName(), connections, c); err != nil {
		return nil, err
	}
	channel, err := s.channelLocked(c.Channel)
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	op, err := s.mutateChannelResource(r.GetName(), connections, "delete", &emptypb.Empty{}, false)
	if err != nil {
		return nil, err
	}
	if channel.GetName() != "" {
		if err := s.setChannelStateLocked(channel, eventarcpb.Channel_INACTIVE); err != nil {
			project, _, _ := resourceParts(c.Name, connections)
			db, dbErr := s.db(project)
			if dbErr != nil {
				return nil, errors.Join(err, dbErr)
			}
			return nil, errors.Join(err, writeChannelResource(db, c.Name, c))
		}
	}
	return op, nil
}

func (s *Service) setChannelStateLocked(channel *eventarcpb.Channel, state eventarcpb.Channel_State) error {
	project, _, err := resourceParts(channel.Name, channels)
	if err != nil {
		return err
	}
	db, err := s.db(project)
	if err != nil {
		return err
	}
	channel.State, channel.ActivationToken = state, ""
	channel.UpdateTime = timestamppb.New(s.opts.Now())
	return writeChannelResource(db, channel.Name, channel)
}
