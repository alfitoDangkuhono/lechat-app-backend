package observability

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
)

const (
	databaseSystem = "postgresql"
	// maxQueryTextLength bounds db.query.text. Queries are parameterized
	// (placeholders only), so bound values never reach telemetry.
	maxQueryTextLength = 2048
)

type GORMConfig struct {
	// LogWriter receives SLOW SQL lines. Nil disables slow-query logging.
	LogWriter io.Writer
	// SlowThreshold marks statements at or above it as slow. Zero disables it.
	SlowThreshold time.Duration
	// DatabaseName is reported as db.namespace.
	DatabaseName string
}

type operationState struct {
	span   trace.Span
	start  time.Time
	parent context.Context
}

type gormInstruments struct {
	duration   metric.Float64Histogram
	operations metric.Int64Counter
	errors     metric.Int64Counter
	slow       metric.Int64Counter
	rows       metric.Int64Histogram
}

// InstrumentGORM adds a client span and metrics around every GORM statement
// and exports connection-pool statistics.
//
// Spans parent on the statement context, so a statement is linked to its HTTP
// request only when the repository uses db.WithContext(ctx); otherwise it
// starts its own trace (or nests under an observability.Transaction span).
func InstrumentGORM(db *gorm.DB, cfg GORMConfig) error {
	m := meter()
	t := tracer()

	var (
		ins gormInstruments
		err error
	)
	if ins.duration, err = m.Float64Histogram("db.client.operation.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of database statements, including implicit GORM transactions for writes."),
		metric.WithExplicitBucketBoundaries(latencyBuckets...)); err != nil {
		return err
	}
	if ins.operations, err = m.Int64Counter("db.client.operation.count",
		metric.WithUnit("{operation}"),
		metric.WithDescription("Completed database statements.")); err != nil {
		return err
	}
	if ins.errors, err = m.Int64Counter("db.client.operation.errors",
		metric.WithUnit("{operation}"),
		metric.WithDescription("Failed database statements (record-not-found is not counted).")); err != nil {
		return err
	}
	if ins.slow, err = m.Int64Counter("db.client.slow_queries",
		metric.WithUnit("{operation}"),
		metric.WithDescription("Database statements at or above the slow-query threshold.")); err != nil {
		return err
	}
	if ins.rows, err = m.Int64Histogram("db.client.response.returned_rows",
		metric.WithUnit("{row}"),
		metric.WithDescription("Rows returned or affected per database statement."),
		metric.WithExplicitBucketBoundaries(rowBuckets...)); err != nil {
		return err
	}

	var slowLogger *log.Logger
	if cfg.LogWriter != nil {
		slowLogger = log.New(cfg.LogWriter, "", log.LstdFlags)
	}

	baseAttrs := []attribute.KeyValue{attribute.String("db.system", databaseSystem)}
	if cfg.DatabaseName != "" {
		baseAttrs = append(baseAttrs, attribute.String("db.namespace", cfg.DatabaseName))
	}

	makeCallbacks := func(operation string) (func(*gorm.DB), func(*gorm.DB)) {
		key := "otel:gorm:" + operation
		before := func(tx *gorm.DB) {
			if tx.Statement == nil {
				return
			}
			parent := tx.Statement.Context
			if parent == nil {
				parent = context.Background()
			}
			ctx, span := t.Start(parent, "db."+operation,
				trace.WithSpanKind(trace.SpanKindClient),
				trace.WithAttributes(append(baseAttrs, attribute.String("db.operation.name", operation))...),
			)
			tx.Statement.Context = ctx
			tx.Statement.Settings.Store(key, operationState{span: span, start: time.Now(), parent: parent})
		}
		after := func(tx *gorm.DB) {
			if tx.Statement == nil {
				return
			}
			value, ok := tx.Statement.Settings.LoadAndDelete(key)
			if !ok {
				return
			}
			state := value.(operationState)
			elapsed := time.Since(state.start)
			ctx := tx.Statement.Context
			// Restore the caller's context so a reused statement does not
			// parent its next span under this already-ended one.
			tx.Statement.Context = state.parent

			table := tx.Statement.Table
			query := compactSQL(tx.Statement.SQL.String(), maxQueryTextLength)
			_, inTransaction := tx.Statement.ConnPool.(gorm.TxCommitter)

			labels := append([]attribute.KeyValue{}, baseAttrs...)
			labels = append(labels, attribute.String("db.operation.name", operation))
			if table != "" {
				labels = append(labels, attribute.String("db.collection.name", table))
			}

			spanAttrs := []attribute.KeyValue{attribute.Bool("db.in_transaction", inTransaction)}
			// Row()/Rows() leave RowsAffected at -1: the count is unknown.
			if tx.RowsAffected >= 0 {
				spanAttrs = append(spanAttrs, attribute.Int64("db.response.returned_rows", tx.RowsAffected))
			}
			if table != "" {
				spanAttrs = append(spanAttrs, attribute.String("db.collection.name", table))
			}
			if query != "" {
				spanAttrs = append(spanAttrs, attribute.String("db.query.text", query))
				state.span.SetName(spanName(operation, table))
			}

			failed := tx.Error != nil && !errors.Is(tx.Error, gorm.ErrRecordNotFound)
			if errors.Is(tx.Error, gorm.ErrRecordNotFound) {
				spanAttrs = append(spanAttrs, attribute.Bool("db.record_not_found", true))
			}
			if failed {
				errorType, statusCode := classifyDBError(tx.Error)
				labels = append(labels, attribute.String("error.type", errorType))
				spanAttrs = append(spanAttrs, attribute.String("error.type", errorType))
				if statusCode != "" {
					spanAttrs = append(spanAttrs, attribute.String("db.response.status_code", statusCode))
				}
				state.span.RecordError(tx.Error)
				state.span.SetStatus(codes.Error, "database operation failed")
			}
			slow := cfg.SlowThreshold > 0 && elapsed >= cfg.SlowThreshold
			if slow {
				spanAttrs = append(spanAttrs, attribute.Bool("db.slow_query", true))
			}
			state.span.SetAttributes(spanAttrs...)

			attrs := metric.WithAttributes(labels...)
			ins.operations.Add(ctx, 1, attrs)
			ins.duration.Record(ctx, elapsed.Seconds(), attrs)
			if tx.RowsAffected >= 0 {
				ins.rows.Record(ctx, tx.RowsAffected, attrs)
			}
			if failed {
				ins.errors.Add(ctx, 1, attrs)
			}
			if slow {
				ins.slow.Add(ctx, 1, attrs)
				if slowLogger != nil {
					slowLogger.Printf(
						"SLOW SQL operation=%s table=%s duration=%s threshold=%s rows=%d in_tx=%t trace_id=%s sql=%q",
						operation, table, elapsed, cfg.SlowThreshold, tx.RowsAffected,
						inTransaction, TraceID(ctx), query,
					)
				}
			}
			state.span.End()
		}
		return before, after
	}

	cb := db.Callback()
	const (
		beginTx  = "gorm:begin_transaction"
		commitTx = "gorm:commit_or_rollback_transaction"
	)
	// Writes are timed from GORM's implicit BEGIN to COMMIT/ROLLBACK so the
	// recorded duration matches what the caller actually waits for.
	steps := []struct {
		operation string
		register  func(before, after func(*gorm.DB)) error
	}{
		{"query", func(before, after func(*gorm.DB)) error {
			return errors.Join(
				cb.Query().Before("gorm:query").Register("observability:before:query", before),
				cb.Query().After("gorm:query").Register("observability:after:query", after),
			)
		}},
		{"create", func(before, after func(*gorm.DB)) error {
			return errors.Join(
				cb.Create().Before(beginTx).Register("observability:before:create", before),
				cb.Create().After(commitTx).Register("observability:after:create", after),
			)
		}},
		{"update", func(before, after func(*gorm.DB)) error {
			return errors.Join(
				cb.Update().Before(beginTx).Register("observability:before:update", before),
				cb.Update().After(commitTx).Register("observability:after:update", after),
			)
		}},
		{"delete", func(before, after func(*gorm.DB)) error {
			return errors.Join(
				cb.Delete().Before(beginTx).Register("observability:before:delete", before),
				cb.Delete().After(commitTx).Register("observability:after:delete", after),
			)
		}},
		{"row", func(before, after func(*gorm.DB)) error {
			return errors.Join(
				cb.Row().Before("gorm:row").Register("observability:before:row", before),
				cb.Row().After("gorm:row").Register("observability:after:row", after),
			)
		}},
		{"raw", func(before, after func(*gorm.DB)) error {
			return errors.Join(
				cb.Raw().Before("gorm:raw").Register("observability:before:raw", before),
				cb.Raw().After("gorm:raw").Register("observability:after:raw", after),
			)
		}},
	}
	for _, step := range steps {
		if err := step.register(makeCallbacks(step.operation)); err != nil {
			return fmt.Errorf("register %s callbacks: %w", step.operation, err)
		}
	}

	return registerPoolMetrics(db, baseAttrs)
}

