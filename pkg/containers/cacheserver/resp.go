package cacheserver

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Client sends commands to a Redis server. The service uses it to wait for
// a server to answer and to apply settings; tests replace it.
type Client interface {
	// Do connects to addr, authenticates when password isn't empty, runs one
	// command and returns its reply as text (an integer or a bulk string as
	// is, a simple string without its "+", an array's items joined by spaces). A Redis error reply is an error.
	Do(ctx context.Context, addr, password string, args ...string) (string, error)
}

// RESP talks the Redis protocol over TCP.
type RESP struct{ TLSConfig *tls.Config }

// callTimeout bounds one command, so a server that accepts connections and
// never answers (Docker's port proxy before Redis starts) fails the call.
const callTimeout = 5 * time.Second

func (r RESP) Do(ctx context.Context, addr, password string, args ...string) (string, error) {
	return r.DoAs(ctx, addr, "", password, args...)
}

// DoAs authenticates a named Redis ACL user before issuing the command.
func (resp RESP) DoAs(ctx context.Context, addr, username, password string, args ...string) (string, error) {
	var d net.Dialer
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	dial := d.DialContext
	if resp.TLSConfig != nil {
		dial = (&tls.Dialer{NetDialer: &d, Config: resp.TLSConfig}).DialContext
	}
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	r := bufio.NewReader(conn)
	if password != "" || username != "" {
		auth := []string{"AUTH"}
		if username != "" {
			auth = append(auth, username)
		}
		auth = append(auth, password)
		if _, err := roundTrip(conn, r, auth...); err != nil {
			return "", err
		}
	}
	return roundTrip(conn, r, args...)
}

func roundTrip(w io.Writer, r *bufio.Reader, args ...string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return "", err
	}
	return readReply(r)
}

func readReply(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	if len(line) < 3 || !strings.HasSuffix(line, "\r\n") {
		return "", errors.New("not a Redis reply")
	}
	kind, text := line[0], line[1:len(line)-2]
	switch kind {
	case '+', ':':
		return text, nil
	case '-':
		return "", errors.New(text)
	case '*':
		n, err := strconv.Atoi(text)
		if err != nil {
			return "", errors.New("not a Redis reply")
		}
		var items []string
		for i := 0; i < n; i++ {
			item, err := readReply(r)
			if err != nil {
				return "", err
			}
			items = append(items, item)
		}
		return strings.Join(items, " "), nil
	case '$':
		n, err := strconv.Atoi(text)
		if err != nil {
			return "", errors.New("not a Redis reply")
		}
		if n < 0 {
			return "", nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", err
		}
		return string(buf[:n]), nil
	}
	return "", errors.New("not a Redis reply")
}
