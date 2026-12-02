package observability

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// knownFrameTypes bounds the realtime.frame.type label: frame types come from
// clients, so anything unexpected is reported as "unknown".
var knownFrameTypes = map[string]struct{}{
	"auth": {}, "conversation.join": {}, "conversation.history": {}, "conversation.leave": {},
	"message.send": {}, "message.edit": {}, "message.delete": {},
	"receipt.delivered": {}, "receipt.read": {},
	"call.invite": {}, "call.ringing": {}, "call.accept": {}, "call.reject": {},
	"call.offer": {}, "call.answer": {}, "call.ice_candidate": {}, "call.media_state": {},
	"call.end": {}, "call.join": {}, "call.leave": {},
}

func normalizeFrameType(frameType string) string {
	if _, ok := knownFrameTypes[frameType]; ok {
		return frameType
	}
	return "unknown"
}

type realtimeInstruments struct {
	sessionsActive  metric.Int64UpDownCounter
	sessionDuration metric.Float64Histogram
	frameDuration   metric.Float64Histogram
	frameCount      metric.Int64Counter
	delivered       metric.Int64Counter
	dropped         metric.Int64Counter
	callDuration    metric.Float64Histogram
	callCount       metric.Int64Counter
}

var (
	realtimeOnce sync.Once
	realtimeIns  realtimeInstruments
)

func realtimeMetrics() *realtimeInstruments {
	realtimeOnce.Do(func() {
		m := meter()
		// Instrument errors go to otel's error handler; a failed instrument is
		// a no-op, so realtime traffic is never blocked by telemetry.
		realtimeIns.sessionsActive, _ = m.Int64UpDownCounter("realtime.sessions.active",
			metric.WithUnit("{session}"),
			metric.WithDescription("Authenticated WebSocket sessions currently open."))
		realtimeIns.sessionDuration, _ = m.Float64Histogram("realtime.session.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Lifetime of authenticated WebSocket sessions."),
			metric.WithExplicitBucketBoundaries(sessionBuckets...))
		realtimeIns.frameDuration, _ = m.Float64Histogram("realtime.frame.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Server processing time of one inbound WebSocket frame."),
			metric.WithExplicitBucketBoundaries(latencyBuckets...))
		realtimeIns.frameCount, _ = m.Int64Counter("realtime.frame.count",
			metric.WithUnit("{frame}"),
			metric.WithDescription("Inbound WebSocket frames by type and outcome (ok, error)."))
		realtimeIns.delivered, _ = m.Int64Counter("realtime.events.delivered",
			metric.WithUnit("{event}"),
			metric.WithDescription("Outbound events queued to client sockets, by hub operation."))
		realtimeIns.dropped, _ = m.Int64Counter("realtime.events.dropped",
			metric.WithUnit("{event}"),
			metric.WithDescription("Outbound events dropped because a client send buffer was full (the socket is closed)."))
		realtimeIns.callDuration, _ = m.Float64Histogram("realtime.call.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Lifetime of WebRTC calls from invite to end, by kind and end reason."),
			metric.WithExplicitBucketBoundaries(sessionBuckets...))
		realtimeIns.callCount, _ = m.Int64Counter("realtime.call.count",
			metric.WithUnit("{call}"),
			metric.WithDescription("Finished WebRTC calls by kind, whether answered, and end reason."))
	})
	return &realtimeIns
}

// StartRealtimeSession records an authenticated WebSocket session. Call the
// returned function when the socket closes.
func StartRealtimeSession(ctx context.Context) func() {
	ins := realtimeMetrics()
	start := time.Now()
	ins.sessionsActive.Add(ctx, 1)
	return func() {
		ins.sessionsActive.Add(ctx, -1)
		ins.sessionDuration.Record(ctx, time.Since(start).Seconds())
	}
}