func spanName(operation, table string) string {
	if table == "" {
		return "db." + operation
	}
	return "db." + operation + " " + table
}

// classifyDBError returns a low-cardinality error.type and, for PostgreSQL
// errors, the SQLSTATE code (e.g. 23505 unique_violation, 40P01 deadlock).
func classifyDBError(err error) (string, string) {
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr):
		return "pg_" + pgErr.Code, pgErr.Code
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", ""
	case errors.Is(err, context.Canceled):
		return "canceled", ""
	case errors.Is(err, gorm.ErrDuplicatedKey):
		return "duplicated_key", ""
	case errors.Is(err, gorm.ErrForeignKeyViolated):
		return "foreign_key_violated", ""
	}
	return fmt.Sprintf("%T", err), ""
}

func registerPoolMetrics(db *gorm.DB, baseAttrs []attribute.KeyValue) error {
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("get SQL database pool stats: %w", err)
	}
	m := meter()
	usage, err := m.Int64ObservableGauge("db.client.connections.usage",
		metric.WithUnit("{connection}"),
		metric.WithDescription("Current database connections by state (used, idle)."))
	if err != nil {
		return err
	}
	openConns, err := m.Int64ObservableGauge("db.client.connections.open",
		metric.WithUnit("{connection}"),
		metric.WithDescription("Currently open database connections."))
	if err != nil {
		return err
	}
	maxConns, err := m.Int64ObservableGauge("db.client.connections.max",
		metric.WithUnit("{connection}"),
		metric.WithDescription("Maximum open database connections (0 = unlimited)."))
	if err != nil {
		return err
	}
	waitCount, err := m.Int64ObservableCounter("db.client.connections.wait.count",
		metric.WithUnit("{wait}"),
		metric.WithDescription("Cumulative waits for a free database connection (pool saturation)."))
	if err != nil {
		return err
	}
	waitDuration, err := m.Float64ObservableCounter("db.client.connections.wait.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Cumulative time spent waiting for a free database connection."))
	if err != nil {
		return err
	}
	closed, err := m.Int64ObservableCounter("db.client.connections.closed",
		metric.WithUnit("{connection}"),
		metric.WithDescription("Cumulative connections closed by the pool, by reason."))
	if err != nil {
		return err
	}

	withState := func(key, value string) metric.MeasurementOption {
		return metric.WithAttributes(append(append([]attribute.KeyValue{}, baseAttrs...), attribute.String(key, value))...)
	}
	base := metric.WithAttributes(baseAttrs...)
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		stats := sqlDB.Stats()
		o.ObserveInt64(usage, int64(stats.InUse), withState("state", "used"))
		o.ObserveInt64(usage, int64(stats.Idle), withState("state", "idle"))
		o.ObserveInt64(openConns, int64(stats.OpenConnections), base)
		o.ObserveInt64(maxConns, int64(stats.MaxOpenConnections), base)
		o.ObserveInt64(waitCount, stats.WaitCount, base)
		o.ObserveFloat64(waitDuration, stats.WaitDuration.Seconds(), base)
		o.ObserveInt64(closed, stats.MaxIdleClosed, withState("reason", "max_idle"))
		o.ObserveInt64(closed, stats.MaxIdleTimeClosed, withState("reason", "max_idle_time"))
		o.ObserveInt64(closed, stats.MaxLifetimeClosed, withState("reason", "max_lifetime"))
		return nil
	}, usage, openConns, maxConns, waitCount, waitDuration, closed)
	return err
}
