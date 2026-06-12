package logging

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// Level represents log verbosity.
type Level int

const (
	DEBUG Level = iota
	INFO
	RESULT
)

// Logger handles structured log output with timestamps and sources.
// It writes to stdout by default, optionally also to a file.
type Logger struct {
	mu        sync.Mutex
	level     Level
	stdout    *os.File
	file      *os.File
	filePath  string
}

// New creates a new Logger.
func New(level Level) *Logger {
	return &Logger{level: level, stdout: os.Stdout}
}

// SetLevel changes the log level dynamically.
func (l *Logger) SetLevel(level Level) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.level = level
}

// InitFileLog opens the given file path for file logging.
// If append is true, new content is appended to any existing file.
// If append is false, the file is truncated first.
// The file is created with permissions 0644 if it does not yet exist.
func (l *Logger) InitFileLog(path string, append bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Close previous file if open
	if l.file != nil {
		l.file.Close()
	}

	flag := os.O_CREATE | os.O_WRONLY
	if append {
		flag |= os.O_APPEND
	} else {
		flag |= os.O_TRUNC
	}

	f, err := os.OpenFile(path, flag, 0644)
	if err != nil {
		return fmt.Errorf("%w", err)
	}
	l.file = f
	l.filePath = path
	return nil
}

// FilePath returns the currently configured log file path (empty if none).
func (l *Logger) FilePath() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.filePath
}

// Close releases the log file handle. Safe to call when no file is open.
// After Close, the logger is still usable (e.g. stdout-only mode) but
// file writes will silently no-op until InitFileLog is called again.
//
// Intended for tests and graceful shutdown; not required for normal use
// (the OS reclaims handles on process exit).
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	l.filePath = ""
	return err
}

func (l *Logger) log(level Level, source, content string) {
	if l == nil {
		return
	}
	if level < l.level {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	ts := time.Now().Format("2006-01-02 15:04:05.000")
	levelStr := [...]string{"DEBUG", "INFO ", "RESULT"}[level]
	line := fmt.Sprintf("[%s] [%s] [%s] %s\n", ts, levelStr, source, content)
	if l.file != nil {
		fmt.Fprint(l.file, line)
	}
}

// Debug logs a debug message.
func (l *Logger) Debug(source, content string) { l.log(DEBUG, source, content) }

// Info logs an info message.
func (l *Logger) Info(source, content string) { l.log(INFO, source, content) }

// Result logs a tool/agent result.
func (l *Logger) Result(source, content string) { l.log(RESULT, source, content) }

// InfoStdout logs to both stdout and file (for important events like startup, errors).
func (l *Logger) InfoStdout(source, content string) {
	if l == nil {
		return
	}
	if INFO < l.level {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	ts := time.Now().Format("2006-01-02 15:04:05.000")
	line := fmt.Sprintf("[%s] [INFO ] [%s] %s\n", ts, source, content)
	if l.stdout != nil {
		fmt.Fprint(l.stdout, line)
	}
	if l.file != nil {
		fmt.Fprint(l.file, line)
	}
}

// StreamWrite writes raw content to stdout without any prefix or timestamp.
// Used for streaming LLM output where clean terminal display is preferred.
// Does NOT write to log file (to avoid duplication with Info calls).
func (l *Logger) StreamWrite(content string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stdout != nil {
		fmt.Fprint(l.stdout, content)
	}
}
