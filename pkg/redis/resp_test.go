package redis

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
)

// serveRESP answers each connection's commands from replies, in order, and
// records the commands it got.
func serveRESP(t *testing.T, replies ...string) (addr string, got chan []string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got = make(chan []string, 10)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for _, reply := range replies {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					n, _ := strconv.Atoi(strings.TrimSpace(line[1:])) // "*N"
					var cmd []string
					for i := 0; i < n; i++ {
						r.ReadString('\n') // "$len"
						arg, _ := r.ReadString('\n')
						cmd = append(cmd, strings.TrimSuffix(arg, "\r\n"))
					}
					got <- cmd
					c.Write([]byte(reply))
				}
			}()
		}
	}()
	return ln.Addr().String(), got
}

func TestRESPSendsCommandsAsArrays(t *testing.T) {
	addr, got := serveRESP(t, "+OK\r\n")
	out, err := RESP{}.Do(context.Background(), addr, "", "CONFIG", "SET", "notify-keyspace-events", "KEA")
	if err != nil || out != "OK" {
		t.Fatalf("got %q, %v", out, err)
	}
	if cmd := <-got; strings.Join(cmd, "|") != "CONFIG|SET|notify-keyspace-events|KEA" {
		t.Errorf("command: %q", cmd)
	}
}

func TestRESPAuthenticatesFirst(t *testing.T) {
	addr, got := serveRESP(t, "+OK\r\n", "+PONG\r\n")
	out, err := RESP{}.Do(context.Background(), addr, "s3cret", "PING")
	if err != nil || out != "PONG" {
		t.Fatalf("got %q, %v", out, err)
	}
	if a, b := <-got, <-got; strings.Join(a, " ") != "AUTH s3cret" || strings.Join(b, " ") != "PING" {
		t.Errorf("commands: %q then %q", a, b)
	}
}

func TestRESPReplies(t *testing.T) {
	tests := []struct {
		reply, want, err string
	}{
		{"+PONG\r\n", "PONG", ""},
		{":42\r\n", "42", ""},
		{"$5\r\nhello\r\n", "hello", ""},
		{"$-1\r\n", "", ""},
		{"*2\r\n$16\r\nmaxmemory-policy\r\n$10\r\nnoeviction\r\n", "maxmemory-policy noeviction", ""},
		{"-ERR unknown command\r\n", "", "ERR unknown command"},
		{"-WRONGPASS invalid username-password pair\r\n", "", "WRONGPASS"},
		{"HTTP/1.1 400 Bad Request\r\n", "", "not a Redis reply"},
	}
	for _, tt := range tests {
		addr, _ := serveRESP(t, tt.reply)
		got, err := RESP{}.Do(context.Background(), addr, "", "PING")
		if got != tt.want || (err == nil) != (tt.err == "") || (err != nil && !strings.Contains(err.Error(), tt.err)) {
			t.Errorf("%q: got %q, %v", tt.reply, got, err)
		}
	}
}

func TestRESPServerThatHangsUp(t *testing.T) {
	// Docker's port proxy accepts a connection and closes it before Redis is up.
	addr, _ := serveRESP(t) // no replies: closes the connection at once
	if _, err := (RESP{}).Do(context.Background(), addr, "", "PING"); err == nil {
		t.Error("a closed connection should fail")
	}
}
