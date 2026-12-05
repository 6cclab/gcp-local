package kinesis

// EventFrame encodes one message of an application/vnd.amazon.eventstream
// body. Other services that stream events (Lambda's InvokeWithResponseStream)
// use the same framing.
func EventFrame(headers [][2]string, payload []byte) []byte { return eventFrame(headers, payload) }
