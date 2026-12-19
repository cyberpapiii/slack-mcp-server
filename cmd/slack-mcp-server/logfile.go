package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/envutil"
	"github.com/korotovsky/slack-mcp-server/pkg/server/auth"
	"github.com/mattn/go-isatty"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// maxLogFileBytes is the size past which startup moves the log to <path>.1.
// There is no rotation while the process runs; Plug restarts the server often
// enough that one generation checked at startup bounds the file.
const maxLogFileBytes = 10 << 20

// logFilePath returns SLACK_MCP_LOG_FILE, the opt-in log destination. Plug
// sends a stdio server's stderr to /dev/null, so without it the server's logs
// reach nobody.
func logFilePath() (string, error) {
	path := os.Getenv("SLACK_MCP_LOG_FILE")
	if path == "" {
		return "", nil
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("SLACK_MCP_LOG_FILE must be an absolute path, got %q", path)
	}
	if err := prepareLogFile(path, maxLogFileBytes); err != nil {
		return "", fmt.Errorf("SLACK_MCP_LOG_FILE: %w", err)
	}
	return path, nil
}

// prepareLogFile creates path owner-only because logs can carry message text
// when SLACK_MCP_LOG_PARAMS=debug.
func prepareLogFile(path string, maxBytes int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(path); err == nil && info.Size() > maxBytes {
		if err := os.Rename(path, path+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func newLogger(transport string) (*zap.Logger, error) {
	atomicLevel := zap.NewAtomicLevelAt(zap.InfoLevel)
	envLevel := os.Getenv("SLACK_MCP_LOG_LEVEL")
	var levelErr error
	if envLevel != "" {
		levelErr = atomicLevel.UnmarshalText([]byte(envLevel))
	}

	outputPath := "stdout"
	if transport == auth.TransportStdio {
		outputPath = "stderr"
	}
	errorPath := "stderr"
	logFile, err := logFilePath()
	if err != nil {
		return nil, err
	}
	if logFile != "" {
		outputPath, errorPath = logFile, logFile
	}

	config := zap.Config{
		Level:            atomicLevel,
		Encoding:         "json",
		OutputPaths:      []string{outputPath},
		ErrorOutputPaths: []string{errorPath},
		EncoderConfig: zapcore.EncoderConfig{
			TimeKey:       "timestamp",
			LevelKey:      "level",
			NameKey:       "logger",
			MessageKey:    "message",
			StacktraceKey: "stacktrace",
			EncodeLevel:   zapcore.LowercaseLevelEncoder,
			EncodeTime:    zapcore.RFC3339TimeEncoder,
			EncodeCaller:  zapcore.ShortCallerEncoder,
		},
	}
	if !shouldUseJSONFormat() {
		config.Development = true
		config.Encoding = "console"
		config.EncoderConfig.MessageKey = "msg"
		config.EncoderConfig.EncodeLevel = zapcore.CapitalLevelEncoder
		if shouldUseColors() {
			config.EncoderConfig.EncodeLevel = zapcore.CapitalColorLevelEncoder
		}
		config.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
		config.EncoderConfig.ConsoleSeparator = " | "
	}

	logger, err := config.Build(zap.AddCaller())
	if err != nil {
		return nil, err
	}

	logger = logger.With(zap.String("app", "slack-mcp-server"))
	// Plug discards stderr, so the bad value is reported where the rest of
	// the log goes.
	if levelErr != nil {
		logger.Warn("SLACK_MCP_LOG_LEVEL is not a log level; using info", zap.String("value", envLevel), zap.Error(levelErr))
	}

	return logger, nil
}

func shouldUseJSONFormat() bool {
	if format := os.Getenv("SLACK_MCP_LOG_FORMAT"); format != "" {
		return strings.ToLower(format) == "json"
	}

	if env := os.Getenv("ENVIRONMENT"); env != "" {
		switch strings.ToLower(env) {
		case "production", "prod", "staging":
			return true
		case "development", "dev", "local":
			return false
		}
	}

	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" ||
		os.Getenv("DOCKER_CONTAINER") != "" ||
		os.Getenv("container") != "" {
		return true
	}

	return !isatty.IsTerminal(os.Stdout.Fd())
}

func shouldUseColors() bool {
	if colorEnv := os.Getenv("SLACK_MCP_LOG_COLOR"); colorEnv != "" {
		return envutil.IsTruthy(colorEnv)
	}

	if os.Getenv("NO_COLOR") != "" {
		return false
	}

	if os.Getenv("FORCE_COLOR") != "" {
		return true
	}

	return isatty.IsTerminal(os.Stdout.Fd())
}
