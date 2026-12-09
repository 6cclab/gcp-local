package ssm

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"sigs.k8s.io/yaml"
)

const (
	SessionPath      = "/_aws/ssm/sessions/"
	sessions         = "session"
	sessionTokenLife = 5 * time.Minute
)

type sessionEndpointKey struct{}

type liveSession struct {
	mu              sync.Mutex
	caller          protocol.Caller
	id              string
	guest           ec2.ManagedGuest
	kind            string
	command         []string
	properties      map[string]string
	token           string
	validUntil      time.Time
	client          string
	socket          *websocket.Conn
	input           *io.PipeWriter
	processCancel   context.CancelFunc
	cancel          context.CancelFunc
	ctx             context.Context
	nextIn, nextOut uint64
	pending         []agentMessage
	ready           bool
}

func (s *Service) SetSessionEndpoint(endpoint func() string) { s.endpoint = endpoint }

func (s *Service) registerSessions() {
	registerSSM(s, "StartSession", serial(s, s.startSession))
	registerSSM(s, "ResumeSession", serial(s, s.resumeSession))
	registerSSM(s, "TerminateSession", serial(s, s.terminateSession))
	registerSSM(s, "DescribeSessions", s.describeSessions)
}

func (s *Service) streamURL(ctx context.Context, id string) (string, error) {
	base, _ := ctx.Value(sessionEndpointKey{}).(string)
	if base == "" && s.endpoint != nil {
		base = s.endpoint()
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", errors.New("SSM session endpoint is unavailable")
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = SessionPath + id
	u.RawPath, u.RawQuery, u.Fragment = "", "", ""
	return u.String(), nil
}

func (s *Service) sessionToken(l *liveSession) string {
	l.token = base64.RawURLEncoding.EncodeToString(randBytes(32))
	l.validUntil = s.now().Add(sessionTokenLife)
	return l.token
}

func randBytes(size int) []byte {
	b := make([]byte, size)
	_, _ = rand.Read(b)
	return b
}

func (s *Service) startSession(ctx context.Context, in *StartSessionInput) (*StartSessionOutput, error) {
	if s.closed {
		return nil, errors.New("SSM is closed")
	}
	guests, err := s.managed(ctx)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(guests, func(g ec2.ManagedGuest) bool { return g.ID == in.Target && g.Online && g.Container != "" })
	if i < 0 {
		return nil, ssmerr("TargetNotConnected", "%s is not connected.", in.Target)
	}
	name := in.DocumentName
	if name == "" {
		name = "SSM-SessionManagerRunShell"
	}
	doc, err := s.document(ctx, name, "", "")
	if err != nil {
		return nil, err
	}
	var body documentBody
	if err := yaml.Unmarshal([]byte(doc.Content), &body); err != nil {
		return nil, err
	}
	if doc.DocumentType != "Session" {
		return nil, ssmerr("InvalidDocument", "The document must be a Session document.")
	}
	params := documentParams(body, in.Parameters)
	c := protocol.CallerFrom(ctx)
	owner := c.Arn
	prefix := owner[strings.LastIndexAny(owner, ":/")+1:]
	if prefix == "" {
		prefix = "aws-local"
	}
	id := prefix + "-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	l := &liveSession{caller: c, id: id, guest: guests[i], kind: body.SessionType, properties: map[string]string{}}
	switch body.SessionType {
	case "Standard_Stream":
		l.command = []string{"/bin/sh", "-i"}
	case "InteractiveCommands":
		l.command = []string{"/bin/sh", "-c", strings.Join(params["command"], "\n")}
		if l.command[2] == "" {
			return nil, ssmerr("InvalidParameters", "The command parameter is required.")
		}
	case "Port":
		port := strings.Join(params["portNumber"], "")
		n, e := strconv.Atoi(port)
		if e != nil || n < 1 || n > 65535 {
			return nil, ssmerr("InvalidParameters", "The portNumber parameter must be between 1 and 65535.")
		}
		l.properties["portNumber"] = strconv.Itoa(n)
		l.properties["localPortNumber"] = strings.Join(params["localPortNumber"], "")
		if p := l.properties["localPortNumber"]; p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n < 0 || n > 65535 {
				return nil, ssmerr("InvalidParameters", "The localPortNumber parameter must be between 0 and 65535.")
			}
		}
		if name == "AWS-StartSSHSession" {
			l.properties["type"] = "StandardStream"
		} else {
			l.properties["type"] = "LocalPortForwarding"
		}
		l.command = []string{"/bin/bash", "-c", `exec 3<>"/dev/tcp/127.0.0.1/$1" || exit; exec 4<&0; cat <&4 >&3 & writer=$!; exec 4<&-; trap 'kill "$writer" 2>/dev/null || :' EXIT; cat <&3`, "ssm", l.properties["portNumber"]}
	default:
		return nil, ssmerr("InvalidDocument", "Session type %s is unavailable in aws-local.", body.SessionType)
	}
	u, err := s.streamURL(ctx, id)
	if err != nil {
		return nil, err
	}
	record := Session{SessionId: id, Target: in.Target, Status: "Connecting", StartDate: stamp(s.now()), Owner: owner, Reason: in.Reason, DocumentName: name}
	if err := s.save(ctx, sessions, id, record); err != nil {
		return nil, err
	}
	l.ctx, l.cancel = context.WithCancel(context.WithoutCancel(ctx))
	s.sessions[id] = l
	return &StartSessionOutput{SessionId: id, StreamUrl: u, TokenValue: s.sessionToken(l)}, nil
}

