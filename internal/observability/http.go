package observability

import (
	"fmt"
	"io"
	"net"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TraceIDHeader is returned on every response so clients can quote it when
// reporting a problem; add it to CORS_EXPOSE_HEADERS for browsers to read it.
const TraceIDHeader = "X-Trace-Id"

const ginUserKey = "observability.user_id"

type HTTPConfig struct {
	// LogWriter receives one access-log line per request. Nil disables it.
	LogWriter io.Writer
	// SlowThreshold marks requests at or above it as slow (WARN log, counter
	// http.server.slow_requests). Zero disables slow-request detection.
	SlowThreshold time.Duration
	// LongPoll reports whether a request is a long-poll, held open on
	// purpose until something changes. Like WebSocket upgrades, long-polls
	// are kept out of the latency histogram and never flagged as slow. Nil
	// means no request is a long-poll.
	LongPoll func(c *gin.Context) bool
}

type httpInstruments struct {
	count        metric.Int64Counter
	duration     metric.Float64Histogram
	active       metric.Int64UpDownCounter
	requestSize  metric.Int64Histogram
	responseSize metric.Int64Histogram
	slow         metric.Int64Counter
	panics       metric.Int64Counter
}

func newHTTPInstruments() (*httpInstruments, error) {
	m := meter()
	var (
		ins httpInstruments
		err error
	)
	if ins.count, err = m.Int64Counter("http.server.request.count",
		metric.WithUnit("{request}"),
		metric.WithDescription("Completed HTTP requests, including WebSocket upgrades.")); err != nil {
		return nil, err
	}
	if ins.duration, err = m.Float64Histogram("http.server.request.duration",
		metric.WithUnit("s"),
		metric.WithDescription("HTTP request latency. WebSocket upgrades (see realtime.session.duration) and long-polls are excluded."),
		metric.WithExplicitBucketBoundaries(latencyBuckets...)); err != nil {
		return nil, err
	}
	if ins.active, err = m.Int64UpDownCounter("http.server.active_requests",
		metric.WithUnit("{request}"),
		metric.WithDescription("HTTP requests currently being served.")); err != nil {
		return nil, err
	}
	if ins.requestSize, err = m.Int64Histogram("http.server.request.body.size",
		metric.WithUnit("By"),
		metric.WithDescription("Declared size of HTTP request bodies."),
		metric.WithExplicitBucketBoundaries(sizeBuckets...)); err != nil {
		return nil, err
	}
	if ins.responseSize, err = m.Int64Histogram("http.server.response.body.size",
		metric.WithUnit("By"),
		metric.WithDescription("Size of HTTP response bodies."),
		metric.WithExplicitBucketBoundaries(sizeBuckets...)); err != nil {
		return nil, err
	}
	if ins.slow, err = m.Int64Counter("http.server.slow_requests",
		metric.WithUnit("{request}"),
		metric.WithDescription("HTTP requests at or above the slow-request threshold.")); err != nil {
		return nil, err
	}
	if ins.panics, err = m.Int64Counter("http.server.panics",
		metric.WithUnit("{panic}"),
		metric.WithDescription("Panics recovered while serving HTTP requests.")); err != nil {
		return nil, err
	}
	return &ins, nil
}

var httpMetrics *httpInstruments

// GinMiddleware traces every request, records RED metrics (rate, errors,
// duration) plus payload sizes and in-flight requests, and writes one access
// log line carrying the trace id. Register it before GinRecovery.
func GinMiddleware(cfg HTTPConfig) (gin.HandlerFunc, error) {
	ins, err := newHTTPInstruments()
	if err != nil {
		return nil, err
	}
	httpMetrics = ins
	t := tracer()
	propagator := otel.GetTextMapPropagator()

	return func(c *gin.Context) {
		start := time.Now()
		req := c.Request
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		method := normalizeMethod(req.Method)
		websocket := isWebSocketUpgrade(c)
		longPoll := cfg.LongPoll != nil && cfg.LongPoll(c)

		ctx := propagator.Extract(req.Context(), propagation.HeaderCarrier(req.Header))
		ctx, span := t.Start(ctx, method+" "+route,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(requestSpanAttributes(c, method, route, websocket, longPoll)...),
		)
		defer span.End()
		c.Request = req.WithContext(ctx)
		if traceID := TraceID(ctx); traceID != "" {
			c.Header(TraceIDHeader, traceID)
		}

		routeAttrs := metric.WithAttributes(
			attribute.String("http.request.method", method),
			attribute.String("http.route", route),
		)
		ins.active.Add(ctx, 1, routeAttrs)
		defer ins.active.Add(ctx, -1, routeAttrs)

		c.Next()

		elapsed := time.Since(start)
		status := c.Writer.Status()
		if websocket && status == 200 && len(c.Errors) == 0 {
			// The connection was hijacked; gorilla wrote 101 directly.
			status = 101
		}
		responseSize := c.Writer.Size()
		if responseSize < 0 {
			responseSize = 0
		}
		held := websocket || longPoll
		slow := !held && cfg.SlowThreshold > 0 && elapsed >= cfg.SlowThreshold

		span.SetAttributes(
			attribute.Int("http.response.status_code", status),
			attribute.Int("http.response.body.size", responseSize),
		)
		if slow {
			span.SetAttributes(attribute.Bool("http.slow_request", true))
		}
		for _, ginErr := range c.Errors {
			span.RecordError(ginErr.Err)
		}
		if status >= 500 {
			span.SetAttributes(attribute.String("error.type", strconv.Itoa(status)))
			span.SetStatus(codes.Error, httpErrorDescription(c, status))
		}

		labels := []attribute.KeyValue{
			attribute.String("http.request.method", method),
			attribute.String("http.route", route),
			attribute.Int("http.response.status_code", status),
		}
		if status >= 500 {
			labels = append(labels, attribute.String("error.type", strconv.Itoa(status)))
		}
		attrs := metric.WithAttributes(labels...)
		ins.count.Add(ctx, 1, attrs)
		if !held {
			ins.duration.Record(ctx, elapsed.Seconds(), attrs)
			ins.responseSize.Record(ctx, int64(responseSize), attrs)
			if req.ContentLength >= 0 {
				ins.requestSize.Record(ctx, req.ContentLength, attrs)
			}
		}
		if slow {
			ins.slow.Add(ctx, 1, attrs)
		}

		if cfg.LogWriter != nil {
			writeAccessLog(cfg.LogWriter, c, accessEntry{
				method:       method,
				route:        route,
				status:       status,
				elapsed:      elapsed,
				responseSize: responseSize,
				slow:         slow,
				websocket:    websocket,
				longPoll:     longPoll,
				traceID:      TraceID(ctx),
				spanID:       spanIDOf(ctx),
			})
		}
	}, nil
}

// GinRecovery replaces gin.Recovery: it still logs the stack and answers 500,
// and additionally records the panic on the request span and as a metric.
func GinRecovery(logWriter io.Writer) gin.HandlerFunc {
	return gin.CustomRecoveryWithWriter(logWriter, func(c *gin.Context, recovered any) {
		ctx := c.Request.Context()
		span := trace.SpanFromContext(ctx)
		span.AddEvent("exception", trace.WithAttributes(
			attribute.String("exception.type", "panic"),
			attribute.String("exception.message", fmt.Sprint(recovered)),
			attribute.String("exception.stacktrace", string(debug.Stack())),
		))
		span.SetStatus(codes.Error, "panic recovered")
		if httpMetrics != nil {
			route := c.FullPath()
			if route == "" {
				route = "unmatched"
			}
			httpMetrics.panics.Add(ctx, 1, metric.WithAttributes(attribute.String("http.route", route)))
		}
		c.AbortWithStatus(500)
	})
}

// SetGinUser records the authenticated user on the request span and access
// log. Call it from authentication middleware once the token is validated.
func SetGinUser(c *gin.Context, userID uint) {
	c.Set(ginUserKey, userID)
	SetUser(c.Request.Context(), userID)
}

func requestSpanAttributes(c *gin.Context, method, route string, websocket, longPoll bool) []attribute.KeyValue {
	req := c.Request
	scheme := "http"
	if req.TLS != nil {
		scheme = "https"
	}
	attrs := []attribute.KeyValue{
		attribute.String("http.request.method", method),
		attribute.String("http.route", route),
		attribute.String("url.path", req.URL.Path),
		attribute.String("url.scheme", scheme),
		attribute.String("client.address", c.ClientIP()),
		attribute.String("network.protocol.version", fmt.Sprintf("%d.%d", req.ProtoMajor, req.ProtoMinor)),
	}
	if host, port, err := net.SplitHostPort(req.Host); err == nil {
		attrs = append(attrs, attribute.String("server.address", host))
		if p, err := strconv.Atoi(port); err == nil {
			attrs = append(attrs, attribute.Int("server.port", p))
		}
	} else if req.Host != "" {
		attrs = append(attrs, attribute.String("server.address", req.Host))
	}
	if ua := req.UserAgent(); ua != "" {
		attrs = append(attrs, attribute.String("user_agent.original", ua))
	}
	if req.ContentLength >= 0 {
		attrs = append(attrs, attribute.Int64("http.request.body.size", req.ContentLength))
	}
	if websocket {
		attrs = append(attrs, attribute.Bool("http.websocket_upgrade", true))
	}
	if longPoll {
		attrs = append(attrs, attribute.Bool("http.long_poll", true))
	}
	return attrs
}

func httpErrorDescription(c *gin.Context, status int) string {
	if len(c.Errors) > 0 {
		return c.Errors.Last().Error()
	}
	return "HTTP " + strconv.Itoa(status)
}

func isWebSocketUpgrade(c *gin.Context) bool {
	return strings.EqualFold(c.GetHeader("Upgrade"), "websocket")
}

// normalizeMethod keeps metric cardinality bounded against arbitrary methods.
func normalizeMethod(method string) string {
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "CONNECT", "TRACE":
		return method
	}
	return "_OTHER"
}

