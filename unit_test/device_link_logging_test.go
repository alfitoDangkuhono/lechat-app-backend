package controllers_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/routes"
	"lechat-backend/internal/database"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/observability"
	"lechat-backend/internal/repository"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// syncBuffer is a bytes.Buffer safe for the concurrent writers of a server.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type writerLogger struct{ w io.Writer }

func (l writerLogger) Info(label string, data interface{}) {
	fmt.Fprintf(l.w, "INFO %s %v\n", label, data)
}
func (l writerLogger) Error(msg interface{}) { fmt.Fprintf(l.w, "ERROR %v\n", msg) }

var (
	spanRecorderOnce sync.Once
	spanRecorder     *tracetest.SpanRecorder
)

// recordSpans installs one span recorder as the global tracer provider for
// the package; tests read only the spans of their own trace ids.
func recordSpans() *tracetest.SpanRecorder {
	spanRecorderOnce.Do(func() {
		spanRecorder = tracetest.NewSpanRecorder()
		otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder)))
	})
	return spanRecorder
}

// spanText flattens everything a span exports: name, status, attributes and
// event attributes.
func spanText(span sdktrace.ReadOnlySpan) string {
	var b strings.Builder
	b.WriteString(span.Name() + " " + span.Status().Description)
	for _, kv := range span.Attributes() {
		fmt.Fprintf(&b, " %s=%s", kv.Key, kv.Value.Emit())
	}
	for _, event := range span.Events() {
		b.WriteString(" " + event.Name)
		for _, kv := range event.Attributes {
			fmt.Fprintf(&b, " %s=%s", kv.Key, kv.Value.Emit())
		}
	}
	return b.String()
}

func randomBase64(n int) string {
	raw := make([]byte, n)
	_, _ = rand.Read(raw)
	return base64.StdEncoding.EncodeToString(raw)
}

