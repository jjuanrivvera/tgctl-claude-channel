package main

import (
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// resolvePIDFile keys the PID file by bot identity (see pidIdentity), falling back to
// the legacy shared bot.pid only when no identity could be established.
func resolvePIDFile(stateDir, id string) string {
	if id != "" {
		return filepath.Join(stateDir, "bot-"+id+".pid")
	}
	return filepath.Join(stateDir, "bot.pid")
}

// pidIdentity names the bot this instance polls: the numeric id from the token, or under
// keyring auth (no token in the environment) the bot_id `tgctl auth status` reported. The
// Hub runs on the keyring, so without this it would lose the one-consumer guarantee. The
// display name is not used: it is not unique, and the id keeps both modes on one file name.
func pidIdentity(token, keyringBotID string) string {
	if id := botIDFromToken(token); id != "" {
		return id
	}
	if _, err := strconv.ParseUint(keyringBotID, 10, 64); err != nil {
		return "" // never let an unexpected value become a path component
	}
	return keyringBotID
}

// writePID records which process is polling this bot, for whoever reads the logs. It never signals
// the previous PID: the flock on the cursor file already guarantees one getUpdates consumer, and
// killing the recorded poller let any nested `claude` that loaded this channel silence the live one.
func writePID(stateDir, id string) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		log.Printf("create PID directory: %v", err)
		return
	}
	if err := os.WriteFile(resolvePIDFile(stateDir, id), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		log.Printf("write PID file: %v", err)
	}
}

func readPID(stateDir, id string) string {
	b, err := os.ReadFile(resolvePIDFile(stateDir, id))
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(b))
}

func removePID(stateDir, id string) {
	pidFile := resolvePIDFile(stateDir, id)
	if b, err := os.ReadFile(pidFile); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid == os.Getpid() {
			if err := os.Remove(pidFile); err != nil {
				log.Printf("remove PID file: %v", err)
			}
		}
	}
}
