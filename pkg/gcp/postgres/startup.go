package postgres

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
)

func Startup(conn net.Conn) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size < 8 || size > 10*1024 {
		return nil, errors.New("invalid PostgreSQL startup packet size")
	}
	buf := make([]byte, size)
	copy(buf, header[:])
	_, err := io.ReadFull(conn, buf[4:])
	return buf, err
}

const (
	CancelRequestCode = 80877102
	SSLRequestCode    = 80877103
	GSSRequestCode    = 80877104
)
