package ssm_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/creack/pty"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
)

func dockerSystems(t *testing.T) (systemsEnv, string) {
	t.Helper()
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to boot EC2 instances in Docker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	docker := &containers.Docker{}
	if err := docker.Available(ctx); err != nil {
		t.Fatal(err)
	}
	e := systems(t, docker, "off")
	e.profile(t)
	return e, e.launch(t, 1, true)[0]
}

func TestSystemsManagerDocker(t *testing.T) {
	e, id := dockerSystems(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	command := mustSSM(e.ssm.SendCommand(ctx, &ssm.SendCommandInput{DocumentName: aws.String("AWS-RunShellScript"), InstanceIds: []string{id},
		Parameters: map[string][]string{"commands": {"echo hi"}},
	}))(t).Command
	inv := e.waitCommand(t, aws.ToString(command.CommandId), id, "awsrunShellScript")
	if inv.Status != "Success" || aws.ToString(inv.StandardOutputContent) != "hi\n" {
		t.Fatalf("Docker invocation = %+v, stdout = %q, stderr = %q", inv, aws.ToString(inv.StandardOutputContent), aws.ToString(inv.StandardErrorContent))
	}
	session := mustSSM(e.ssm.StartSession(ctx, &ssm.StartSessionInput{Target: &id}))(t)
	client := connectSession(t, ctx, aws.ToString(session.StreamUrl), aws.ToString(session.TokenValue))
	client.handshake("Standard_Stream")
	client.input(1, "echo hi\n")
	client.readUntil("\nhi\n")
	client.input(1, "export SSM_RESUME_TEST=still-running; echo ready-to-resume\n")
	client.readUntil("\nready-to-resume\n")
	client.close()
	resumed := mustSSM(e.ssm.ResumeSession(ctx, &ssm.ResumeSessionInput{SessionId: session.SessionId}))(t)
	reattached := connectSession(t, ctx, aws.ToString(resumed.StreamUrl), aws.ToString(resumed.TokenValue))
	reattached.inputSequence = client.inputSequence
	reattached.input(1, "echo \"$SSM_RESUME_TEST\"\n")
	reattached.readUntil("\nstill-running\n")
	t.Log("Run Command and the Session Manager shell both returned hi from the instance")
	mustSSM(e.ssm.TerminateSession(ctx, &ssm.TerminateSessionInput{SessionId: session.SessionId}))(t)
	history := mustSSM(e.ssm.DescribeSessions(ctx, &ssm.DescribeSessionsInput{State: "History"}))(t)
	if len(history.Sessions) != 1 || history.Sessions[0].Status != "Terminated" {
		t.Fatalf("session history = %+v", history.Sessions)
	}
}

type sessionClient struct {
	t             *testing.T
	conn          *websocket.Conn
	inputSequence uint64
}

func connectSession(t *testing.T, ctx context.Context, streamURL, token string) *sessionClient {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, streamURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &sessionClient{t: t, conn: conn}
	t.Cleanup(c.close)
	deadline, _ := ctx.Deadline()
	_ = conn.SetReadDeadline(deadline)
	_ = conn.SetWriteDeadline(deadline)
	if err := conn.WriteJSON(map[string]string{"MessageSchemaVersion": "1.0", "TokenValue": token, "ClientId": "test-client"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *sessionClient) close() { _ = c.conn.Close() }

func (c *sessionClient) input(payloadType uint32, data string) {
	c.t.Helper()
	writeClientFrame(c.t, c.conn, "input_stream_data", payloadType, c.inputSequence, []byte(data))
	c.inputSequence++
}

func (c *sessionClient) nextOutput() (uint32, string, error) {
	for {
		kind, frame, err := c.conn.ReadMessage()
		if err != nil {
			return 0, "", err
		}
		if kind != websocket.BinaryMessage || len(frame) < 120 {
			c.t.Fatalf("unexpected frame: %x", frame)
		}
		msgType := strings.TrimSpace(string(frame[4:36]))
		if msgType == "channel_closed" {
			c.t.Fatalf("session closed: %s", frame[120:])
		}
		if msgType != "output_stream_data" {
			continue
		}
		payloadType := binary.BigEndian.Uint32(frame[112:116])
		seq := binary.BigEndian.Uint64(frame[48:56])
		var msgID uuid.UUID
		copy(msgID[:8], frame[72:80])
		copy(msgID[8:], frame[64:72])
		ack := mustSSM(json.Marshal(map[string]any{"AcknowledgedMessageType": msgType, "AcknowledgedMessageId": msgID.String(),
			"AcknowledgedMessageSequenceNumber": seq, "IsSequentialMessage": true}))(c.t)
		writeClientFrame(c.t, c.conn, "acknowledge", 0, 0, ack)
		return payloadType, string(frame[120:]), nil
	}
}

func (c *sessionClient) handshake(sessionType string) {
	c.t.Helper()
	typ, data, err := c.nextOutput()
	if err != nil || typ != 5 || !strings.Contains(data, sessionType) {
		c.t.Fatalf("handshake = %d %s (%v)", typ, data, err)
	}
	c.input(6, `{"ProcessedClientActions":[{"ActionType":"SessionType","ActionStatus":1}]}`)
	typ, data, err = c.nextOutput()
	if err != nil || typ != 7 {
		c.t.Fatalf("handshake completion = %d %s (%v)", typ, data, err)
	}
}

func (c *sessionClient) readUntil(want string) {
	c.t.Helper()
	var output strings.Builder
	for {
		typ, data, err := c.nextOutput()
		if err != nil {
			c.t.Fatalf("read Session Manager websocket: %v, output: %q", err, output.String())
		}
		if typ == 1 {
			output.WriteString(strings.ReplaceAll(data, "\r", ""))
		}
		if strings.Contains(output.String(), want) {
			return
		}
	}
}

func TestCancelCommandStopsGuestProcessDocker(t *testing.T) {
	e, id := dockerSystems(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	svc, g := dockerGuest(t, ctx, e, id)
	cmd := mustSSM(e.ssm.SendCommand(ctx, &ssm.SendCommandInput{DocumentName: aws.String("AWS-RunShellScript"), InstanceIds: []string{id},
		Parameters: map[string][]string{"commands": {`echo $$ > /tmp/ssm-cancel.pid; exec sleep 600`}},
	}))(t).Command
	var pid string
	untilSSM(t, func(ctx context.Context) bool {
		out, err := svc.ExecManaged(ctx, g, "cat", "/tmp/ssm-cancel.pid")
		pid = strings.TrimSpace(string(out))
		return err == nil && pid != ""
	})
	mustSSM(e.ssm.CancelCommand(ctx, &ssm.CancelCommandInput{CommandId: cmd.CommandId}))(t)
	untilSSM(t, func(ctx context.Context) bool {
		_, err := svc.ExecManaged(ctx, g, "/bin/sh", "-c", `test ! -d "/proc/$1"`, "ssm-test", pid)
		return err == nil
	})
}

func dockerGuest(t *testing.T, ctx context.Context, e systemsEnv, id string) (*ec2.Service, ec2.ManagedGuest) {
	t.Helper()
	svc := stack.Get[*ec2.Service](e.stack, "ec2")
	guests := mustSSM(svc.ManagedGuests(protocol.WithCaller(ctx, protocol.Caller{Region: e.cfg.Region, Account: awslocal.DefaultAccount})))(t)
	if len(guests) != 1 || guests[0].ID != id {
		t.Fatalf("unexpected EC2 guests: %+v", guests)
	}
	return svc, guests[0]
}

func TestPortForwardingDocker(t *testing.T) {
	e, id := dockerSystems(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ec2svc, guest := dockerGuest(t, ctx, e, id)
	reader, writer := io.Pipe()
	defer reader.Close()
	ready := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(reader)
		if scanner.Scan() {
			ready <- scanner.Text()
		} else {
			close(ready)
		}
		_, _ = io.Copy(io.Discard, reader)
	}()
	const server = `
		my $server=IO::Socket::INET->new(LocalAddr=>"127.0.0.1",LocalPort=>0,Listen=>1) or die $!;
		$|=1; print $server->sockport, "
";
		my $client=$server->accept or die $!;
		$client->autoflush(1);
		print $client "forwarded ", scalar <$client>;
	`
	done := make(chan error, 1)
	go func() {
		err := ec2svc.StreamManaged(ctx, guest, nil, writer, "perl", "-MIO::Socket::INET", "-e", server)
		_ = writer.Close()
		done <- err
	}()
	var port string
	select {
	case port = <-ready:
		if port == "" {
			t.Fatalf("guest listener did not start: %v", <-done)
		}
	case <-ctx.Done():
		t.Fatal("guest listener did not start")
	}
	session := mustSSM(e.ssm.StartSession(ctx, &ssm.StartSessionInput{Target: &id, DocumentName: aws.String("AWS-StartPortForwardingSession"),
		Parameters: map[string][]string{"portNumber": {port}, "localPortNumber": {"0"}}}))(t)
	client := connectSession(t, ctx, aws.ToString(session.StreamUrl), aws.ToString(session.TokenValue))
	client.handshake("Port")
	client.input(1, "hi\n")
	client.readUntil("forwarded hi\n")
	mustSSM(e.ssm.TerminateSession(ctx, &ssm.TerminateSessionInput{SessionId: session.SessionId}))(t)
}

func writeClientFrame(t *testing.T, c *websocket.Conn, kind string, payloadType uint32, sequence uint64, payload []byte) {
	t.Helper()
	b := make([]byte, 120+len(payload))
	id := uuid.New()
	binary.BigEndian.PutUint32(b, 116)
	copy(b[4:36], kind+strings.Repeat(" ", 32-len(kind)))
	binary.BigEndian.PutUint32(b[36:], 1)
	binary.BigEndian.PutUint64(b[40:], uint64(time.Now().UnixMilli()))
	binary.BigEndian.PutUint64(b[48:], sequence)
	copy(b[64:72], id[8:])
	copy(b[72:80], id[:8])
	sum := sha256.Sum256(payload)
	copy(b[80:112], sum[:])
	binary.BigEndian.PutUint32(b[112:], payloadType)
	binary.BigEndian.PutUint32(b[116:], uint32(len(payload)))
	copy(b[120:], payload)
	if err := c.WriteMessage(websocket.BinaryMessage, b); err != nil {
		t.Fatal(err)
	}
}

func TestSessionManagerPluginDocker(t *testing.T) {
	if _, err := exec.LookPath("session-manager-plugin"); err != nil {
		t.Skip("session-manager-plugin is not installed")
	}
	awsCLI, err := exec.LookPath("aws")
	if err != nil {
		t.Skip("AWS CLI is not installed")
	}
	e, id := dockerSystems(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, awsCLI, "ssm", "start-session", "--target", id, "--region", e.cfg.Region)
	cmd.Env = append(os.Environ(), "AWS_ENDPOINT_URL="+aws.ToString(e.cfg.BaseEndpoint), "AWS_ENDPOINT_URL_SSM="+aws.ToString(e.cfg.BaseEndpoint),
		"AWS_ACCESS_KEY_ID=test", "AWS_SECRET_ACCESS_KEY=test", "AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null",
		"AWS_SSM_PLUGIN_ADDITIONAL_STREAM_HOSTS=127.0.0.1", "AWS_EC2_METADATA_DISABLED=true", "AWS_PAGER=", "AWS_SESSION_TOKEN=", "TERM=xterm")
	terminal := mustSSM(pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80}))(t)
	defer terminal.Close()
	lines := bufio.NewScanner(terminal)
	var transcript strings.Builder
	sent, read := false, false
	for lines.Scan() {
		line := lines.Text()
		transcript.WriteString(line + "\n")
		if !sent && strings.Contains(line, "Starting session with SessionId") {
			if _, err := terminal.WriteString("echo 'ssm-'plugin-ok\n"); err != nil {
				t.Fatal(err)
			}
			sent = true
		}
		if strings.TrimSpace(line) == "ssm-plugin-ok" {
			read = true
			_, _ = terminal.WriteString("exit\n")
		}
	}
	if err := cmd.Wait(); err != nil || !read {
		t.Fatalf("session-manager-plugin output (exit %v):\n%s", err, transcript.String())
	}
	t.Log("The AWS CLI and session-manager-plugin ran a command in the instance shell")
}
