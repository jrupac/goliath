package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// capture installs a default slog handler writing to a buffer at the
// given verbosity, restoring the previous default when the test ends.
func capture(t *testing.T, verbosity int) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	handler := slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level:     levelForVerbosity(verbosity),
		AddSource: true,
	})
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func TestLevelsAndFormatting(t *testing.T) {
	buf := capture(t, 0)
	Infof("added user %s", "alice")
	Warningf("while adding user: %s", "boom")
	Warning("missing parameter")
	Errorf("failed after %d tries", 3)

	out := buf.String()
	for _, want := range []string{
		"level=INFO", `msg="added user alice"`,
		"level=WARN", `msg="while adding user: boom"`,
		`msg="missing parameter"`,
		"level=ERROR", `msg="failed after 3 tries"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// The recorded source is the call site, so a reader can find the code
// that logged a record without searching for its message.
func TestSourceIsCallSite(t *testing.T) {
	buf := capture(t, 0)
	Infof("hello")
	if !strings.Contains(buf.String(), "logging_test.go") {
		t.Errorf("source does not name the call site:\n%s", buf.String())
	}
}

func TestVerboseRecordsNeedVerbosity(t *testing.T) {
	buf := capture(t, 0)
	V(2).Infof("quiet")
	if buf.Len() != 0 {
		t.Errorf("V(2) record kept at verbosity 0:\n%s", buf.String())
	}

	buf = capture(t, 2)
	V(2).Infof("loud")
	if !strings.Contains(buf.String(), "level=DEBUG") ||
		!strings.Contains(buf.String(), "msg=loud") {
		t.Errorf("V(2) record not kept at verbosity 2:\n%s", buf.String())
	}
}

func TestFatalAndExitCodes(t *testing.T) {
	buf := capture(t, 0)
	var codes []int
	previous := exit
	exit = func(code int) { codes = append(codes, code) }
	t.Cleanup(func() { exit = previous })

	Fatalf("cannot start: %s", "no database")
	Exitf("refusing to start: %s", "schema")

	if len(codes) != 2 || codes[0] != 255 || codes[1] != 1 {
		t.Errorf("exit codes = %v, want [255 1]", codes)
	}
	out := buf.String()
	if !strings.Contains(out, `msg="cannot start: no database"`) ||
		!strings.Contains(out, "stack=") {
		t.Errorf("fatal record missing message or stack:\n%s", out)
	}
	if !strings.Contains(out, `msg="refusing to start: schema"`) {
		t.Errorf("exit record missing message:\n%s", out)
	}
}

func TestLevelForVerbosity(t *testing.T) {
	for verbosity, want := range map[int]slog.Level{
		-1: slog.LevelInfo,
		0:  slog.LevelInfo,
		1:  slog.Level(-2),
		2:  slog.LevelDebug,
	} {
		if got := levelForVerbosity(verbosity); got != want {
			t.Errorf("levelForVerbosity(%d) = %v, want %v", verbosity, got, want)
		}
	}
}
