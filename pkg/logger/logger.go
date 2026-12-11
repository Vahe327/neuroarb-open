package logger

import (
	"os"
	"sync"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

var (
	globalLogger  *zap.Logger
	wsWriteSyncer *WSWriteSyncer
	once          sync.Once
)

// Config holds logger configuration
type Config struct {
	Level       string
	Environment string
	OutputPaths []string
	// Log rotation settings
	LogFile    string // File path for log rotation (e.g. "logs/neuroarb.log")
	MaxSizeMB  int    // Max size in MB before rotation (default 50)
	MaxBackups int    // Max number of old log files (default 3)
	MaxAgeDays int    // Max days to retain old logs (default 7)
	Compress   bool   // Compress rotated files (default true)
}

// Init initializes the global logger
func Init(cfg Config) error {
	var err error
	once.Do(func() {
		globalLogger, err = newLogger(cfg)
	})
	return err
}

// newLogger creates a new zap logger with optional log rotation
func newLogger(cfg Config) (*zap.Logger, error) {
	level := parseLevel(cfg.Level)

	encoderConfig := zapcore.EncoderConfig{
		TimeKey:        "timestamp",
		LevelKey:       "level",
		NameKey:        "logger",
		CallerKey:      "caller",
		FunctionKey:    zapcore.OmitKey,
		MessageKey:     "message",
		StacktraceKey:  "stacktrace",
		LineEnding:     zapcore.DefaultLineEnding,
		EncodeLevel:    zapcore.LowercaseLevelEncoder,
		EncodeTime:     zapcore.ISO8601TimeEncoder,
		EncodeDuration: zapcore.MillisDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}

	var encoder zapcore.Encoder
	if cfg.Environment == "production" {
		encoder = zapcore.NewJSONEncoder(encoderConfig)
	} else {
		encoderConfig.EncodeLevel = zapcore.CapitalColorLevelEncoder
		encoder = zapcore.NewConsoleEncoder(encoderConfig)
	}

	var writeSyncers []zapcore.WriteSyncer

	// Add log file with rotation (lumberjack)
	// When LogFile is set, DON'T add stdout — start.sh redirects stdout to the same file,
	// causing every line to appear twice (once from lumberjack, once from shell redirect).
	if cfg.LogFile != "" {
		maxSize := cfg.MaxSizeMB
		if maxSize <= 0 {
			maxSize = 50 // 50 MB default
		}
		maxBackups := cfg.MaxBackups
		if maxBackups <= 0 {
			maxBackups = 3
		}
		maxAge := cfg.MaxAgeDays
		if maxAge <= 0 {
			maxAge = 7
		}

		lj := &lumberjack.Logger{
			Filename:   cfg.LogFile,
			MaxSize:    maxSize,    // megabytes
			MaxBackups: maxBackups, // number of old files
			MaxAge:     maxAge,     // days
			Compress:   cfg.Compress,
		}
		writeSyncers = append(writeSyncers, zapcore.AddSync(lj))
	} else {
		// No log file — write to stdout + any legacy OutputPaths
		writeSyncers = append(writeSyncers, zapcore.AddSync(os.Stdout))
		for _, path := range cfg.OutputPaths {
			switch path {
			case "stdout", "stderr":
				// stdout already added above
			default:
				file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
				if err != nil {
					return nil, err
				}
				writeSyncers = append(writeSyncers, zapcore.AddSync(file))
			}
		}
	}

	mainCore := zapcore.NewCore(
		encoder,
		zapcore.NewMultiWriteSyncer(writeSyncers...),
		level,
	)

	// WebSocket log syncer: always uses JSON encoder so the frontend
	// receives structured data regardless of environment (dev/prod).
	wsWriteSyncer = NewWSWriteSyncer(10000)
	wsEncoderConfig := zapcore.EncoderConfig{
		TimeKey:        "timestamp",
		LevelKey:       "level",
		NameKey:        "logger",
		CallerKey:      "caller",
		FunctionKey:    zapcore.OmitKey,
		MessageKey:     "message",
		StacktraceKey:  "stacktrace",
		LineEnding:     zapcore.DefaultLineEnding,
		EncodeLevel:    zapcore.LowercaseLevelEncoder,
		EncodeTime:     zapcore.ISO8601TimeEncoder,
		EncodeDuration: zapcore.MillisDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}
	// WS core always captures from DEBUG level so the frontend can see
	// all log entries (including filtered opportunities, WS filter messages, etc.)
	// regardless of the main logger's configured level.
	// Client-side level filtering is handled by the subscribe_logs message.
	wsCore := zapcore.NewCore(
		zapcore.NewJSONEncoder(wsEncoderConfig),
		zapcore.AddSync(wsWriteSyncer),
		zapcore.DebugLevel,
	)

	combined := zapcore.NewTee(mainCore, wsCore)
	logger := zap.New(combined, zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel))

	return logger, nil
}

