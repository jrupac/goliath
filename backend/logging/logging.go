// Package logging is the printf-style logging API used across the backend,
// backed by log/slog.
//
// Call sites format a single message; Setup decides where records go and
// how much of them is kept. Keeping the formatting at the call site means a
// record is only rendered when its level is enabled, which matters for the
// verbose records on hot paths.
package logging

import (
	"context"
	"fmt"
	stdlog "log"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
	"time"
)

// exit is a variable so tests can observe the exit code a fatal record
// asks for without ending the test process.
var exit = os.Exit

// Setup installs the process-wide slog handler: text records on stderr,
// with the source location of each call site. The standard library logger
// is routed through the same handler at info level, so records from
// dependencies that log through it land in the same stream and format.
//
// Verbosity follows the usual convention for this codebase: 0 keeps info
// and above, and higher values additionally keep the records logged
// through V at that level or below, so V(2) records need a verbosity of
// at least 2.
func Setup(verbosity int) {
	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level:     levelForVerbosity(verbosity),
		AddSource: true,
	})
	slog.SetDefault(slog.New(handler))
	stdlog.SetOutput(slog.NewLogLogger(handler, slog.LevelInfo).Writer())
	stdlog.SetFlags(0)
}

// levelForVerbosity maps a verbosity to the lowest slog level it keeps.
// Each step of verbosity is two slog levels, which puts V(2) records at
// slog.LevelDebug.
func levelForVerbosity(verbosity int) slog.Level {
	if verbosity < 0 {
		verbosity = 0
	}
	return slog.Level(-2 * verbosity)
}

func enabled(level slog.Level) bool {
	return slog.Default().Enabled(context.Background(), level)
}

// emit writes one record. The program counter is taken three frames up,
// past emit and the exported wrapper, so the recorded source is the call
// site rather than this package.
func emit(level slog.Level, msg string, attrs ...slog.Attr) {
	var pcs [1]uintptr
	runtime.Callers(3, pcs[:])
	record := slog.NewRecord(time.Now(), level, msg, pcs[0])
	record.AddAttrs(attrs...)
	_ = slog.Default().Handler().Handle(context.Background(), record)
}

// Infof logs a formatted message at info level.
func Infof(format string, args ...any) {
	if enabled(slog.LevelInfo) {
		emit(slog.LevelInfo, fmt.Sprintf(format, args...))
	}
}

// Warningf logs a formatted message at warning level.
func Warningf(format string, args ...any) {
	if enabled(slog.LevelWarn) {
		emit(slog.LevelWarn, fmt.Sprintf(format, args...))
	}
}

// Warning logs its operands, formatted as fmt.Sprint does, at warning
// level.
func Warning(args ...any) {
	if enabled(slog.LevelWarn) {
		emit(slog.LevelWarn, fmt.Sprint(args...))
	}
}

// Errorf logs a formatted message at error level.
func Errorf(format string, args ...any) {
	if enabled(slog.LevelError) {
		emit(slog.LevelError, fmt.Sprintf(format, args...))
	}
}

// Fatalf logs a formatted message at error level, with a stack trace,
// and exits with status 255.
func Fatalf(format string, args ...any) {
	emit(slog.LevelError, fmt.Sprintf(format, args...),
		slog.String("stack", string(debug.Stack())))
	exit(255)
}

// Exitf logs a formatted message at error level and exits with status 1.
// It carries no stack trace: it is for refusals a caller can act on, not
// for crashes.
func Exitf(format string, args ...any) {
	emit(slog.LevelError, fmt.Sprintf(format, args...))
	exit(1)
}

// Verbose is a verbosity level for records that are only kept when Setup
// was given at least that verbosity.
type Verbose int

// V returns the Verbose for the given level.
func V(level int) Verbose {
	return Verbose(level)
}

// Infof logs a formatted message if this verbosity level is enabled.
func (v Verbose) Infof(format string, args ...any) {
	level := levelForVerbosity(int(v))
	if enabled(level) {
		emit(level, fmt.Sprintf(format, args...))
	}
}
