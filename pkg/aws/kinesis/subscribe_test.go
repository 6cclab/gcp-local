package kinesis

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
)

func TestEventFrame(t *testing.T) {
	want, err := hex.DecodeString("0000001800000006dcd1a61f0178070001797b7d11e21dff")
	if err != nil {
		t.Fatal(err)
	}
	frame := eventFrame([][2]string{{"x", "y"}}, []byte("{}"))
	if !bytes.Equal(frame, want) {
		t.Fatalf("frame = %x, want %x", frame, want)
	}
	decoder := eventstream.NewDecoder()
	msg, err := decoder.Decode(bytes.NewReader(frame), nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(msg.Payload) != "{}" || msg.Headers.Get("x") != eventstream.StringValue("y") {
		t.Fatalf("decoded %v", msg)
	}
	for _, i := range []int{8, len(frame) - 1} {
		corrupted := bytes.Clone(frame)
		corrupted[i] ^= 1
		if _, err := decoder.Decode(bytes.NewReader(corrupted), nil); err == nil {
			t.Fatalf("accepted corrupted CRC at byte %d", i)
		}
	}
}
