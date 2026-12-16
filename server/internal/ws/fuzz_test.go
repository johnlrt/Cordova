package ws

import (
	"testing"

	contracts "github.com/johnlrt/deliciouscow/contracts/generated/go"
)

func FuzzDecodeEnvelopeStrict(f *testing.F) {
	seeds := []string{
		`{"v":1,"type":"hello","message_id":"11111111-1111-4111-8111-111111111111","request_id":null,"session_id":null,"seq":1,"sent_at":"2026-12-15T00:00:00Z","payload":{},"error":null}`,
		`{"v":1,"type":"inference.delta","message_id":"m1","seq":2,"sent_at":"2026-12-15T00:00:00Z","payload":{"attempt_id":"a1","lease_id":"l1","chunk_index":0,"text":"hi"}}`,
		`{"v":1,"type":"hello","seq":1,"seq":2}`,
		`{"v":1,"type":"hello","extra_unknown":true}`,
		`{bad`,
		``,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var env Envelope
		if err := contracts.DecodeStrictJSON(data, MaxFrameBytes, &env); err == nil {
			var payload map[string]any
			_ = contracts.DecodeStrictJSON(env.Payload, MaxFrameBytes, &payload)
		}
	})
}
