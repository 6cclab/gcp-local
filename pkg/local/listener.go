package local

import (
	"fmt"
	"io"
	"net"
	"strconv"
)

// ListenPort tries a previously allocated port before allocating a new one.
func ListenPort(host string, previous, base int) (net.Listener, int, error) {
	socket, port, err := ListenSocket("tcp", host, previous, base, nil)
	if err != nil {
		return nil, 0, err
	}
	return socket.(net.Listener), port, nil
}

// ListenSocket allocates a TCP or UDP socket. A zero base uses an ephemeral port.
func ListenSocket(network, host string, previous, base int, reserved func(int) bool) (io.Closer, int, error) {
	listen := func(port int) (io.Closer, int, error) {
		if port != 0 && reserved != nil && reserved(port) {
			return nil, 0, fmt.Errorf("listener port %d is reserved", port)
		}
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		if network == "udp" {
			socket, err := net.ListenPacket(network, addr)
			if err != nil {
				return nil, 0, err
			}
			return socket, socket.LocalAddr().(*net.UDPAddr).Port, nil
		}
		ln, err := net.Listen(network, addr)
		if err != nil {
			return nil, 0, err
		}
		return ln, ln.Addr().(*net.TCPAddr).Port, nil
	}
	if previous != 0 {
		if socket, port, err := listen(previous); err == nil {
			return socket, port, nil
		}
	}
	if base == 0 {
		for range 32 {
			socket, port, err := listen(0)
			if err != nil || reserved == nil || !reserved(port) {
				return socket, port, err
			}
			socket.Close()
		}
		return nil, 0, fmt.Errorf("no free ephemeral listener port")
	}
	for port := base; port < base+1000 && port <= 65535; port++ {
		if socket, actual, err := listen(port); err == nil {
			return socket, actual, nil
		}
	}
	return nil, 0, fmt.Errorf("no free listener port from %d upwards", base)
}
