package observability

import (
	"context"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// latencyBuckets (seconds) replaces the SDK default boundaries
// (0, 5, 10, 25 ... 10000), which are meant for milliseconds and would put
// nearly every request in the first bucket, making p95/p99 unreadable.
var latencyBuckets = []float64{
	0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25,
	0.5, 0.75, 1, 2.5, 5, 7.5, 10,
}

// sessionBuckets (seconds) covers long-lived WebSocket sessions and calls.
var sessionBuckets = []float64{
	1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600, 7200, 14400, 28800,
}

// sizeBuckets (bytes) covers JSON request/response payloads.
var sizeBuckets = []float64{
	0, 128, 512, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304,
}

// rowBuckets covers rows returned/affected by one database statement.
var rowBuckets = []float64{0, 1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 5000}

func meter() metric.Meter {
	return otel.Meter(ServiceName)
}

func tracer() trace.Tracer {
	return otel.Tracer(ServiceName)
}

// SetUser tags the active span with the authenticated user so traces can be
// searched per user. It is a no-op when ctx carries no recording span.
func SetUser(ctx context.Context, userID uint) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	span.SetAttributes(attribute.String("enduser.id", strconv.FormatUint(uint64(userID), 10)))
}

// TraceID returns the hex trace id carried by ctx, or "" when there is none.
func TraceID(ctx context.Context) string {
	spanContext := trace.SpanContextFromContext(ctx)
	if !spanContext.HasTraceID() {
		return ""
	}
	return spanContext.TraceID().String()
}

func spanIDOf(ctx context.Context) string {
	spanContext := trace.SpanContextFromContext(ctx)
	if !spanContext.HasSpanID() {
		return ""
	}
	return spanContext.SpanID().String()
}

// compactSQL collapses whitespace and truncates long statements so they fit
// comfortably in span attributes and single-line logs.
func compactSQL(sql string, limit int) string {
	sql = strings.Join(strings.Fields(sql), " ")
	if limit > 0 && len(sql) > limit {
		return sql[:limit] + "…"
	}
	return sql
}
