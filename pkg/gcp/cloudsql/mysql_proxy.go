package cloudsql

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"io"
	"net"
)

const (
	mysqlSSL              = 1 << 11
	mysqlSecureConnection = 1 << 15
	mysqlLenencAuth       = 1 << 21
)

type mysqlPacket struct {
	seq  byte
	data []byte
}

func readMySQL(r io.Reader) (mysqlPacket, bool) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return mysqlPacket{}, false
	}
	size := int(header[0]) | int(header[1])<<8 | int(header[2])<<16
	// Authentication messages are small. Query packets bypass this parser.
	if size > 64*1024 {
		return mysqlPacket{}, false
	}
	p := mysqlPacket{seq: header[3], data: make([]byte, size)}
	_, err := io.ReadFull(r, p.data)
	return p, err == nil
}

func writeMySQL(w io.Writer, seq byte, data []byte) bool {
	n := len(data)
	header := []byte{byte(n), byte(n >> 8), byte(n >> 16), seq}
	if _, err := w.Write(header); err != nil {
		return false
	}
	_, err := w.Write(data)
	return err == nil
}

func mysqlNonce(data []byte) []byte {
	end := bytes.IndexByte(data, 0)
	if len(data) == 0 || data[0] != 10 || end < 1 || len(data) < end+45 {
		return nil
	}
	start := end + 5
	return append(append([]byte{}, data[start:start+8]...), data[start+27:start+39]...)
}

func mysqlUser(data []byte) (User, int) {
	if len(data) <= 32 {
		return User{}, 0
	}
	end := bytes.IndexByte(data[32:], 0)
	if end < 0 {
		return User{}, 0
	}
	return User{Name: string(data[32 : 32+end]), Host: "%"}, 33 + end
}

func mysqlReplaceAuth(data []byte, start int, scramble []byte) []byte {
	if start >= len(data) {
		return nil
	}
	flags := binary.LittleEndian.Uint32(data)
	if flags&(mysqlSecureConnection|mysqlLenencAuth) == 0 {
		return nil
	}
	n, skip := int(data[start]), 1
	if flags&mysqlLenencAuth != 0 && n >= 251 {
		switch n {
		case 252:
			if len(data)-start < 3 {
				return nil
			}
			n, skip = int(binary.LittleEndian.Uint16(data[start+1:])), 3
		case 253:
			if len(data)-start < 4 {
				return nil
			}
			n, skip = int(data[start+1])|int(data[start+2])<<8|int(data[start+3])<<16, 4
		default:
			return nil
		}
	}
	if start+skip+n > len(data) {
		return nil
	}
	result := append([]byte{}, data[:start]...)
	result = append(result, byte(len(scramble)))
	result = append(result, scramble...)
	return append(result, data[start+skip+n:]...)
}

func mysqlScramble(password string, nonce []byte) []byte {
	first := sha256.Sum256([]byte(password))
	second := sha256.Sum256(first[:])
	xor := sha256.Sum256(append(second[:], nonce...))
	for i := range first {
		first[i] ^= xor[i]
	}
	return first[:]
}

func (s *Service) relayMySQL(client, raw net.Conn, route connectorRoute, member string) {
	greeting, ok := readMySQL(raw)
	if !ok || !writeMySQL(client, greeting.seq, greeting.data) {
		return
	}
	nonce := mysqlNonce(greeting.data)
	if len(nonce) == 0 {
		return
	}
	response, ok := readMySQL(client)
	if !ok || len(response.data) < 32 {
		return
	}
	clientTLS := len(response.data) == 32 && binary.LittleEndian.Uint32(response.data)&mysqlSSL != 0
	if clientTLS {
		inner := tls.Server(client, &tls.Config{Certificates: []tls.Certificate{route.run.certificate}, MinVersion: tls.VersionTLS12})
		if inner.HandshakeContext(s.ctx) != nil {
			return
		}
		client = inner
		response, ok = readMySQL(client)
		if !ok {
			return
		}
	}
	user, start := mysqlUser(response.data)
	if user.Name == "" {
		return
	}
	typ, email := s.userIAM(route.project, route.instance, user)
	password := ""
	// The SSL request is inserted on the backend only. Offset tracks the
	// resulting sequence difference until the authentication exchange ends.
	offset := byte(2 - response.seq)
	if typ != builtin {
		token := ""
		if member == "" {
			seq := response.seq + 1
			if !writeMySQL(client, seq, append([]byte{0xfe}, []byte("mysql_clear_password\x00")...)) {
				return
			}
			p, ok := readMySQL(client)
			if !ok {
				return
			}
			token = string(bytes.TrimSuffix(p.data, []byte{0}))
			offset -= 2
		}
		if !s.iamLogin(route, user, typ, member, token) {
			writeMySQL(client, 2-offset, []byte("\xff\x15\x04#28000Cloud SQL IAM authentication failed"))
			return
		}
		password = iamPassword(route.run.adminPassword, email)
		response.data = mysqlReplaceAuth(response.data, start, mysqlScramble(password, nonce))
		if response.data == nil {
			return
		}
	}
	flags := binary.LittleEndian.Uint32(response.data)
	binary.LittleEndian.PutUint32(response.data, flags|mysqlSSL)
	if !writeMySQL(raw, 1, response.data[:32]) {
		return
	}
	backend := tls.Client(raw, route.run.backendTLS)
	if backend.HandshakeContext(s.ctx) != nil || !writeMySQL(backend, 2, response.data) {
		return
	}
	for {
		p, ok := readMySQL(backend)
		if !ok || len(p.data) == 0 {
			return
		}
		switch p.data[0] {
		case 0x00:
			if writeMySQL(client, p.seq-offset, p.data) {
				dbserver.Relay(client, backend)
			}
			return
		case 0xff:
			writeMySQL(client, p.seq-offset, p.data)
			return
		case 0x01:
			if len(p.data) == 2 && p.data[1] == 3 {
				if !writeMySQL(client, p.seq-offset, p.data) {
					return
				}
				continue
			}
			if len(p.data) == 2 && p.data[1] == 4 {
				if password != "" {
					if !writeMySQL(backend, p.seq+1, append([]byte(password), 0)) {
						return
					}
					offset += 2
					continue
				}
				if !clientTLS {
					ok := mysqlFullAuth(client, backend, p, offset, nonce)
					if !ok {
						return
					}
					offset -= 2 // The client exchanged two extra packets for the RSA key.
					continue
				}
			}
		}
		if !writeMySQL(client, p.seq-offset, p.data) {
			return
		}
		answer, ok := readMySQL(client)
		if !ok || !writeMySQL(backend, answer.seq+offset, answer.data) {
			return
		}
	}
}

func mysqlFullAuth(client, backend net.Conn, p mysqlPacket, offset byte, nonce []byte) bool {
	seq := p.seq - offset
	if !writeMySQL(client, seq, p.data) {
		return false
	}
	request, ok := readMySQL(client)
	if !ok {
		return false
	}
	if len(request.data) != 1 || request.data[0] != 2 {
		// A configured RSA key is specific to the peer that supplied it.
		return false
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return false
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return false
	}
	public := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	if !writeMySQL(client, seq+2, append([]byte{0x01}, public...)) {
		return false
	}
	answer, ok := readMySQL(client)
	if !ok {
		return false
	}
	clear, err := rsa.DecryptOAEP(sha1.New(), rand.Reader, key, answer.data, nil)
	if err != nil {
		return false
	}
	for i := range clear {
		clear[i] ^= nonce[i%len(nonce)]
	}
	return writeMySQL(backend, p.seq+1, clear)
}
