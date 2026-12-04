package database

import (
	"context"
	"fmt"
	"io"
	"lechat-backend/config"
	"lechat-backend/internal/helpers"
	"lechat-backend/internal/observability"
	"log"
	"sync"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var (
	DB *gorm.DB
)

var hideRecorderParams sync.Once

// NewSQLLogger is the GORM logger the app uses: slow statements and errors
// at Warn, written without their parameter values, so message ciphertext,
// device-link bundles and keys never reach the log.
//
// ParameterizedQueries alone is not enough: db.Raw(...).Scan(...) logs
// through gorm's logger.Recorder, which ignores it and interpolates the
// values unless logger.RecorderParamsFilter is set. That filter is a
// package-level gorm setting; this sets it once for the whole process.
func NewSQLLogger(w io.Writer, slowThreshold time.Duration, level gormlogger.LogLevel) gormlogger.Interface {
	hideRecorderParams.Do(func() {
		gormlogger.RecorderParamsFilter = func(_ context.Context, sql string, _ ...interface{}) (string, []interface{}) {
			return sql, nil
		}
	})
	return gormlogger.New(log.New(w, "", log.LstdFlags), gormlogger.Config{
		SlowThreshold:             slowThreshold,
		LogLevel:                  level,
		IgnoreRecordNotFoundError: true,
		ParameterizedQueries:      true,
		Colorful:                  false,
	})
}

func Connect(cfg *config.Config, logWriter io.Writer) {
	var err error

	dsn := fmt.Sprintf(
		"host=%s user=%s password=%s dbname=%s port=%s sslmode=%s",
		cfg.DB_HOST,
		cfg.DB_USER,
		cfg.DB_PASSWORD,
		cfg.DB_NAME,
		cfg.DB_PORT,
		cfg.SSL_MODE,
	)

	DB, err = gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: NewSQLLogger(logWriter, cfg.DB_SLOW_QUERY_THRESHOLD, gormlogger.Warn)})

	if err != nil {
		helpers.IsPanic("connection not compatible! postgres", err)
		log.Println("failed to connect database (postgres): ", err)
	}

	if err := observability.InstrumentGORM(DB, observability.GORMConfig{
		LogWriter:     logWriter,
		SlowThreshold: cfg.DB_SLOW_QUERY_THRESHOLD,
		DatabaseName:  cfg.DB_NAME,
	}); err != nil {
		helpers.IsPanic("failed to instrument database", err)
	}

	log.Println("Connected Database!")
}