type accessEntry struct {
	method       string
	route        string
	status       int
	elapsed      time.Duration
	responseSize int
	slow         bool
	websocket    bool
	longPoll     bool
	traceID      string
	spanID       string
}

func writeAccessLog(w io.Writer, c *gin.Context, e accessEntry) {
	level := "INFO"
	switch {
	case e.status >= 500:
		level = "ERROR"
	case e.slow || e.status >= 400:
		level = "WARN"
	}

	var b strings.Builder
	b.Grow(256)
	fmt.Fprintf(&b, "%s | %-5s | ACCESS method=%s route=%q path=%q status=%d latency_ms=%.3f req_bytes=%d resp_bytes=%d client_ip=%s",
		time.Now().Format(time.RFC3339), level,
		e.method, e.route, c.Request.URL.Path, e.status,
		float64(e.elapsed.Microseconds())/1000,
		max(c.Request.ContentLength, 0), e.responseSize, c.ClientIP(),
	)
	if userID, ok := c.Get(ginUserKey); ok {
		fmt.Fprintf(&b, " user_id=%v", userID)
	}
	if e.websocket {
		b.WriteString(" websocket=true")
	}
	if e.longPoll {
		b.WriteString(" long_poll=true")
	}
	if e.slow {
		b.WriteString(" slow=true")
	}
	if e.traceID != "" {
		fmt.Fprintf(&b, " trace_id=%s span_id=%s", e.traceID, e.spanID)
	}
	if len(c.Errors) > 0 {
		fmt.Fprintf(&b, " errors=%q", strings.Join(c.Errors.Errors(), "; "))
	}
	b.WriteByte('\n')
	_, _ = io.WriteString(w, b.String())
}
