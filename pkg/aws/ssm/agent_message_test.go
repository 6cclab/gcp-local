package ssm

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/google/uuid"
)

func TestAgentMessagePluginFixture(t *testing.T) {
	// Serialized by the plugin at 6430675 using the ClientMessage in
	// src/message/messageparser_test.go, TestSerializeAndDeserializeClientMessage.
	fixture, err := hex.DecodeString("00000074696e7075745f73747265616d5f64617461202020202020202020202020202020000000010000015e0baa788400000000000000010000000000000002a508b5f073f31b16dd01e56bff48483e239f59ed55e737c77147cf55ad0c1b030b6d7ee748a7426952f9b852d5a935e500000000000000077061796c6f6164")
	if err != nil {
		t.Fatal(err)
	}
	message, err := decodeAgentMessage(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if message.messageType != "input_stream_data" || message.sequence != 1 || message.flags != 2 ||
		message.created != 1503434274948 || message.id != uuid.MustParse("dd01e56b-ff48-483e-a508-b5f073f31b16") ||
		message.payloadType != 0 || string(message.body) != "payload" {
		t.Fatalf("decoded unexpected message: %+v", message)
	}
	if got := message.encode(); !bytes.Equal(got, fixture) {
		t.Fatalf("encoded %x, want %x", got, fixture)
	}
	fixture[len(fixture)-1] ^= 1
	if _, err := decodeAgentMessage(fixture); err == nil {
		t.Fatal("accepted a corrupt payload")
	}
	if _, err := decodeAgentMessage(fixture[:119]); err == nil {
		t.Fatal("accepted a truncated header")
	}
}
