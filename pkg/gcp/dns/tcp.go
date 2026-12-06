package dns

import (
	"bufio"
	"net"
	"slices"
	"sync"
	"time"
)

// ShareTCP splits a listening socket between the REST API and length-prefixed DNS.
func ShareTCP(listener net.Listener, additional ...net.Listener) (http, dns net.Listener) {
	mux := &tcpMux{listeners: append([]net.Listener{listener}, additional...), done: make(chan struct{})}
	h := &tcpBranch{mux: mux, connections: make(chan net.Conn), done: make(chan struct{}), ownsSocket: true}
	d := &tcpBranch{mux: mux, connections: make(chan net.Conn), done: make(chan struct{})}
	for _, listener := range mux.listeners {
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					mux.shutdown(err)
					return
				}
				go classifyTCP(conn, h, d)
			}
		}()
	}
	return h, d
}

type tcpMux struct {
	listeners []net.Listener
	done      chan struct{}
	close     sync.Once
	err       error
}

func (m *tcpMux) shutdown(err error) {
	m.close.Do(func() {
		m.err = err
		close(m.done)
		for _, listener := range m.listeners {
			_ = listener.Close()
		}
	})
}

type tcpBranch struct {
	mux         *tcpMux
	connections chan net.Conn
	done        chan struct{}
	close       sync.Once
	ownsSocket  bool
}

func (b *tcpBranch) Accept() (net.Conn, error) {
	select {
	case conn := <-b.connections:
		return conn, nil
	case <-b.done:
		return nil, net.ErrClosed
	case <-b.mux.done:
		return nil, b.mux.err
	}
}
func (b *tcpBranch) Addr() net.Addr { return b.mux.listeners[0].Addr() }
func (b *tcpBranch) Close() error {
	b.close.Do(func() {
		close(b.done)
		if b.ownsSocket {
			b.mux.shutdown(net.ErrClosed)
		}
	})
	return nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c bufferedConn) Read(data []byte) (int, error) { return c.reader.Read(data) }

func classifyTCP(conn net.Conn, http, dns *tcpBranch) {
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(conn)
	prefix, err := reader.Peek(4)
	if err != nil {
		conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	branch := dns
	if slices.Contains([]string{"GET ", "POST", "PUT ", "PATC", "DELE", "HEAD", "OPTI", "CONN", "TRAC", "PRI "}, string(prefix)) {
		branch = http
	}
	wrapped := bufferedConn{conn, reader}
	select {
	case branch.connections <- wrapped:
	case <-branch.done:
		conn.Close()
	case <-branch.mux.done:
		conn.Close()
	}
}
