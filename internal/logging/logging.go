// Package logging provides process-wide leveled diagnostics through the standard logger.
package logging

import (
	"log"
	"os"
	"strings"
	"sync/atomic"
)

type Level int32

const (
	Debug Level = iota
	Info
	Warn
	Error
)

var threshold atomic.Int32

func ParseLevel(value string) (Level, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "debug":
		return Debug, true
	case "info":
		return Info, true
	case "warn":
		return Warn, true
	case "error":
		return Error, true
	default:
		return Debug, false
	}
}

// ConfigureFromEnv applies at process startup. Invalid values are never echoed.
func ConfigureFromEnv() {
	level, valid := ParseLevel(os.Getenv("ZOE_LOG_LEVEL"))
	SetLevel(level)
	if !valid {
		Warnf("logging status=invalid_level default=debug error_kind=config")
	}
}

func SetLevel(level Level)     { threshold.Store(int32(level)) }
func CurrentLevel() Level      { return Level(threshold.Load()) }
func Enabled(level Level) bool { return level >= CurrentLevel() }

func printf(level Level, format string, args ...any) {
	if Enabled(level) {
		log.Printf("level="+[]string{"debug", "info", "warn", "error"}[level]+" "+format, args...)
	}
}

func Debugf(format string, args ...any) { printf(Debug, format, args...) }
func Infof(format string, args ...any)  { printf(Info, format, args...) }
func Warnf(format string, args ...any)  { printf(Warn, format, args...) }
func Errorf(format string, args ...any) { printf(Error, format, args...) }
