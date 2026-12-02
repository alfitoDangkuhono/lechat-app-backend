package observability

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
)

type transactionInstruments struct {
	duration metric.Float64Histogram
	count    metric.Int64Counter
}

var (
	txOnce        sync.Once
	txInstruments transactionInstruments
)

func transactionMetrics() transactionInstruments {
	txOnce.Do(func() {
		m := meter()
		// Errors are reported through otel's error handler; a failed
		// instrument falls back to a no-op, so tracking never breaks a query.
		txInstruments.duration, _ = m.Float64Histogram("db.client.transaction.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Duration of explicit database transactions from BEGIN to COMMIT/ROLLBACK."),
			metric.WithExplicitBucketBoundaries(latencyBuckets...))
		txInstruments.count, _ = m.Int64Counter("db.client.transaction.count",
			metric.WithUnit("{transaction}"),
			metric.WithDescription("Completed database transactions by name and outcome (commit, rollback)."))
	})
	return txInstruments
}

// Transaction runs fn inside db.Transaction under a span named name (e.g.
// "chat.create_conversation"). Every statement fn issues through tx nests
// under that span, and the duration and commit/rollback outcome are recorded
// as db.client.transaction.* metrics.
func Transaction(ctx context.Context, db *gorm.DB, name string, fn func(tx *gorm.DB) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, span := tracer().Start(ctx, "db.transaction "+name,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("db.system", databaseSystem),
			attribute.String("db.transaction.name", name),
		),
	)
	defer span.End()

	start := time.Now()
	err := db.WithContext(ctx).Transaction(fn)
	elapsed := time.Since(start)

	outcome := "commit"
	labels := []attribute.KeyValue{
		attribute.String("db.system", databaseSystem),
		attribute.String("db.transaction.name", name),
	}
	if err != nil {
		outcome = "rollback"
		// Business-rule rejections (forbidden, conflict, ...) also roll back;
		// only flag the span as failed for genuine database errors.
		errorType, _ := classifyDBError(err)
		span.RecordError(err)
		if isDatabaseError(err) {
			span.SetStatus(codes.Error, "transaction failed")
			labels = append(labels, attribute.String("error.type", errorType))
		}
	}
	labels = append(labels, attribute.String("db.transaction.outcome", outcome))
	span.SetAttributes(attribute.String("db.transaction.outcome", outcome))

	ins := transactionMetrics()
	attrs := metric.WithAttributes(labels...)
	ins.count.Add(ctx, 1, attrs)
	ins.duration.Record(ctx, elapsed.Seconds(), attrs)
	return err
}

func isDatabaseError(err error) bool {
	errorType, statusCode := classifyDBError(err)
	if statusCode != "" {
		return true
	}
	switch errorType {
	case "timeout", "canceled", "duplicated_key", "foreign_key_violated":
		return true
	}
	return errors.Is(err, gorm.ErrInvalidTransaction)
}
