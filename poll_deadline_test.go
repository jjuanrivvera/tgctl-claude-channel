package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// hangingTgctl writes a stand-in tgctl that never answers, and leaves a grandchild
// holding stdout like a real wedged long-poll after a network cut.
func hangingTgctl(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tgctl")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGetUpdates_HungTgctlIsKilledAtDeadline(t *testing.T) {
	old := pollDeadline
	pollDeadline = 300 * time.Millisecond
	defer func() { pollDeadline = old }()

	cfg := Config{TgctlBin: hangingTgctl(t, "sleep 300 & sleep 300")}
	start := time.Now()
	_, err := getUpdates(context.Background(), cfg, 1)
	if err == nil {
		t.Fatal("a hung tgctl must surface as an error, not block")
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("poll cycle took %v; the hard deadline did not fire", el)
	}
}

func TestRunInbound_RecoversAfterHang(t *testing.T) {
	old := pollDeadline
	pollDeadline = 300 * time.Millisecond
	defer func() { pollDeadline = old }()

	marker := filepath.Join(t.TempDir(), "calls")
	// First call hangs; later calls answer an empty batch.
	body := `if [ ! -e ` + marker + ` ]; then touch ` + marker + `; sleep 300 & sleep 300; else echo '[]'; sleep 0.1; fi`
	s, _, _ := newTestServer(t, "1")
	s.cfg.TgctlBin = hangingTgctl(t, body)
	s.cfg.OffsetFile = filepath.Join(t.TempDir(), "off")
	oldB, oldS := pollBackoffMax, startupCallDeadline
	defer func() { pollBackoffMax, startupCallDeadline = oldB, oldS }()
	pollBackoffMax = 50 * time.Millisecond
	startupCallDeadline = 300 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cycles := make(chan struct{}, 8)
	s.onPollCycle = func() { cycles <- struct{}{} }
	go func() { _ = s.runInbound(ctx) }()
	select {
	case <-cycles:
	case <-time.After(3 * time.Second):
		t.Fatal("poller never completed a cycle after the hung call")
	}
}