// TestDeviceLinkSecretsNeverLoggedAgainstDatabase runs a QR link, including
// failed approvals, a second consume and the cleanup of a bundle at rest,
// with every log and trace at its most verbose (every SQL statement logged,
// every request and statement flagged slow) and checks that no bundle
// field, poll token or issued token appears in any log line or span.
// Skipped unless LECHAT_TEST_DATABASE_URL is set.
func TestDeviceLinkSecretsNeverLoggedAgainstDatabase(t *testing.T) {
	dsn := os.Getenv("LECHAT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("LECHAT_TEST_DATABASE_URL is not set")
	}
	spans := recordSpans()
	logs := &syncBuffer{}

	// The production SQL logger, but logging every statement.
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: database.NewSQLLogger(logs, time.Nanosecond, gormlogger.Info)})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := observability.InstrumentGORM(db, observability.GORMConfig{LogWriter: logs, SlowThreshold: time.Nanosecond, DatabaseName: "lechat_it"}); err != nil {
		t.Fatalf("instrument gorm: %v", err)
	}
	httpTelemetry, err := observability.GinMiddleware(observability.HTTPConfig{
		LogWriter: logs, SlowThreshold: time.Nanosecond, LongPoll: routes.IsDeviceLinkLongPoll,
	})
	if err != nil {
		t.Fatalf("http telemetry: %v", err)
	}

	identity := p256PublicKey(t)
	user := models.Users{Username: "qr-logging", Email: "qr-logging@example.invalid", Password: "x", Phone: "0000000000", PublicKey: &identity}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() {
		db.Exec("DELETE FROM device_links WHERE user_id = ?", user.Id)
		db.Exec("DELETE FROM users WHERE id = ?", user.Id)
	})

	sessionRepository := repository.NewSessionRepository(db)
	guard := services.NewSessionGuard(sessionRepository)
	jwtService := services.NewJwtService(repository.NewTokenRevocationRepository(db), guard)
	notifier := services.NewRealtimeSessionNotifier(services.NewRealtimeHub())
	sessionService := services.NewSessionService(sessionRepository, guard, notifier)
	linkService := services.NewDeviceLinkService(repository.NewDeviceLinkRepository(db), services.NewLinkNotifier(), notifier)

	phone, err := sessionService.Start(t.Context(), uint(user.Id), models.SessionKindPrimary, dto.SessionDevice{Platform: "android"})
	if err != nil {
		t.Fatalf("phone session: %v", err)
	}
	phoneToken, err := jwtService.GenerateToken(models.TokenSubject{
		UserID: uint(user.Id), Username: user.Username, Email: user.Email, SessionID: phone.ID, SessionKind: phone.Kind,
	}, false)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(httpTelemetry, observability.GinRecovery(logs))
	routes.DeviceLinkRoutes(router, jwtService, controllers.NewDeviceLinkController(linkService, jwtService, sessionService))

	traceIDs := map[string]bool{}
	call := func(method, path, body string, headers map[string]string) (int, map[string]interface{}) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", chromeWindowsUA)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		traceIDs[recorder.Header().Get(observability.TraceIDHeader)] = true
		var envelope struct {
			Data map[string]interface{} `json:"data"`
		}
		_ = json.Unmarshal(recorder.Body.Bytes(), &envelope)
		return recorder.Code, envelope.Data
	}
	asPhone := map[string]string{"Authorization": "Bearer " + phoneToken}

	ciphertext, iv, ephemeral := randomBase64(300), randomBase64(12), p256PublicKey(t)
	approveBody := func(identityKey string) string {
		return fmt.Sprintf(`{"identity_public_key":%q,"phone_ephemeral_public_key":%q,"ciphertext":%q,"iv":%q}`, identityKey, ephemeral, ciphertext, iv)
	}

	_, created := call(http.MethodPost, "/api/v1/device-links", `{}`, nil)
	linkID, _ := created["link_id"].(string)
	pollToken, _ := created["poll_token"].(string)
	asBrowser := map[string]string{"X-Link-Token": pollToken}

	if code, _ := call(http.MethodPost, "/api/v1/device-links/"+linkID+"/approve", approveBody(identity), asPhone); code != http.StatusNotFound {
		t.Errorf("approve before scan: %d", code)
	}
	call(http.MethodPost, "/api/v1/device-links/"+linkID+"/scan", "", asPhone)
	if code, _ := call(http.MethodPost, "/api/v1/device-links/"+linkID+"/approve", approveBody(p256PublicKey(t)), asPhone); code != http.StatusConflict {
		t.Errorf("approve with another identity: %d", code)
	}
	if code, _ := call(http.MethodPost, "/api/v1/device-links/"+linkID+"/approve", approveBody(identity), asPhone); code != http.StatusOK {
		t.Fatalf("approve: %d", code)
	}
	call(http.MethodGet, "/api/v1/device-links/"+linkID+"/status", "", asBrowser)
	code, consumed := call(http.MethodPost, "/api/v1/device-links/"+linkID+"/consume", "", asBrowser)
	if code != http.StatusOK || consumed["ciphertext"] != ciphertext {
		t.Fatalf("consume: %d", code)
	}
	if code, _ := call(http.MethodPost, "/api/v1/device-links/"+linkID+"/consume", "", asBrowser); code != http.StatusConflict {
		t.Errorf("second consume: %d", code)
	}
	accessToken, _ := consumed["token"].(string)
	refreshToken, _ := consumed["refresh_token"].(string)

	// A bundle left at rest past expiry, removed by the cleanup job.
	restCiphertext, restIV, restEphemeral := randomBase64(300), randomBase64(12), p256PublicKey(t)
	hash := make([]byte, 32)
	_, _ = rand.Read(hash)
	if err := db.Exec(`INSERT INTO device_links (poll_token_hash, status, device_name, user_id, bundle_ciphertext, bundle_iv,
		phone_ephemeral_public_key, expires_at) VALUES (decode(?, 'hex'), 'approved', 'Chrome di Windows', ?, ?, ?, ?, ?)`,
		hex.EncodeToString(hash), user.Id, restCiphertext, restIV, restEphemeral, time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatalf("insert link at rest: %v", err)
	}
	cleanupCtx, cleanupSpan := otel.Tracer("test").Start(context.Background(), "cleanup")
	if _, err := services.NewCleanupJob(repository.NewMaintenanceRepository(db), writerLogger{logs}).RunOnce(cleanupCtx); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	cleanupSpan.End()
	traceIDs[cleanupSpan.SpanContext().TraceID().String()] = true
	// Raw(...).Scan(...) with a secret parameter on purpose: gorm logs Scan
	// through logger.Recorder, which interpolated values until
	// database.NewSQLLogger set RecorderParamsFilter.
	var atRest int64
	db.Raw("SELECT count(*) FROM device_links WHERE bundle_ciphertext = ?", restCiphertext).Scan(&atRest)
	if atRest != 0 {
		t.Error("cleanup left the bundle at rest")
	}

	secrets := map[string]string{
		"ciphertext": ciphertext, "iv": iv, "ephemeral key": ephemeral,
		"ciphertext at rest": restCiphertext, "iv at rest": restIV, "ephemeral key at rest": restEphemeral,
		"poll token": pollToken, "access token": accessToken, "refresh token": refreshToken, "phone token": phoneToken,
	}
	logText := logs.String()
	if !strings.Contains(logText, "ACCESS") || !strings.Contains(logText, "device_links") {
		t.Fatalf("logging was not active; the check below would prove nothing:\n%s", logText)
	}
	var spanTexts []string
	for _, span := range spans.Ended() {
		if traceIDs[span.SpanContext().TraceID().String()] {
			spanTexts = append(spanTexts, spanText(span))
		}
	}
	if len(spanTexts) < 10 {
		t.Fatalf("only %d spans recorded; tracing was not active", len(spanTexts))
	}
	for name, secret := range secrets {
		if secret == "" {
			t.Errorf("%s is empty", name)
			continue
		}
		if strings.Contains(logText, secret) {
			t.Errorf("%s appears in the logs", name)
		}
		for _, text := range spanTexts {
			if strings.Contains(text, secret) {
				t.Errorf("%s appears in a span: %.200s", name, text)
				break
			}
		}
	}
}
