package observability

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const ServiceName = "lechat-backend"

// Init configures the global tracer and meter providers and exports both
// signals over OTLP/HTTP. Exporter behaviour is driven by the standard OTEL_*
// environment variables, notably:
//
//	OTEL_SDK_DISABLED=true            skip telemetry entirely (local dev)
//	OTEL_EXPORTER_OTLP_ENDPOINT       collector URL, e.g. http://localhost:4318
//	OTEL_SERVICE_NAME                 service.name (defaults to lechat-backend)
//	OTEL_RESOURCE_ATTRIBUTES          extra resource attributes (k=v,k=v)
//	OTEL_TRACES_SAMPLER(_ARG)         e.g. parentbased_traceidratio / 0.25
//	OTEL_METRIC_EXPORT_INTERVAL       metric push interval in ms (default 60000)
//
// APP_ENV and APP_VERSION populate deployment.environment.name and
// service.version. Runtime (Go GC, heap, goroutine) metrics start here too.
func Init(ctx context.Context, logWriter io.Writer) (func(context.Context) error, error) {
	if logWriter == nil {
		logWriter = os.Stderr
	}
	errorLogger := log.New(logWriter, "", log.LstdFlags)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		errorLogger.Printf("OTEL error: %v", err)
	}))
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	if disabled, _ := strconv.ParseBool(os.Getenv("OTEL_SDK_DISABLED")); disabled {
		errorLogger.Printf("OTEL disabled via OTEL_SDK_DISABLED; telemetry is not exported")
		return func(context.Context) error { return nil }, nil
	}

	res, err := newResource(ctx)
	if err != nil {
		return nil, err
	}

	traceExporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("create OTLP trace exporter: %w", err)
	}
	metricExporter, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create OTLP metric exporter: %w", err), traceExporter.Shutdown(ctx))
	}

	// Sampler and batch settings come from OTEL_TRACES_SAMPLER / OTEL_BSP_*.
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExporter),
		sdktrace.WithResource(res),
	)
	meterProvider := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter)),
		sdkmetric.WithResource(res),
	)

	otel.SetTracerProvider(tracerProvider)
	otel.SetMeterProvider(meterProvider)

	if err := startRuntimeMetrics(); err != nil {
		return nil, errors.Join(
			fmt.Errorf("start runtime metrics: %w", err),
			tracerProvider.Shutdown(ctx),
			meterProvider.Shutdown(ctx),
		)
	}

	return func(ctx context.Context) error {
		// Flush traces first so spans ended during shutdown are not lost.
		return errors.Join(tracerProvider.Shutdown(ctx), meterProvider.Shutdown(ctx))
	}, nil
}

func newResource(ctx context.Context) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{
		attribute.String("service.name", envOr("OTEL_SERVICE_NAME", ServiceName)),
		attribute.String("service.version", serviceVersion()),
	}
	if env := strings.TrimSpace(os.Getenv("APP_ENV")); env != "" {
		attrs = append(attrs, attribute.String("deployment.environment.name", env))
	}
	if instance, err := os.Hostname(); err == nil {
		attrs = append(attrs, attribute.String("service.instance.id", fmt.Sprintf("%s-%d", instance, os.Getpid())))
	}

	res, err := resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithHost(),
		resource.WithOS(),
		resource.WithProcessPID(),
		resource.WithProcessExecutableName(),
		resource.WithProcessRuntimeName(),
		resource.WithProcessRuntimeVersion(),
		resource.WithContainer(),
		resource.WithAttributes(attrs...),
		// Last so OTEL_RESOURCE_ATTRIBUTES / OTEL_SERVICE_NAME win.
		resource.WithFromEnv(),
	)
	// Partial detection failures (e.g. no container id outside Docker) are fine.
	if err != nil && !errors.Is(err, resource.ErrPartialResource) && !errors.Is(err, resource.ErrSchemaURLConflict) {
		return nil, fmt.Errorf("build OTEL resource: %w", err)
	}
	return res, nil
}

func serviceVersion() string {
	if version := strings.TrimSpace(os.Getenv("APP_VERSION")); version != "" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	revision, modified := "", false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	if revision == "" {
		if info.Main.Version != "" && info.Main.Version != "(devel)" {
			return info.Main.Version
		}
		return "dev"
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	if modified {
		revision += "-dirty"
	}
	return revision
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