// StartRealtimeFrame opens a span for one inbound WebSocket frame. Each frame
// gets its own trace (a socket lives for hours) linked to the session's
// upgrade span. Call the returned function with the handling error, if any.
func StartRealtimeFrame(sessionCtx context.Context, frameType string, userID uint) (context.Context, func(error)) {
	ins := realtimeMetrics()
	frameType = normalizeFrameType(frameType)
	opts := []trace.SpanStartOption{
		trace.WithNewRoot(),
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String("realtime.frame.type", frameType),
			attribute.String("enduser.id", strconv.FormatUint(uint64(userID), 10)),
		),
	}
	if sessionSpan := trace.SpanContextFromContext(sessionCtx); sessionSpan.IsValid() {
		opts = append(opts, trace.WithLinks(trace.Link{SpanContext: sessionSpan}))
	}
	ctx, span := tracer().Start(context.Background(), "ws "+frameType, opts...)
	start := time.Now()

	return ctx, func(err error) {
		outcome := "ok"
		if err != nil {
			outcome = "error"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.String("realtime.frame.outcome", outcome))
		span.End()
		attrs := metric.WithAttributes(
			attribute.String("realtime.frame.type", frameType),
			attribute.String("realtime.frame.outcome", outcome),
		)
		ins.frameCount.Add(ctx, 1, attrs)
		ins.frameDuration.Record(ctx, time.Since(start).Seconds(), attrs)
	}
}

// RecordRealtimeDelivery counts events queued and dropped by one hub
// operation (send, broadcast, broadcast_users, send_user).
func RecordRealtimeDelivery(operation string, delivered, dropped int) {
	if delivered == 0 && dropped == 0 {
		return
	}
	ins := realtimeMetrics()
	attrs := metric.WithAttributes(attribute.String("realtime.operation", operation))
	ctx := context.Background()
	if delivered > 0 {
		ins.delivered.Add(ctx, int64(delivered), attrs)
	}
	if dropped > 0 {
		ins.dropped.Add(ctx, int64(dropped), attrs)
	}
}

// RecordCallEnded records a finished call. kind is "direct" or "group";
// reason is a fixed vocabulary such as "ended", "disconnected", "ring_timeout".
func RecordCallEnded(kind, reason string, answered bool, startedAt time.Time) {
	ins := realtimeMetrics()
	attrs := metric.WithAttributes(
		attribute.String("realtime.call.kind", kind),
		attribute.String("realtime.call.end_reason", reason),
		attribute.Bool("realtime.call.answered", answered),
	)
	ctx := context.Background()
	ins.callCount.Add(ctx, 1, attrs)
	if !startedAt.IsZero() {
		ins.callDuration.Record(ctx, time.Since(startedAt).Seconds(), attrs)
	}
}

// RealtimeStats is a point-in-time snapshot of in-memory realtime state.
type RealtimeStats struct {
	Connections      int
	OnlineUsers      int
	Rooms            int
	DirectCalls      int
	GroupCalls       int
	GroupCallMembers int
}

// RegisterRealtimeGauges exports snapshot() as gauges on every metric
// collection. The returned function unregisters it.
func RegisterRealtimeGauges(snapshot func() RealtimeStats) (func() error, error) {
	m := meter()
	connections, err1 := m.Int64ObservableGauge("realtime.connections",
		metric.WithUnit("{connection}"), metric.WithDescription("Open WebSocket connections on this instance."))
	users, err2 := m.Int64ObservableGauge("realtime.users.online",
		metric.WithUnit("{user}"), metric.WithDescription("Distinct users with at least one open socket on this instance."))
	rooms, err3 := m.Int64ObservableGauge("realtime.rooms",
		metric.WithUnit("{room}"), metric.WithDescription("Conversation rooms with at least one joined socket."))
	calls, err4 := m.Int64ObservableGauge("realtime.calls.active",
		metric.WithUnit("{call}"), metric.WithDescription("Calls currently tracked, by kind (direct, group)."))
	members, err5 := m.Int64ObservableGauge("realtime.group_call.participants",
		metric.WithUnit("{participant}"), metric.WithDescription("Participants across all active group calls."))
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return nil, err
	}

	registration, err := m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		stats := snapshot()
		o.ObserveInt64(connections, int64(stats.Connections))
		o.ObserveInt64(users, int64(stats.OnlineUsers))
		o.ObserveInt64(rooms, int64(stats.Rooms))
		o.ObserveInt64(calls, int64(stats.DirectCalls), metric.WithAttributes(attribute.String("realtime.call.kind", "direct")))
		o.ObserveInt64(calls, int64(stats.GroupCalls), metric.WithAttributes(attribute.String("realtime.call.kind", "group")))
		o.ObserveInt64(members, int64(stats.GroupCallMembers))
		return nil
	}, connections, users, rooms, calls, members)
	if err != nil {
		return nil, err
	}
	return registration.Unregister, nil
}
