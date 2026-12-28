package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestResolvePIDFile(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		token string
		name  string
	}{
		{"111:secretA", "bot-111.pid"},
		{"222:secretB", "bot-222.pid"},
		{" 111:rotated ", "bot-111.pid"},
		{"", "bot.pid"},
		{"malformed", "bot.pid"},
	} {
		if got := resolvePIDFile(dir, botIDFromToken(tc.token)); got != filepath.Join(dir, tc.name) {
			t.Errorf("resolvePIDFile(%q) = %q, want %s", tc.token, got, tc.name)
		}
	}
}

func TestRemovePID_OnlyOwner(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		removed bool
	}{
		{"owned", strconv.Itoa(os.Getpid()), true},
		{"replaced", "424242", false},
		{"invalid", "bad", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			own := resolvePIDFile(dir, "111")
			other := resolvePIDFile(dir, "222")
			legacy := resolvePIDFile(dir, "")
			for _, path := range []string{own, other, legacy} {
				if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			removePID(dir, "111")
			_, err := os.Stat(own)
			if os.IsNotExist(err) != tc.removed {
				t.Fatalf("own PID file removed = %v, want %v (err=%v)", os.IsNotExist(err), tc.removed, err)
			}
			for _, path := range []string{other, legacy} {
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("removed another bot's PID file: %v", err)
				}
			}
		})
	}
}

func TestPIDIdentity(t *testing.T) {
	for _, tc := range []struct{ token, keyringBotID, want string }{
		{"111:secret", "", "111"},
		{"111:secret", "222", "111"}, // a token always wins over the keyring
		{"", "8673889070", "8673889070"},
		{"", "@jjuanrivvera_bot", ""}, // a display name is never an identity
		{"", "../../etc", ""},
		{"", "", ""},
	} {
		if got := pidIdentity(tc.token, tc.keyringBotID); got != tc.want {
			t.Errorf("pidIdentity(%q, %q) = %q, want %q", tc.token, tc.keyringBotID, got, tc.want)
		}
	}
}
