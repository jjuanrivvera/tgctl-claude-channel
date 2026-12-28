// Command tgctl-claude-channel is a Claude Code "channel": an MCP stdio server that
// bridges a Telegram bot to a Claude Code session. Inbound Telegram messages become
// notifications/claude/channel turns; the assistant replies through MCP tools. Every
// Telegram operation goes through the `tgctl` CLI, so this process reimplements no
// Bot-API logic — tgctl's 100+ verbs are the whole surface, for free.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var version = "0.7.0"

// Config is the channel's runtime configuration, entirely from the environment so the
// channel stays a thin transport over tgctl.
type Config struct {
	TgctlBin         string        // path to the tgctl binary
	BotToken         string        // passed to tgctl as TGCTL_TOKEN; never logged
	AllowSeed        []string      // user_ids to seed access.json's allowlist on first run
	StateDir         string        // access.json, inbox/, PID files, poll cursor live here
	PIDIdentity      string        // bot this instance polls; keys its PID file (see pidIdentity)
	OffsetFile       string        // getUpdates cursor
	LegacyOffsetFile string        // pre-per-bot shared cursor to migrate from; "" when OffsetFile was set explicitly
	CommandHandler   string        // optional executable that handles recognized bot commands
	InjectPort       string        // local event-injection listener port; feature off when empty
	InjectSecret     string        // bearer secret the injection listener requires
	InjectBind       string        // injection listener bind address (default 127.0.0.1)
	BusyDelay        time.Duration // grace period before a "busy/waiting" notice; 0 disables
	BusyText         string        // override for the busy-notice text
}

func loadConfig() Config {
	stateDir := envOr("TGCTL_CHANNEL_STATE_DIR", defaultStateDir())
	offsetFile, legacyOffsetFile := resolveOffsetFile(stateDir, os.Getenv("TGCTL_CHANNEL_OFFSET_FILE"), os.Getenv("TGCTL_TOKEN"))
	return Config{
		TgctlBin:         envOr("TGCTL_BIN", "tgctl"),
		BotToken:         os.Getenv("TGCTL_TOKEN"),
		AllowSeed:        parseAllowList(os.Getenv("TGCTL_CHANNEL_ALLOW")),
		StateDir:         stateDir,
		OffsetFile:       offsetFile,
		LegacyOffsetFile: legacyOffsetFile,
		CommandHandler:   os.Getenv("TGCTL_CHANNEL_COMMAND_HANDLER"),
		InjectPort:       os.Getenv("TGCTL_CHANNEL_INJECT_PORT"),
		InjectSecret:     envOr("TGCTL_CHANNEL_INJECT_SECRET", os.Getenv("TGCTL_CHANNEL_SECRET")),
		InjectBind:       envOr("TGCTL_CHANNEL_INJECT_BIND", "127.0.0.1"),
		BusyDelay:        parseBusyDelay(os.Getenv("TGCTL_CHANNEL_BUSY_NOTICE_DELAY")),
		BusyText:         os.Getenv("TGCTL_CHANNEL_BUSY_NOTICE_TEXT"),
	}
}

func defaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".tgctl-claude"
	}
	return filepath.Join(home, ".config", "tgctl-claude")
}

// resolveOffsetFile picks the getUpdates cursor path. An explicit
// TGCTL_CHANNEL_OFFSET_FILE always wins (unchanged for anyone relying on it). Otherwise
// the default is derived per bot — `poll-offset-<bot_id>` — so two instances polling
// different bots on one host never share (and clobber) one cursor, which caused the
// infinite re-delivery loop (#3). The bot id is the numeric prefix of the token
// (`<botid>:<secret>`), available with no network call. When no token is present
// (tgctl keyring mode) the id is unknown, so we keep the legacy shared name.
//
// It returns the chosen path plus the pre-per-bot path to migrate a cursor from on
// first run (empty when the caller set the path explicitly or no migration applies).
func resolveOffsetFile(stateDir, override, token string) (path, legacy string) {
	if override != "" {
		return override, ""
	}
	shared := filepath.Join(stateDir, "poll-offset")
	if id := botIDFromToken(token); id != "" {
		return filepath.Join(stateDir, "poll-offset-"+id), shared
	}
	return shared, ""
}

// botIDFromToken extracts the numeric bot id from a Telegram bot token, whose shape is
// `<botid>:<secret>`. Returns "" for an empty or malformed token so callers fall back
// to the legacy shared cursor path.
func botIDFromToken(token string) string {
	id, _, ok := strings.Cut(strings.TrimSpace(token), ":")
	if !ok || id == "" {
		return ""
	}
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return ""
	}
	return id
}

