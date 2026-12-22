package otlp_test

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/gmaique/prtab/internal/otlp"
	"github.com/gmaique/prtab/internal/otlptest"
)

func TestDecodeBothEncodings(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	req := otlptest.Logs(
		map[string]any{"user.email": "dev@example.com", "model": "from-resource"},
		otlptest.Record{Name: "claude_code.api_request", Time: at, Attrs: map[string]any{
			"model": "from-record", "cost_usd": 0.25, "input_tokens": 1200, "cached": true,
		}},
	)
	binary, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	text, err := protojson.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		contentType string
		body        []byte
	}{
		"protobuf":          {"application/x-protobuf", binary},
		"json":              {"application/json", text},
		"json with charset": {"application/json; charset=utf-8", text},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			events, err := otlp.Decode(tc.contentType, tc.body)
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != 1 {
				t.Fatalf("got %d events, want 1", len(events))
			}
			event := events[0]
			if event.Name != "api_request" {
				t.Errorf("name = %q, want prefix stripped", event.Name)
			}
			if !event.Time.Equal(at) {
				t.Errorf("time = %v, want %v", event.Time, at)
			}
			want := map[string]string{
				"model": "from-record", "user.email": "dev@example.com",
				"cost_usd": "0.25", "input_tokens": "1200", "cached": "true",
			}
			for key, value := range want {
				if event.Attrs[key] != value {
					t.Errorf("attr %s = %q, want %q", key, event.Attrs[key], value)
				}
			}
		})
	}
}

func TestDecodeOTLPJSONFromTheWire(t *testing.T) {
	// Shape an OTLP/JSON exporter produces: camelCase keys, 64-bit integers as strings, hex trace ids.
	body := []byte(`{"resourceLogs":[{"resource":{"attributes":[{"key":"session.id","value":{"stringValue":"s1"}}]},
	 "scopeLogs":[{"scope":{"name":"com.anthropic.claude_code.events"},"logRecords":[
	 {"timeUnixNano":"1796119200000000000","body":{"stringValue":"claude_code.tool_result"},
	  "traceId":"5b8efff798038103d269b633813fc60c","spanId":"eee19b7ec3c1b174",
	  "attributes":[{"key":"success","value":{"stringValue":"true"}},{"key":"duration_ms","value":{"intValue":"42"}}],
	  "someFutureField":1}]}]}]}`)
	events, err := otlp.Decode("application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Name != "tool_result" || events[0].Attrs["duration_ms"] != "42" || events[0].Attrs["session.id"] != "s1" {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestDecodeTimestampFallback(t *testing.T) {
	req := otlptest.Logs(nil, otlptest.Record{Name: "api_request", Attrs: map[string]any{"event.timestamp": "2026-12-01T10:00:00.5Z"}})
	body, _ := proto.Marshal(req)
	events, err := otlp.Decode("application/x-protobuf", body)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 1, 10, 0, 0, 500_000_000, time.UTC); !events[0].Time.Equal(want) {
		t.Errorf("time = %v, want %v", events[0].Time, want)
	}
}

func TestDecodeRejects(t *testing.T) {
	if _, err := otlp.Decode("text/plain", []byte("x")); !errors.Is(err, otlp.ErrUnsupportedMediaType) {
		t.Errorf("text/plain: err = %v, want ErrUnsupportedMediaType", err)
	}
	if _, err := otlp.Decode("application/json", []byte("{not json")); err == nil {
		t.Error("malformed json: want error")
	}
	if _, err := otlp.Decode("application/x-protobuf", []byte{0xff, 0xff, 0xff}); err == nil {
		t.Error("malformed protobuf: want error")
	}
}
