// Package otlptest builds OTLP log export requests for tests and the demo.
package otlptest

import (
	"fmt"
	"sort"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// Record describes one log record. Name becomes the event.name attribute.
type Record struct {
	Name  string
	Time  time.Time
	Attrs map[string]any
}

// Logs builds an export request with one resource holding the given records.
func Logs(resource map[string]any, records ...Record) *collogs.ExportLogsServiceRequest {
	logRecords := make([]*logspb.LogRecord, 0, len(records))
	for _, record := range records {
		attrs := map[string]any{"event.name": record.Name}
		for key, value := range record.Attrs {
			attrs[key] = value
		}
		logRecord := &logspb.LogRecord{Attributes: keyValues(attrs)}
		if !record.Time.IsZero() {
			logRecord.TimeUnixNano = uint64(record.Time.UnixNano())
		}
		logRecords = append(logRecords, logRecord)
	}
	return &collogs.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource:  &resourcepb.Resource{Attributes: keyValues(resource)},
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: logRecords}},
	}}}
}

func keyValues(attrs map[string]any) []*commonpb.KeyValue {
	keys := make([]string, 0, len(attrs))
	for key := range attrs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]*commonpb.KeyValue, 0, len(keys))
	for _, key := range keys {
		out = append(out, &commonpb.KeyValue{Key: key, Value: anyValue(attrs[key])})
	}
	return out
}

func anyValue(value any) *commonpb.AnyValue {
	switch typed := value.(type) {
	case string:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: typed}}
	case int:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(typed)}}
	case int64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: typed}}
	case float64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: typed}}
	case bool:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: typed}}
	}
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fmt.Sprint(value)}}
}
