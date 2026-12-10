package log

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"
)

func TestSageError(t *testing.T) {
	err := E("db.Open", errors.New("connection refused"))
	if err.Error() != "db.Open: connection refused" {
		t.Errorf("unexpected error string: %s", err.Error())
	}

	err2 := EP("config.Load", "/path/to/config.yaml", errors.New("not found"))
	if err2.Error() != "config.Load [/path/to/config.yaml]: not found" {
		t.Errorf("unexpected error string: %s", err2.Error())
	}

	// Unwrap
	inner := errors.New("inner")
	wrapped := E("op", inner)
	if !errors.Is(wrapped, inner) {
		t.Error("Unwrap should return inner error")
	}
}

func TestSetVerbose(t *testing.T) {
	// Should not panic
	SetVerbose(true)
	Debug("test debug message")
	SetVerbose(false)
	Info("test info message")
}

func TestIsDebug(t *testing.T) {
	t.Cleanup(func() { SetVerbosity(0) })

	SetVerbosity(0)
	if IsDebug() {
		t.Fatal("IsDebug() = true at verbosity 0, want false")
	}

	SetVerbosity(1)
	if IsDebug() {
		t.Fatal("IsDebug() = true at verbosity 1, want false")
	}

	SetVerbosity(2)
	if !IsDebug() {
		t.Fatal("IsDebug() = false at verbosity 2, want true")
	}

	var buf bytes.Buffer
	restore := SetLoggerForTest(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	})))
	if IsDebug() {
		restore()
		t.Fatal("IsDebug() = true with WARN test logger, want false")
	}
	restore()
	if !IsDebug() {
		t.Fatal("IsDebug() = false after restoring verbosity 2, want true")
	}
}