func parseAllowList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// tgctlEnv builds the environment for tgctl subprocesses. An explicit token rides as
// TGCTL_TOKEN; without one the inherited environment is passed through untouched so
// tgctl resolves credentials from its OS keyring (active profile, or TGCTL_BOT).
func tgctlEnv(token string) []string {
	if token == "" {
		return os.Environ()
	}
	return append(os.Environ(), "TGCTL_TOKEN="+token)
}

type authStatus struct {
	Bot     string `json:"bot"`
	BotID   string `json:"bot_id"`
	Profile string `json:"profile"`
	Valid   bool   `json:"valid"`
}

// keyringAuthStatus verifies at startup that tgctl can authenticate on its own —
// otherwise every later send would fail with a confusing per-message error.
func keyringAuthStatus(ctx context.Context, cfg Config) (authStatus, error) {
	out, err := exec.CommandContext(ctx, cfg.TgctlBin, "auth", "status", "-o", "json").Output()
	if err != nil {
		detail := strings.TrimSpace(stderrOf(err))
		if detail == "" {
			detail = err.Error()
		}
		return authStatus{}, fmt.Errorf("tgctl auth status: %s", detail)
	}
	var st authStatus
	if err := json.Unmarshal(out, &st); err != nil {
		return authStatus{}, fmt.Errorf("parse tgctl auth status: %w", err)
	}
	if !st.Valid {
		return st, fmt.Errorf("stored credentials for %s (profile %q) are invalid", st.Bot, st.Profile)
	}
	return st, nil
}

// --- transport: every Telegram write goes through tgctl -------------------------------

type transport interface {
	send(chatID, text string) (string, error)
	react(chatID, messageID, emoji string) (string, error)
	edit(chatID, messageID, text string) (string, error)
	action(chatID, action string) (string, error)
	// cmd runs an arbitrary tgctl invocation — the escape hatch that exposes the
	// full Telegram toolbox (polls, media, keyboards, file download, …).
	cmd(args ...string) (string, error)
}

type tgctlTransport struct {
	bin   string
	token string
}

func (t tgctlTransport) run(args ...string) (string, error) {
	cmd := exec.Command(t.bin, args...)
	cmd.Env = tgctlEnv(t.token)
	out, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		return "", &toolError{op: args[0], detail: s, err: err}
	}
	return s, nil
}

func (t tgctlTransport) cmd(args ...string) (string, error) { return t.run(args...) }

func (t tgctlTransport) send(chatID, text string) (string, error) {
	return t.run("message", "send", "--chat", chatID, "--text", text)
}

func (t tgctlTransport) react(chatID, messageID, emoji string) (string, error) {
	data := `{"chat_id":` + chatID + `,"message_id":` + messageID +
		`,"reaction":[{"type":"emoji","emoji":` + strconv.Quote(emoji) + `}]}`
	return t.run("api", "setMessageReaction", "--data", data)
}

func (t tgctlTransport) edit(chatID, messageID, text string) (string, error) {
	data := `{"chat_id":` + chatID + `,"message_id":` + messageID + `,"text":` + strconv.Quote(text) + `}`
	return t.run("api", "editMessageText", "--data", data)
}

func (t tgctlTransport) action(chatID, action string) (string, error) {
	data := `{"chat_id":` + chatID + `,"action":` + strconv.Quote(action) + `}`
	return t.run("api", "sendChatAction", "--data", data)
}

type toolError struct {
	op     string
	detail string
	err    error
}

func (e *toolError) Error() string {
	if e.detail != "" {
		return "tgctl " + e.op + ": " + e.detail
	}
	return "tgctl " + e.op + ": " + e.err.Error()
}

// --- lifecycle ------------------------------------------------------------------------

