package dbserver

import (
	"io"
	"net"
	"time"
)

func Relay(client, backend net.Conn) {
	_ = client.SetDeadline(time.Time{})
	_ = backend.SetDeadline(time.Time{})
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(backend, client)
		backend.Close()
		close(done)
	}()
	_, _ = io.Copy(client, backend)
	client.Close()
	<-done
}
