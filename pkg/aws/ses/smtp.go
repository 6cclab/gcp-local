package ses

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

// maxInboundSize is SES's limit on the size of a received message.
const maxInboundSize = 40 << 20

// smtpIdle is how long a connection can stay silent. It is network time, not
// service time, so it uses the real clock.
const smtpIdle = 5 * time.Minute

type smtpListener struct {
	mu     sync.Mutex
	ln     net.Listener
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
	cancel context.CancelFunc
	ctx    context.Context
}

// ServeSMTP receives mail on ln until the service closes. It takes mail for
// addresses that have a verified identity in a region with an active
// receipt rule set, and runs that rule set's rules on it.
func (s *Service) ServeSMTP(ln net.Listener) {
	l := &s.smtp
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ln, l.conns = ln, map[net.Conn]struct{}{}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			l.mu.Lock()
			l.conns[conn] = struct{}{}
			l.wg.Add(1)
			l.mu.Unlock()
			go func() {
				defer l.wg.Done()
				s.serveSMTPConn(l.ctx, conn)
				l.mu.Lock()
				delete(l.conns, conn)
				l.mu.Unlock()
				conn.Close()
			}()
		}
	}()
}

// SMTPAddr is where the SMTP listener is, or "" when there is none.
func (s *Service) SMTPAddr() string {
	s.smtp.mu.Lock()
	defer s.smtp.mu.Unlock()
	if s.smtp.ln == nil {
		return ""
	}
	return s.smtp.ln.Addr().String()
}

func (s *Service) stopSMTP() {
	l := &s.smtp
	l.mu.Lock()
	if l.ln == nil {
		l.mu.Unlock()
		return
	}
	l.cancel()
	l.ln.Close()
	for conn := range l.conns {
		conn.Close()
	}
	l.mu.Unlock()
	l.wg.Wait()
	l.mu.Lock()
	l.ln = nil
	l.mu.Unlock()
}

// smtpRecipient is an accepted RCPT TO, and where its mail goes.
type smtpRecipient struct {
	address string
	scopes  []receiptScope
}

type smtpSession struct {
	from       string
	haveSender bool
	recipients []smtpRecipient
}

func (s *Service) serveSMTPConn(ctx context.Context, conn net.Conn) {
	r := bufio.NewReader(conn)
	reply := func(format string, args ...any) bool {
		_, err := fmt.Fprintf(conn, format+"\r\n", args...)
		return err == nil
	}
	host := "aws-local"
	if !reply("220 %s ESMTP aws-local SES", host) {
		return
	}
	var session smtpSession
	for {
		conn.SetReadDeadline(time.Now().Add(smtpIdle))
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO":
			ok := reply("250-%s", host) && reply("250-SIZE %d", maxInboundSize) && reply("250 8BITMIME")
			if !ok {
				return
			}
		case "HELO":
			reply("250 %s", host)
		case "MAIL":
			address, ok := smtpPath(arg, "FROM:")
			if !ok {
				reply("501 5.5.4 Syntax: MAIL FROM:<address>")
				continue
			}
			session = smtpSession{from: address, haveSender: true}
			reply("250 2.1.0 Ok")
		case "RCPT":
			if !session.haveSender {
				reply("503 5.5.1 Send MAIL FROM first")
				continue
			}
			address, ok := smtpPath(arg, "TO:")
			if !ok || address == "" {
				reply("501 5.5.4 Syntax: RCPT TO:<address>")
				continue
			}
			scopes, err := s.receiptScopes(ctx, address)
			switch {
			case err != nil:
				log.Printf("ses: look up recipient %s: %v", address, err)
				reply("451 4.3.0 Could not look up the recipient. Try again.")
			case len(scopes) == 0:
				reply("550 5.1.1 <%s>: Recipient address rejected: no verified identity has an active receipt rule set for it.", address)
			default:
				session.recipients = append(session.recipients, smtpRecipient{address, scopes})
				reply("250 2.1.5 Ok")
			}
		case "DATA":
			if len(session.recipients) == 0 {
				reply("503 5.5.1 Send RCPT TO first")
				continue
			}
			if !reply("354 End data with <CR><LF>.<CR><LF>") {
				return
			}
			raw, err := readData(r, conn, smtpIdle)
			switch {
			case errors.Is(err, errTooLarge):
				reply("552 5.3.4 Message exceeds the %d byte limit", maxInboundSize)
			case err != nil:
				return
			default:
				id, err := s.receive(ctx, session.from, session.recipients, raw)
				if err != nil {
					log.Printf("ses: receive mail from %s: %v", session.from, err)
					reply("451 4.3.0 Could not process the message. Try again.")
				} else {
					reply("250 2.0.0 Ok: queued as %s", id)
				}
			}
			session = smtpSession{}
		case "RSET":
			session = smtpSession{}
			reply("250 2.0.0 Ok")
		case "NOOP":
			reply("250 2.0.0 Ok")
		case "VRFY":
			reply("252 2.5.2 Cannot VRFY user")
		case "QUIT":
			reply("221 2.0.0 Bye")
			return
		default:
			reply("502 5.5.2 Command not recognized")
		}
	}
}

// smtpPath reads the address in "FROM:<address> SIZE=..." or "TO:<address>".
func smtpPath(arg, prefix string) (string, bool) {
	arg = strings.TrimSpace(arg)
	if len(arg) < len(prefix) || !strings.EqualFold(arg[:len(prefix)], prefix) {
		return "", false
	}
	rest := strings.TrimSpace(arg[len(prefix):])
	if !strings.HasPrefix(rest, "<") {
		return "", false
	}
	end := strings.IndexByte(rest, '>')
	if end < 0 {
		return "", false
	}
	return rest[1:end], true
}

var errTooLarge = errors.New("message too large")

// readData reads a DATA body up to the line that holds only a dot, and undoes
// the dot-stuffing. Lines end in CRLF in the result.
func readData(r *bufio.Reader, conn net.Conn, idle time.Duration) ([]byte, error) {
	var body bytes.Buffer
	tooLarge := false
	for {
		conn.SetReadDeadline(time.Now().Add(idle))
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "." {
			break
		}
		line = strings.TrimPrefix(line, ".")
		if body.Len()+len(line)+2 > maxInboundSize {
			tooLarge = true
			continue
		}
		body.WriteString(line + "\r\n")
	}
	if tooLarge {
		return nil, errTooLarge
	}
	return body.Bytes(), nil
}
