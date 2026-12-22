// Package otlp decodes OTLP/HTTP log export requests into flat events.
package otlp

import (
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"strconv"
	"strings"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// ErrUnsupportedMediaType is returned for anything other than OTLP protobuf or JSON.
var ErrUnsupportedMediaType = errors.New("unsupported content type")

const eventPrefix = "claude_code."

// Event is one log record with resource and record attributes merged.
// Record attributes win over resource attributes on key collision.
type Event struct {
	Name  string
	Time  time.Time
	Attrs map[string]string
}

// IsProtobuf reports whether the content type is OTLP binary protobuf.
func IsProtobuf(contentType string) bool {
	media, _, _ := mime.ParseMediaType(contentType)
	return media == "application/x-protobuf" || media == "application/protobuf"
}

// Decode parses an ExportLogsServiceRequest in protobuf or JSON encoding.
func Decode(contentType string, body []byte) ([]Event, error) {
	var req collogs.ExportLogsServiceRequest
	media, _, _ := mime.ParseMediaType(contentType)
	switch {
	case IsProtobuf(contentType):
		if err := proto.Unmarshal(body, &req); err != nil {
			return nil, fmt.Errorf("decode protobuf: %w", err)
		}
	case media == "application/json":
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &req); err != nil {
			return nil, fmt.Errorf("decode json: %w", err)
		}
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedMediaType, contentType)
	}

	return FromRequest(&req), nil
}

// FromRequest flattens a decoded export request into events.
func FromRequest(req *collogs.ExportLogsServiceRequest) []Event {
	var events []Event
	for _, resourceLogs := range req.GetResourceLogs() {
		resourceAttrs := flatten(resourceLogs.GetResource().GetAttributes())
		for _, scopeLogs := range resourceLogs.GetScopeLogs() {
			for _, record := range scopeLogs.GetLogRecords() {
				events = append(events, toEvent(resourceAttrs, record))
			}
		}
	}
	return events
}

func toEvent(resourceAttrs map[string]string, record *logspb.LogRecord) Event {
	attrs := make(map[string]string, len(resourceAttrs)+len(record.GetAttributes()))
	for key, value := range resourceAttrs {
		attrs[key] = value
	}
	for key, value := range flatten(record.GetAttributes()) {
		attrs[key] = value
	}
	return Event{Name: eventName(record, attrs), Time: eventTime(record, attrs), Attrs: attrs}
}

// eventName normalizes "claude_code.api_request" and "api_request" to "api_request".
// Exporters have carried the name in the attribute, the EventName field, or the body.
func eventName(record *logspb.LogRecord, attrs map[string]string) string {
	candidates := []string{attrs["event.name"], record.GetEventName(), record.GetBody().GetStringValue()}
	for _, candidate := range candidates {
		if candidate != "" {
			return strings.TrimPrefix(candidate, eventPrefix)
		}
	}
	return ""
}

func eventTime(record *logspb.LogRecord, attrs map[string]string) time.Time {
	if nanos := record.GetTimeUnixNano(); nanos != 0 {
		return time.Unix(0, int64(nanos)).UTC()
	}
	if parsed, err := time.Parse(time.RFC3339Nano, attrs["event.timestamp"]); err == nil {
		return parsed.UTC()
	}
	if nanos := record.GetObservedTimeUnixNano(); nanos != 0 {
		return time.Unix(0, int64(nanos)).UTC()
	}
	return time.Time{}
}

func flatten(attributes []*commonpb.KeyValue) map[string]string {
	out := make(map[string]string, len(attributes))
	for _, attribute := range attributes {
		out[attribute.GetKey()] = valueString(attribute.GetValue())
	}
	return out
}

func valueString(value *commonpb.AnyValue) string {
	switch typed := value.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return typed.StringValue
	case *commonpb.AnyValue_IntValue:
		return strconv.FormatInt(typed.IntValue, 10)
	case *commonpb.AnyValue_DoubleValue:
		return strconv.FormatFloat(typed.DoubleValue, 'f', -1, 64)
	case *commonpb.AnyValue_BoolValue:
		return strconv.FormatBool(typed.BoolValue)
	case *commonpb.AnyValue_BytesValue:
		return hex.EncodeToString(typed.BytesValue)
	case *commonpb.AnyValue_ArrayValue:
		parts := make([]string, 0, len(typed.ArrayValue.GetValues()))
		for _, element := range typed.ArrayValue.GetValues() {
			parts = append(parts, valueString(element))
		}
		return strings.Join(parts, ",")
	default:
		return ""
	}
}
