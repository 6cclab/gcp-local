package local

import (
	"fmt"
	"net"
	"syscall"
	"time"
)

// PrivateDialer checks the address selected by DNS immediately before dialing.
func PrivateDialer(timeout time.Duration, allowed func(net.IP) bool, denied func(string) error) *net.Dialer {
	return &net.Dialer{
		Timeout: timeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip == nil || !allowed(ip) {
				return denied(host)
			}
			return nil
		},
	}
}

func LocalDialer(timeout time.Duration) *net.Dialer {
	return PrivateDialer(timeout, func(ip net.IP) bool {
		return ip.IsLoopback() || ip.IsPrivate()
	}, func(host string) error {
		return fmt.Errorf("address %s is outside local and private networks", host)
	})
}
