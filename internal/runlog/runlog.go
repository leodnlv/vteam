// Package runlog writes each run's output, colors stripped, to <project state>/logs/<agent>/<timestamp>.log.
package runlog

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/leodnlv/vteam/internal/log"
)

// Env carries the log path the scheduler picked for a child run.
const Env = "VTEAM_RUN_LOG"

func FormatFilename(t time.Time) string {
	iso := t.UTC().Format("2006-01-02T15:04:05.000Z")
	return strings.NewReplacer(":", "-", ".", "-").Replace(iso) + ".log"
}

// ParseFilename returns the start time in a name FormatFilename made; ok is false for any other name.
func ParseFilename(name string) (started time.Time, ok bool) {
	stamp, isLog := strings.CutSuffix(name, "Z.log")
	i := strings.LastIndexByte(stamp, '-')
	if !isLog || i < 0 {
		return time.Time{}, false
	}
	started, err := time.Parse("2006-01-02T15-04-05.000", stamp[:i]+"."+stamp[i+1:])
	return started, err == nil && FormatFilename(started) == name
}

func Dir(state string) string { return filepath.Join(state, "logs") }

func AgentDir(state, agent string) string { return filepath.Join(Dir(state), agent) }

func Path(state, agent string, now time.Time) string {
	return filepath.Join(AgentDir(state, agent), FormatFilename(now))
}

type RunLog struct {
	Path   string
	file   *os.File
	logger *log.Logger
}

// Start opens the run log and attaches it to logger, so every line the logger prints is copied into it.
func Start(state, agent string, now time.Time, logger *log.Logger) (*RunLog, error) {
	path := os.Getenv(Env)
	if path == "" {
		path = Path(state, agent, now)
	}
	return Open(path, logger)
}

// Open appends to the log at path and attaches it to logger.
func Open(path string, logger *log.Logger) (*RunLog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	logger.SetFile(file)
	return &RunLog{Path: path, file: file, logger: logger}, nil
}

func (r *RunLog) Close() error {
	r.logger.SetFile(nil)
	return r.file.Close()
}
