package local

import (
	"fmt"
	"net"
	"strconv"
)

// ListenPort tries a previously allocated port before allocating a new one.
// A zero base lets the operating system select the fallback port.
func ListenPort(host string, previous, base int) (net.Listener, int, error) {
	listen := func(port int) (net.Listener, int, error) {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, 0, err
		}
		return ln, ln.Addr().(*net.TCPAddr).Port, nil
	}
	if previous != 0 {
		if ln, port, err := listen(previous); err == nil {
			return ln, port, nil
		}
	}
	if base == 0 {
		return listen(0)
	}
	for port := base; port < base+1000 && port <= 65535; port++ {
		if ln, actual, err := listen(port); err == nil {
			return ln, actual, nil
		}
	}
	return nil, 0, fmt.Errorf("no free listener port from %d upwards", base)
}
