package observability

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

var (
	spans  *tracetest.SpanRecorder
	reader *sdkmetric.ManualReader
)

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	spans = tracetest.NewSpanRecorder()
	reader = sdkmetric.NewManualReader()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	os.Exit(m.Run())
}

func collect(t *testing.T) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	out := make(map[string]metricdata.Metrics)
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			out[m.Name] = m
		}
	}
	return out
}

func findSpan(t *testing.T, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	ended := spans.Ended()
	for i := len(ended) - 1; i >= 0; i-- {
		if ended[i].Name() == name {
			return ended[i]
		}
	}
	t.Fatalf("span %q not found", name)
	return nil
}

func attr(span sdktrace.ReadOnlySpan, key string) (attribute.Value, bool) {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func histogramCountFor(m metricdata.Metrics, route string) uint64 {
	hist, ok := m.Data.(metricdata.Histogram[float64])
	if !ok {
		return 0
	}
	var total uint64
	for _, dp := range hist.DataPoints {
		if v, ok := dp.Attributes.Value("http.route"); ok && v.AsString() == route {
			total += dp.Count
		}
	}
	return total
}

func newRouter(t *testing.T, logs *bytes.Buffer) *gin.Engine {
	t.Helper()
	cfg := HTTPConfig{}
	if logs != nil {
		cfg.LogWriter = logs
	}
	mw, err := GinMiddleware(cfg)
	if err != nil {
		t.Fatalf("GinMiddleware: %v", err)
	}
	router := gin.New()
	router.Use(mw, GinRecovery(&bytes.Buffer{}))
	return router
}

func TestGinMiddlewareTracesRequest(t *testing.T) {
	var logs bytes.Buffer
	router := newRouter(t, &logs)
	router.POST("/items/:id", func(c *gin.Context) {
		SetGinUser(c, 42)
		_ = c.Error(errors.New("repository exploded"))
		c.JSON(http.StatusInternalServerError, gin.H{"message": "internal"})
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/items/7", strings.NewReader(`{"a":1}`)))

	span := findSpan(t, "POST /items/:id")
	if got := rec.Header().Get(TraceIDHeader); got != span.SpanContext().TraceID().String() {
		t.Fatalf("trace header = %q, want span trace id", got)
	}
	if v, _ := attr(span, "http.response.status_code"); v.AsInt64() != 500 {
		t.Fatalf("status attribute = %v", v.AsInt64())
	}
	if v, _ := attr(span, "enduser.id"); v.AsString() != "42" {
		t.Fatalf("enduser.id = %q", v.AsString())
	}
	if span.Status().Code != codes.Error || span.Status().Description != "repository exploded" {
		t.Fatalf("span status = %+v", span.Status())
	}

	line := logs.String()
	for _, want := range []string{"ERROR", `route="/items/:id"`, "status=500", "user_id=42", "trace_id=" + span.SpanContext().TraceID().String(), "repository exploded"} {
		if !strings.Contains(line, want) {
			t.Fatalf("access log %q missing %q", line, want)
		}
	}

	metrics := collect(t)
	if histogramCountFor(metrics["http.server.request.duration"], "/items/:id") != 1 {
		t.Fatalf("request duration not recorded for route")
	}
	hist := metrics["http.server.request.duration"].Data.(metricdata.Histogram[float64])
	if bounds := hist.DataPoints[0].Bounds; len(bounds) != len(latencyBuckets) || bounds[0] != latencyBuckets[0] {
		t.Fatalf("latency buckets = %v, want seconds-based %v", bounds, latencyBuckets)
	}
}

func TestGinMiddlewareExcludesWebSocketFromLatency(t *testing.T) {
	router := newRouter(t, nil)
	router.GET("/ws", func(c *gin.Context) {}) // simulates a hijacked upgrade

	req := httptest.NewRequest(http.MethodGet, "/ws", nil)
	req.Header.Set("Upgrade", "websocket")
	router.ServeHTTP(httptest.NewRecorder(), req)

	if v, _ := attr(findSpan(t, "GET /ws"), "http.response.status_code"); v.AsInt64() != 101 {
		t.Fatalf("websocket status = %d, want 101", v.AsInt64())
	}
	if histogramCountFor(collect(t)["http.server.request.duration"], "/ws") != 0 {
		t.Fatalf("websocket upgrade must not be recorded as request latency")
	}
}

func TestGinRecoveryRecordsPanic(t *testing.T) {
	router := newRouter(t, nil)
	router.GET("/boom", func(c *gin.Context) { panic("kaboom") })

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	span := findSpan(t, "GET /boom")
	if span.Status().Code != codes.Error {
		t.Fatalf("panic span status = %+v", span.Status())
	}
	if len(span.Events()) == 0 || span.Events()[0].Name != "exception" {
		t.Fatalf("panic exception event missing: %+v", span.Events())
	}
}

func TestRealtimeFrameNormalizesTypeAndOutcome(t *testing.T) {
	_, end := StartRealtimeFrame(context.Background(), "totally.custom", 9)
	end(errors.New("forbidden"))

	span := findSpan(t, "ws unknown")
	if v, _ := attr(span, "realtime.frame.outcome"); v.AsString() != "error" {
		t.Fatalf("frame outcome = %q", v.AsString())
	}
	sum := collect(t)["realtime.frame.count"].Data.(metricdata.Sum[int64])
	found := false
	for _, dp := range sum.DataPoints {
		if v, _ := dp.Attributes.Value("realtime.frame.type"); v.AsString() == "unknown" {
			found = true
		}
	}
	if !found {
		t.Fatalf("frame count missing normalized type")
	}
}

func TestRuntimeMetricsExported(t *testing.T) {
	if err := startRuntimeMetrics(); err != nil {
		t.Fatalf("startRuntimeMetrics: %v", err)
	}
	metrics := collect(t)
	for _, name := range []string{"go.goroutine.count", "go.memory.heap.used", "go.gc.cycles", "process.uptime"} {
		if _, ok := metrics[name]; !ok {
			t.Fatalf("runtime metric %q not exported", name)
		}
	}
}

func TestCompactSQL(t *testing.T) {
	got := compactSQL("SELECT *\n\t FROM  users\nWHERE id = $1", 0)
	if got != "SELECT * FROM users WHERE id = $1" {
		t.Fatalf("compactSQL = %q", got)
	}
	if got := compactSQL(strings.Repeat("a", 10), 4); got != "aaaa…" {
		t.Fatalf("truncate = %q", got)
	}
}

func slowCountFor(t *testing.T, route string) int64 {
	t.Helper()
	sum, ok := collect(t)["http.server.slow_requests"].Data.(metricdata.Sum[int64])
	if !ok {
		return 0
	}
	var total int64
	for _, dp := range sum.DataPoints {
		if v, ok := dp.Attributes.Value("http.route"); ok && v.AsString() == route {
			total += dp.Value
		}
	}
	return total
}

func TestGinMiddlewareDoesNotFlagLongPollAsSlow(t *testing.T) {
	var logs bytes.Buffer
	mw, err := GinMiddleware(HTTPConfig{
		LogWriter:     &logs,
		SlowThreshold: time.Nanosecond,
		LongPoll:      func(c *gin.Context) bool { return c.Query("wait") != "" },
	})
	if err != nil {
		t.Fatalf("GinMiddleware: %v", err)
	}
	router := gin.New()
	router.Use(mw)
	router.GET("/poll/:id", func(c *gin.Context) {
		time.Sleep(2 * time.Millisecond)
		c.Status(http.StatusOK)
	})

	// Metrics are cumulative across tests and -count runs: compare deltas.
	slowBefore := slowCountFor(t, "/poll/:id")
	latencyBefore := histogramCountFor(collect(t)["http.server.request.duration"], "/poll/:id")

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/poll/1?wait=25", nil))
	span := findSpan(t, "GET /poll/:id")
	if v, _ := attr(span, "http.long_poll"); !v.AsBool() {
		t.Error("long-poll span must carry http.long_poll")
	}
	if _, flagged := attr(span, "http.slow_request"); flagged {
		t.Error("long-poll must not be flagged slow on the span")
	}
	if line := logs.String(); !strings.Contains(line, "INFO") || !strings.Contains(line, "long_poll=true") || strings.Contains(line, "slow=true") {
		t.Errorf("access log = %q", line)
	}
	if slowCountFor(t, "/poll/:id") != slowBefore || histogramCountFor(collect(t)["http.server.request.duration"], "/poll/:id") != latencyBefore {
		t.Error("long-poll must stay out of the slow counter and latency histogram")
	}

	// The same route without wait is an ordinary request.
	logs.Reset()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/poll/1", nil))
	if line := logs.String(); !strings.Contains(line, "slow=true") || strings.Contains(line, "long_poll") {
		t.Errorf("short poll access log = %q", line)
	}
	if slowCountFor(t, "/poll/:id") != slowBefore+1 {
		t.Error("short poll past the threshold must count as slow")
	}
}
