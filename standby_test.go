package main

import (
	"bufio"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// channelProc is the real binary (via TestChannelMainHelper) talking to a fake tgctl.
type channelProc struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
}

func startChannel(t *testing.T, stderr *os.File) *channelProc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestChannelMainHelper$", "--")
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return &channelProc{t: t, cmd: cmd, stdin: stdin, stdout: bufio.NewReader(stdout)}
}

// ping proves the MCP side is being served.
func (p *channelProc) ping() {
	p.t.Helper()
	if _, err := p.stdin.Write([]byte("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n")); err != nil {
		p.t.Fatalf("channel pid=%d is gone: %v", p.cmd.Process.Pid, err)
	}
	if _, err := p.stdout.ReadString('\n'); err != nil {
		p.t.Fatalf("channel pid=%d stopped answering: %v", p.cmd.Process.Pid, err)
	}
}

func fakeChannelEnv(t *testing.T) (stateDir string) {
	t.Helper()
	tgctl := hangingTgctl(t, `case "$1 $2" in
"auth status") echo '{"bot_id":"111","valid":true}' ;;
"updates get") sleep 0.2; echo '[]' ;;
*) echo '{}' ;;
esac`)
	stateDir = t.TempDir()
	t.Setenv("TGCTL_CHANNEL_TEST_MAIN", "1")
	t.Setenv("TGCTL_CHANNEL_STATE_DIR", stateDir)
	t.Setenv("TGCTL_CHANNEL_OFFSET_FILE", "")
	t.Setenv("TGCTL_CHANNEL_INJECT_PORT", "")
	t.Setenv("TGCTL_TOKEN", "")
	t.Setenv("TGCTL_BIN", tgctl)
	return stateDir
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func readLog(stateDir string) string {
	b, _ := os.ReadFile(filepath.Join(stateDir, logFileName))
	return string(b)
}

// A nested `claude` inside a live session spawns a second channel for the same bot. It used to
// SIGTERM the live one and then exit itself, leaving the bot unread.
func TestSecondInstanceStandsByAndTakesOver(t *testing.T) {
	stateDir := fakeChannelEnv(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	_ = l.Close()
	t.Setenv("TGCTL_CHANNEL_INJECT_PORT", port)
	t.Setenv("TGCTL_CHANNEL_INJECT_SECRET", "s")

	pidOf := func(p *channelProc) string { return strconv.Itoa(p.cmd.Process.Pid) }
	holder := func() string { return readPID(stateDir, "111") }

	live := startChannel(t, nil)
	waitFor(t, "the first instance to poll", func() bool { return holder() == pidOf(live) })

	nested := startChannel(t, nil)
	waitFor(t, "the second instance to stand by", func() bool {
		return strings.Contains(readLog(stateDir), "pid="+pidOf(nested)+" tgctl-claude-channel: standing by, not polling (poller pid="+pidOf(live)+" holds ")
	})
	nested.ping()
	live.ping()
	if holder() != pidOf(live) {
		t.Fatalf("poller = %s, want the live instance %s", holder(), pidOf(live))
	}
	if n := strings.Count(readLog(stateDir), "inject: listening"); n != 1 {
		t.Fatalf("inject listeners = %d, only the poller may bind it", n)
	}

	_ = live.stdin.Close()
	waitFor(t, "the standby to take over", func() bool {
		return holder() == pidOf(nested) && strings.Count(readLog(stateDir), "inject: listening") == 2
	})
	if want := "pid=" + pidOf(live) + " tgctl-claude-channel: shutting down: stdin EOF from Claude Code"; !strings.Contains(readLog(stateDir), want) {
		t.Fatalf("log file lacks %q:\n%s", want, readLog(stateDir))
	}
}

func TestExitReasonSurvivesClosedStderr(t *testing.T) {
	stateDir := fakeChannelEnv(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	defer func() { _ = w.Close() }()

	p := startChannel(t, w)
	p.ping()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Wait(); err != nil {
		t.Fatalf("want a clean exit, got %v", err)
	}
	if !strings.Contains(readLog(stateDir), "shutting down: signal received: SIGTERM") {
		t.Fatalf("reason missing from log file:\n%s", readLog(stateDir))
	}
}

func TestCrashHelper(t *testing.T) {
	dir := os.Getenv("TGCTL_CHANNEL_TEST_CRASH_DIR")
	if dir == "" {
		return
	}
	setupLogging(dir)
	go panic("boom in a goroutine")
	select {}
}

func TestPanicReachesLogFile(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$")
	cmd.Env = append(os.Environ(), "TGCTL_CHANNEL_TEST_CRASH_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("helper should have crashed: %s", out)
	}
	for name, got := range map[string]string{"stderr": string(out), "log file": readLog(dir)} {
		if !strings.Contains(got, "panic: boom in a goroutine") {
			t.Errorf("%s lacks the panic: %s", name, got)
		}
	}
}

func TestOpenLogFileRotates(t *testing.T) {
	old := logFileMaxBytes
	logFileMaxBytes = 4
	defer func() { logFileMaxBytes = old }()
	dir := t.TempDir()
	path := filepath.Join(dir, logFileName)
	if err := os.WriteFile(path, []byte("older run"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := func() *os.File {
		f, err := openLogFile(dir)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	logFileMaxBytes = 1 << 20
	other := open() // a live instance
	defer func() { _ = other.Close() }()
	logFileMaxBytes = 4
	second := open()
	_ = second.Close()
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("rotated while another instance holds the log: %v", err)
	}
	_ = other.Close()
	_ = open().Close()
	if b, err := os.ReadFile(path + ".1"); err != nil || string(b) != "older run" {
		t.Fatalf("rotated file = %q, %v", b, err)
	}
}
