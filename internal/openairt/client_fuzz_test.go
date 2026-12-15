package openairt

import (
	"bytes"
	"encoding/json"
	"testing"
)

func FuzzLiveEvents(f *testing.F) {
	for _, raw := range []string{
		`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"job_status","arguments":"{}"}}}`,
		`{"type":"response.event","event":{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":2,"output_tokens":1}}}}`,
		`{"type":"session.input_audio.append","audio":"AQI="}`,
		`{"type":"session.output_audio.delta","delta":"AwQ="}`,
		`{"type":"session.input_transcript.delta","event_id":"evt_1","delta":"hello"}`,
		`{"type":"session.output_transcript.delta","delta":42}`,
		`{"type":"session.closed","reason":"expired","usage":{"seconds":1.5}}`,
		`{"type":"error","error":{"code":"invalid_parameter","client_event_id":"evt_1"}}`,
		`{}`,
		`null`,
		``,
	} {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 16<<10 {
			data = data[:16<<10]
		}
		ev, err := decode(data)
		var header struct{ Type string }
		valid := json.Unmarshal(data, &header) == nil && header.Type != ""
		if !valid && err == nil {
			t.Fatal("accepted invalid or missing event type")
		}
		audio := header.Type == "session.input_audio.append" || header.Type == "session.output_audio.delta"
		if valid && audio && err != nil {
			t.Fatal("reflected audio caused a protocol error")
		}
		if err != nil || audio {
			if ev.Raw != nil || ev.Type != "" || ev.Delta != "" || ev.Event != (ResponseEvent{}) {
				t.Fatal("discarded event exposed content")
			}
			return
		}
		if header.Type != ev.Type || !bytes.Equal(data, ev.Raw) {
			t.Fatal("changed the provider event or its type")
		}
	})
}
