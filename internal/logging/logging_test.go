package logging

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

func capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	writer, level := log.Writer(), CurrentLevel()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(writer); SetLevel(level) })
	return &out
}

func TestParseLevel(t *testing.T) {
	for _, tc := range []struct {
		value string
		level Level
		valid bool
	}{
		{"", Debug, true}, {"debug", Debug, true}, {"INFO", Info, true},
		{" warn ", Warn, true}, {"error", Error, true}, {"invalid", Debug, false},
	} {
		level, valid := ParseLevel(tc.value)
		if level != tc.level || valid != tc.valid {
			t.Errorf("ParseLevel(%q)=%v,%v", tc.value, level, valid)
		}
	}
}

func TestEnvironmentAndFiltering(t *testing.T) {
	for _, level := range []string{"debug", "info", "warn", "error", ""} {
		t.Run(level, func(t *testing.T) {
			out := capture(t)
			t.Setenv("ZOE_LOG_LEVEL", level)
			ConfigureFromEnv()
			Debugf("debug-event")
			Infof("info-event")
			Warnf("warn-event")
			Errorf("error-event")
			threshold, _ := ParseLevel(level)
			for l, event := range []string{"debug-event", "info-event", "warn-event", "error-event"} {
				if strings.Contains(out.String(), event) != (Level(l) >= threshold) {
					t.Errorf("incorrect filtering: %s", out)
				}
			}
		})
	}
	t.Run("invalid", func(t *testing.T) {
		out := capture(t)
		t.Setenv("ZOE_LOG_LEVEL", "private-invalid-value")
		ConfigureFromEnv()
		if CurrentLevel() != Debug || !strings.Contains(out.String(), "status=invalid_level default=debug") || strings.Contains(out.String(), "private-invalid-value") {
			t.Fatal("unsafe or missing fallback diagnostic")
		}
	})
}