func (s *Service) session(ctx context.Context, id string) (Session, error) {
	r, err := readResource[Session](s, ctx, sessions, id)
	if missing(err) {
		err = ssmerr("DoesNotExistException", "The session %s does not exist.", id)
	}
	return r, err
}

func (s *Service) resumeSession(ctx context.Context, in *ResumeSessionInput) (*ResumeSessionOutput, error) {
	r, err := s.session(ctx, in.SessionId)
	if err != nil {
		return nil, err
	}
	l := s.sessions[in.SessionId]
	if l == nil || r.Status == "Terminated" {
		return nil, ssmerr("DoesNotExistException", "The session %s has ended.", in.SessionId)
	}
	u, err := s.streamURL(ctx, in.SessionId)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return &ResumeSessionOutput{SessionId: l.id, StreamUrl: u, TokenValue: s.sessionToken(l)}, nil
}

func (s *Service) terminateSession(ctx context.Context, in *TerminateSessionInput) (*TerminateSessionOutput, error) {
	r, err := s.session(ctx, in.SessionId)
	if err != nil {
		return nil, err
	}
	if r.Status != "Terminated" {
		r.Status, r.EndDate = "Terminated", stamp(s.now())
		if err := s.save(ctx, sessions, in.SessionId, r); err != nil {
			return nil, err
		}
	}
	if l := s.sessions[in.SessionId]; l != nil {
		s.endLiveSession(l, "")
	}
	return &TerminateSessionOutput{SessionId: in.SessionId}, nil
}

func (s *Service) endLiveSession(l *liveSession, message string) {
	delete(s.sessions, l.id)
	l.cancel()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.input != nil {
		_ = l.input.Close()
	}
	if l.socket != nil {
		l.send(s.newAgentMessage("channel_closed", 0, 0, marshalPayload(map[string]any{
			"MessageType": "channel_closed", "SchemaVersion": 1, "SessionId": l.id, "DestinationId": l.guest.ID, "Output": message,
		})))
		_ = l.socket.Close()
	}
}

func (s *Service) setSessionStatus(l *liveSession, status string) {
	r, err := s.session(l.ctx, l.id)
	if err != nil || r.Status == status || r.Status == "Terminated" {
		return
	}
	r.Status = status
	if status == "Terminated" {
		r.EndDate = stamp(s.now())
	}
	_ = s.save(l.ctx, sessions, l.id, r)
}

func (s *Service) describeSessions(ctx context.Context, in *DescribeSessionsInput) (*DescribeSessionsOutput, error) {
	if in.State != "Active" && in.State != "History" {
		return nil, invalid("State must be Active or History.")
	}
	records, err := listResources[Session](s, ctx, sessions)
	if err != nil {
		return nil, err
	}
	records = slices.DeleteFunc(records, func(r Session) bool {
		if (in.State == "Active") == (r.Status == "Terminated") {
			return true
		}
		return slices.ContainsFunc(in.Filters, func(f SessionFilter) bool {
			switch f.Key {
			case "Target":
				return r.Target != f.Value
			case "Status":
				return r.Status != f.Value
			case "Owner":
				return r.Owner != f.Value
			case "SessionId":
				return r.SessionId != f.Value
			case "InvokedAfter", "InvokedBefore":
				when, err := time.Parse(time.RFC3339, f.Value)
				return err != nil || f.Key == "InvokedAfter" && !r.StartDate.After(when) || f.Key == "InvokedBefore" && !r.StartDate.Before(when)
			}
			return false
		})
	})
	slices.SortStableFunc(records, func(a, b Session) int { return b.StartDate.Compare(a.StartDate.Time) })
	items, next, err := page(records, in.MaxResults, in.NextToken)
	return &DescribeSessionsOutput{Sessions: items, NextToken: next}, err
}