// parseLevel parses string log level to zap level
func parseLevel(level string) zapcore.Level {
	switch level {
	case "debug":
		return zapcore.DebugLevel
	case "info":
		return zapcore.InfoLevel
	case "warn", "warning":
		return zapcore.WarnLevel
	case "error":
		return zapcore.ErrorLevel
	case "fatal":
		return zapcore.FatalLevel
	default:
		return zapcore.InfoLevel
	}
}

// Get returns the global logger
func Get() *zap.Logger {
	if globalLogger == nil {
		globalLogger, _ = zap.NewDevelopment()
	}
	return globalLogger
}

// Sugar returns the sugared logger
func Sugar() *zap.SugaredLogger {
	return Get().Sugar()
}

// With creates a child logger with additional fields
func With(fields ...zap.Field) *zap.Logger {
	return Get().With(fields...)
}

// Debug logs a debug message
func Debug(msg string, fields ...zap.Field) {
	Get().Debug(msg, fields...)
}

// Info logs an info message
func Info(msg string, fields ...zap.Field) {
	Get().Info(msg, fields...)
}

// Warn logs a warning message
func Warn(msg string, fields ...zap.Field) {
	Get().Warn(msg, fields...)
}

// Error logs an error message
func Error(msg string, fields ...zap.Field) {
	Get().Error(msg, fields...)
}

// Fatal logs a fatal message and exits
func Fatal(msg string, fields ...zap.Field) {
	Get().Fatal(msg, fields...)
}

// Sync flushes any buffered log entries
func Sync() error {
	if globalLogger != nil {
		return globalLogger.Sync()
	}
	return nil
}

// GetWSWriteSyncer returns the WebSocket write syncer for log broadcasting.
// Returns nil if the logger has not been initialized yet.
func GetWSWriteSyncer() *WSWriteSyncer {
	return wsWriteSyncer
}

// NewNamed creates a named logger
func NewNamed(name string) *zap.Logger {
	return Get().Named(name)
}

// Field constructors for convenience
func String(key, val string) zap.Field {
	return zap.String(key, val)
}

func Int(key string, val int) zap.Field {
	return zap.Int(key, val)
}

func Int64(key string, val int64) zap.Field {
	return zap.Int64(key, val)
}

func Float64(key string, val float64) zap.Field {
	return zap.Float64(key, val)
}

func Bool(key string, val bool) zap.Field {
	return zap.Bool(key, val)
}

func Err(err error) zap.Field {
	return zap.Error(err)
}

func Any(key string, val interface{}) zap.Field {
	return zap.Any(key, val)
}

func Duration(key string, val interface{}) zap.Field {
	return zap.Any(key, val)
}

func Uint64(key string, val uint64) zap.Field {
	return zap.Uint64(key, val)
}

func Uint32(key string, val uint32) zap.Field {
	return zap.Uint32(key, val)
}

func Time(key string, val interface{}) zap.Field {
	return zap.Any(key, val)
}
