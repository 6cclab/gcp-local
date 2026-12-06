package ssm

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"

	"github.com/google/uuid"
)

// Session Manager ClientMessage framing uses network byte order with the
// two 64-bit words of the UUID on the wire in least-significant-word order.
const (
	agentHeader              = 116
	agentPayload             = agentHeader + 4
	payloadData              = 1
	payloadSize              = 3
	payloadHandshakeRequest  = 5
	payloadHandshakeResponse = 6
	payloadHandshakeComplete = 7
	payloadFlag              = 10
)

type agentMessage struct {
	messageType              string
	created, sequence, flags uint64
	id                       uuid.UUID
	payloadType              uint32
	body                     []byte
}

func (m agentMessage) encode() []byte {
	b := make([]byte, agentPayload+len(m.body))
	binary.BigEndian.PutUint32(b, agentHeader)
	for i := 4; i < 36; i++ {
		b[i] = ' '
	}
	copy(b[4:36], m.messageType)
	binary.BigEndian.PutUint32(b[36:], 1)
	binary.BigEndian.PutUint64(b[40:], m.created)
	binary.BigEndian.PutUint64(b[48:], m.sequence)
	binary.BigEndian.PutUint64(b[56:], m.flags)
	copy(b[64:72], m.id[8:])
	copy(b[72:80], m.id[:8])
	digest := sha256.Sum256(m.body)
	copy(b[80:112], digest[:])
	binary.BigEndian.PutUint32(b[112:], m.payloadType)
	binary.BigEndian.PutUint32(b[116:], uint32(len(m.body)))
	copy(b[agentPayload:], m.body)
	return b
}

func decodeAgentMessage(b []byte) (agentMessage, error) {
	if len(b) < agentPayload || binary.BigEndian.Uint32(b) != agentHeader ||
		binary.BigEndian.Uint32(b[36:]) != 1 || int(binary.BigEndian.Uint32(b[116:])) != len(b)-agentPayload {
		return agentMessage{}, errors.New("invalid Session Manager message header")
	}
	body := b[agentPayload:]
	digest := sha256.Sum256(body)
	if !bytes.Equal(digest[:], b[80:112]) {
		return agentMessage{}, errors.New("invalid Session Manager payload checksum")
	}
	m := agentMessage{messageType: strings.Trim(string(b[4:36]), " \x00"), created: binary.BigEndian.Uint64(b[40:]),
		sequence: binary.BigEndian.Uint64(b[48:]), flags: binary.BigEndian.Uint64(b[56:]),
		payloadType: binary.BigEndian.Uint32(b[112:]), body: body}
	copy(m.id[:8], b[72:80])
	copy(m.id[8:], b[64:72])
	return m, nil
}

type acknowledgement struct {
	Type       string `json:"AcknowledgedMessageType"`
	ID         string `json:"AcknowledgedMessageId"`
	Sequence   uint64 `json:"AcknowledgedMessageSequenceNumber"`
	Sequential bool   `json:"IsSequentialMessage"`
}