func (s *Service) SessionHandler() http.Handler {
	upgrader := websocket.Upgrader{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, SessionPath)
		s.mu.Lock()
		l := s.sessions[id]
		s.mu.Unlock()
		if l == nil {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetReadLimit(1 << 20)
		_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		var open struct{ TokenValue, ClientId string }
		if err := conn.ReadJSON(&open); err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Time{})
		if !s.attachSession(l, conn, open.TokenValue, open.ClientId) {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "Invalid session token"), time.Now().Add(time.Second))
			return
		}
		defer s.detachSession(l, conn)
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage {
				return
			}
			msg, err := decodeAgentMessage(data)
			if err != nil || !s.handleSessionFrame(l, conn, msg) {
				return
			}
		}
	})
}

func (s *Service) attachSession(l *liveSession, conn *websocket.Conn, token, client string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if s.closed || s.sessions[l.id] != l || !s.now().Before(l.validUntil) || subtle.ConstantTimeCompare([]byte(token), []byte(l.token)) != 1 {
		return false
	}
	if l.socket != nil {
		_ = l.socket.Close()
	}
	l.socket = conn
	reconnect := l.client == client && l.ready
	l.client = client
	if reconnect {
		for _, msg := range l.pending {
			l.send(msg)
		}
		s.setSessionStatus(l, "Connected")
		return true
	}
	l.nextIn, l.nextOut, l.pending, l.ready = 0, 0, nil, false
	l.output(s, payloadHandshakeRequest, marshalPayload(map[string]any{
		"AgentVersion":           "3.1.0.0",
		"RequestedClientActions": []map[string]any{{"ActionType": "SessionType", "ActionParameters": map[string]any{"SessionType": l.kind, "Properties": l.properties}}},
	}))
	return true
}

func (s *Service) detachSession(l *liveSession, conn *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.socket == conn {
		l.socket = nil
		if s.sessions[l.id] == l {
			s.setSessionStatus(l, "Disconnected")
		}
	}
}

func marshalPayload(v any) []byte { b, _ := json.Marshal(v); return b }

func (s *Service) newAgentMessage(kind string, payload uint32, seq uint64, body []byte) agentMessage {
	return agentMessage{messageType: kind, payloadType: payload, sequence: seq, id: uuid.New(), created: uint64(s.now().UnixMilli()), body: body}
}

// send and output run with the session mutex held.
func (l *liveSession) send(msg agentMessage) {
	if l.socket == nil {
		return
	}
	_ = l.socket.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := l.socket.WriteMessage(websocket.BinaryMessage, msg.encode()); err != nil {
		_ = l.socket.Close()
	}
}

func (l *liveSession) output(s *Service, payload uint32, body []byte) {
	msg := s.newAgentMessage("output_stream_data", payload, l.nextOut, body)
	if l.nextOut == 0 {
		msg.flags = 1
	}
	l.nextOut++
	l.pending = append(l.pending, msg)
	l.send(msg)
}

