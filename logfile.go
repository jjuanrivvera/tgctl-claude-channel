package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"
)

const logFileName = "channel.log"

var logFileMaxBytes int64 = 1 << 20

// setupLogging keeps a copy of the log on disk. Claude Code records an MCP server's stderr while
// connecting but not reliably afterwards, so a channel that died mid-session left no reason behind.
func setupLogging(stateDir string) {
	// Without this, the first log line written after Claude Code closes stderr kills the process
	// with SIGPIPE. Notify rather than Ignore, so tgctl subprocesses keep the default disposition.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	f, err := openLogFile(stateDir)
	if err != nil {
		log.Printf("log file unavailable, logging to stderr only: %v", err)
		return
	}
	log.SetOutput(redactingWriter{teeLog{file: f, stderr: os.Stderr}})
	// Runtime panics bypass the log package, and so its token redaction: never panic with an error
	// that could carry the Bot API URL.
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		log.Printf("crash output not captured in the log file: %v", err)
	}
	cwd, _ := os.Getwd()
	log.Printf("started version=%s ppid=%d cwd=%s", version, os.Getppid(), cwd)
}

// openLogFile leaves a shared lock on the file for the life of the process. Rotation needs the
// exclusive one, so it never renames the file out from under another instance's descriptor.
func openLogFile(stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(stateDir, logFileName)
	open := func() (*os.File, error) { return os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) }
	f, err := open()
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		if st, err := f.Stat(); err == nil && st.Size() > logFileMaxBytes {
			err = os.Rename(path, path+".1")
			_ = f.Close()
			if err != nil {
				return nil, err
			}
			if f, err = open(); err != nil {
				return nil, err
			}
		}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// teeLog writes each line to the file first and ignores failures on either side, so a dead
// stderr pipe cannot cost us the record on disk (io.MultiWriter stops at the first error).
type teeLog struct {
	file, stderr io.Writer
}

func (t teeLog) Write(p []byte) (int, error) {
	// The file is shared by every instance for this state directory, hence time and PID.
	_, _ = fmt.Fprintf(t.file, "%s pid=%d %s", time.Now().UTC().Format(time.RFC3339), os.Getpid(), p)
	_, _ = t.stderr.Write(p)
	return len(p), nil
}