func main() {
	if handled, code := handleArgs(os.Args[1:], os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}

	log.SetPrefix("tgctl-claude-channel: ")
	log.SetFlags(0)
	log.SetOutput(redactingWriter{os.Stderr})

	cfg := loadConfig()
	setLiveToken(cfg.BotToken)
	setupLogging(cfg.StateDir)
	keyringBotID := ""
	if cfg.BotToken == "" {
		probeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		st, err := keyringAuthStatus(probeCtx, cfg)
		cancel()
		if err != nil {
			log.Fatal("TGCTL_TOKEN is not set and tgctl keyring auth is unavailable: ", err)
		}
		log.Printf("auth: tgctl keyring (bot %s, profile %s)", st.Bot, st.Profile)
		keyringBotID = st.BotID
	}
	cfg.PIDIdentity = pidIdentity(cfg.BotToken, keyringBotID)

	tg := tgctlTransport{bin: cfg.TgctlBin, token: cfg.BotToken}
	ackVal, ackSet := os.LookupEnv("TGCTL_CHANNEL_ACK_REACTION")
	srv := &server{
		out:     newOut(os.Stdout),
		tg:      tg,
		typing:  newTypingManager(tg),
		busy:    newBusyNotifier(tg, cfg.BusyDelay, cfg.BusyText),
		store:   newAccessStore(cfg.StateDir, cfg.AllowSeed, ackVal, ackSet),
		perms:   newPermissionManager(),
		cfg:     cfg,
		botUser: fetchBotUsername(tg),
		cmdHook: loadCommandHook(cfg.CommandHandler),
	}
	srv.store.ensureSeed() // materialize access.json so the operator can edit it
	if srv.cmdHook != nil {
		go srv.cmdHook.registerCommands(tg) // publish the Telegram command menu
	}

	ctx, cancel := context.WithCancel(context.Background())
	srv.onPrimary = func() {
		pidMu.Lock()
		defer pidMu.Unlock()
		if ctx.Err() != nil {
			return // shutdown already removed the PID file; do not leave a new one behind
		}
		writePID(cfg.StateDir, cfg.PIDIdentity)
		go srv.runInject()
	}
	installShutdown(cfg, cancel)
	go watchdog(cfg, cancel)

	go func() {
		if err := srv.runInbound(ctx); err != nil && ctx.Err() == nil {
			log.Printf("inbound stopped: %v", err)
		}
	}()

	// Blocks until Claude Code closes the MCP pipe (stdin EOF). Then clean up so we
	// don't leave a poller holding the bot token (a 409 for the next session).
	reason := "stdin EOF from Claude Code"
	if err := srv.serve(os.Stdin); err != io.EOF {
		reason = fmt.Sprintf("stdin read error from Claude Code: %v", err)
	}
	shutdown(cfg, cancel, reason)
}

const usage = "Usage: tgctl-claude-channel [--version|-v|version|--help|-h]\n\nWith no arguments, start the Claude Code channel over MCP stdio.\n"

func handleArgs(args []string, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) == 0 {
		return false, 0
	}
	if len(args) == 1 {
		switch args[0] {
		case "--version", "-v", "version":
			_, _ = fmt.Fprintln(stdout, "tgctl-claude-channel", version)
			return true, 0
		case "--help", "-h":
			_, _ = io.WriteString(stdout, usage)
			return true, 0
		}
	}
	_, _ = io.WriteString(stderr, usage)
	return true, 2
}

func installShutdown(cfg Config, cancel context.CancelFunc) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	names := map[os.Signal]string{
		syscall.SIGTERM: "SIGTERM",
		syscall.SIGINT:  "SIGINT",
		syscall.SIGHUP:  "SIGHUP",
	}
	go func() {
		received := <-sig
		shutdown(cfg, cancel, "signal received: "+names[received])
	}()
}

// watchdog self-terminates if we're orphaned (parent chain severed by a crash), so a
// dead session never leaves us polling forever.
func watchdog(cfg Config, cancel context.CancelFunc) {
	boot := os.Getppid()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for range t.C {
		if parent := os.Getppid(); parent != boot {
			shutdown(cfg, cancel, fmt.Sprintf("orphaned: parent changed ppid=%d→%d", boot, parent))
			return
		}
	}
}

var (
	shutdownOnce = make(chan struct{}, 1)
	pidMu        sync.Mutex // orders the poller's PID write against its removal on shutdown
)

func shutdown(cfg Config, cancel context.CancelFunc, reason string) {
	select {
	case shutdownOnce <- struct{}{}:
	default:
		return // already shutting down
	}
	log.Printf("shutting down: %s", reason)
	cancel() // cancels the poll context → kills the in-flight tgctl subprocess
	pidMu.Lock()
	removePID(cfg.StateDir, cfg.PIDIdentity)
	pidMu.Unlock()
	// Give the cancelled subprocess a moment to die, then exit.
	go func() { time.Sleep(time.Second); os.Exit(0) }()
	os.Exit(0)
}

// fetchBotUsername resolves the bot's @username (needed for group mention detection).
// Best-effort — an empty result just means group-mention matching falls back to
// text_mention / reply-to-bot / configured patterns.
func fetchBotUsername(tg transport) string {
	out, err := tg.cmd("bot", "info", "-o", "json")
	if err != nil {
		return ""
	}
	var me struct {
		Username string `json:"username"`
	}
	if json.Unmarshal([]byte(out), &me) != nil {
		return ""
	}
	return me.Username
}