func (s *Service) handleSessionFrame(l *liveSession, conn *websocket.Conn, msg agentMessage) bool {
	l.mu.Lock()
	if l.socket != conn {
		l.mu.Unlock()
		return false
	}
	switch msg.messageType {
	case "acknowledge":
		var ack acknowledgement
		if json.Unmarshal(msg.body, &ack) == nil && ack.Type == "output_stream_data" {
			l.pending = slices.DeleteFunc(l.pending, func(p agentMessage) bool { return p.sequence == ack.Sequence && p.id.String() == ack.ID })
		}
		l.mu.Unlock()
		return true
	case "input_stream_data":
	default:
		l.mu.Unlock()
		return false
	}
	if msg.sequence > l.nextIn {
		l.mu.Unlock()
		return true
	}
	duplicate := msg.sequence < l.nextIn
	if !duplicate {
		l.nextIn++
	}
	l.send(s.newAgentMessage("acknowledge", 0, 0, marshalPayload(acknowledgement{Type: msg.messageType, ID: msg.id.String(), Sequence: msg.sequence, Sequential: true})))
	l.mu.Unlock()
	if duplicate {
		return true
	}
	switch msg.payloadType {
	case payloadHandshakeResponse:
		return s.completeHandshake(l, msg.body)
	case payloadData:
		if l.kind == "Port" {
			s.startSessionProcess(l)
		}
		l.mu.Lock()
		input := l.input
		l.mu.Unlock()
		if input != nil {
			_, _ = input.Write(msg.body)
		}
	case payloadFlag:
		if len(msg.body) != 4 {
			return false
		}
		switch binary.BigEndian.Uint32(msg.body) {
		case 1:
			if l.kind == "Port" {
				s.stopSessionStream(l)
			}
		case 2:
			_, _ = serial(s, s.terminateSession)(l.ctx, &TerminateSessionInput{SessionId: l.id})
			return false
		}
	case payloadSize:
		// The terminal starts at 80x24.
	}
	return true
}

func (s *Service) completeHandshake(l *liveSession, data []byte) bool {
	var response struct {
		Errors                 []string
		ProcessedClientActions []struct {
			ActionType   string
			ActionStatus int
		}
	}
	if json.Unmarshal(data, &response) != nil || len(response.Errors) > 0 ||
		!slices.ContainsFunc(response.ProcessedClientActions, func(action struct {
			ActionType   string
			ActionStatus int
		}) bool {
			return action.ActionType == "SessionType" && action.ActionStatus == 1
		}) {
		return false
	}
	s.mu.Lock()
	if s.closed || s.sessions[l.id] != l {
		s.mu.Unlock()
		return false
	}
	l.mu.Lock()
	if !l.ready {
		l.ready = true
		l.output(s, payloadHandshakeComplete, marshalPayload(map[string]any{"HandshakeTimeToComplete": 0, "CustomerMessage": ""}))
	}
	l.mu.Unlock()
	s.setSessionStatus(l, "Connected")
	s.mu.Unlock()
	if l.kind != "Port" || l.properties["type"] == "StandardStream" {
		s.startSessionProcess(l)
	}
	return true
}

func (s *Service) stopSessionStream(l *liveSession) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.input != nil {
		_ = l.input.Close()
		l.input = nil
		l.processCancel()
	}
}

func (s *Service) startSessionProcess(l *liveSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.sessions[l.id] != l {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.input != nil || !l.ready {
		return
	}
	reader, writer := io.Pipe()
	ctx, cancel := context.WithCancel(l.ctx)
	l.input, l.processCancel = writer, cancel
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		defer cancel()
		defer reader.Close()
		defer writer.Close()
		out := sessionOutput{service: s, live: l, input: writer}
		var err error
		if l.kind == "Port" {
			err = s.ec2.StreamManaged(ctx, l.guest, reader, out, l.command...)
		} else {
			err = s.ec2.TerminalManaged(ctx, l.guest, reader, out, l.command...)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.sessions[l.id] != l {
			return
		}
		l.mu.Lock()
		if l.input != writer {
			l.mu.Unlock()
			return
		}
		l.input = nil
		if l.kind == "Port" && l.properties["type"] == "LocalPortForwarding" {
			if err != nil && ctx.Err() == nil {
				l.output(s, payloadFlag, binary.BigEndian.AppendUint32(nil, 3))
			}
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()
		s.setSessionStatus(l, "Terminated")
		message := ""
		if err != nil && ctx.Err() == nil {
			message = err.Error()
		}
		s.endLiveSession(l, message)
	}()
}

type sessionOutput struct {
	service *Service
	live    *liveSession
	input   *io.PipeWriter
}

func (w sessionOutput) Write(data []byte) (int, error) {
	w.live.mu.Lock()
	defer w.live.mu.Unlock()
	if w.live.input != w.input {
		return len(data), nil
	}
	if len(w.live.pending) >= 1024 {
		return 0, errors.New("Session Manager unacknowledged output limit exceeded")
	}
	if w.live.ready {
		w.live.output(w.service, payloadData, slices.Clone(data))
	}
	return len(data), nil
}
