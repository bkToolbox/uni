// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func TestActionStatusServerLifecycleAndRendering(t *testing.T) {
	tui := newTestCompactTUI(false, true)
	tui.phaseStarted("ninja", 18)
	tui.consume("[ 42% 42/100 1m20s remaining] //frameworks/base:framework")

	server, err := startActionStatusServer(tui)
	if err != nil {
		t.Fatalf("startActionStatusServer() error = %v", err)
	}
	sockPath := server.socketPath()
	defer server.close()

	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Dial(%s) error = %v", sockPath, err)
	}
	enc := json.NewEncoder(conn)
	now := time.Now()
	if err := enc.Encode(actionStatusEvent{
		Type:            "action_start",
		ID:              10,
		Description:     "clang++ short_task.cc",
		StartedUnixNano: now.Add(-5 * time.Second).UnixNano(),
		Total:           100,
	}); err != nil {
		t.Fatalf("encode start 10: %v", err)
	}
	if err := enc.Encode(actionStatusEvent{
		Type:            "action_start",
		ID:              11,
		Description:     "r8 long_task.jar",
		StartedUnixNano: now.Add(-190 * time.Second).UnixNano(),
		Total:           100,
	}); err != nil {
		t.Fatalf("encode start 11: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tui.mu.Lock()
		n := len(tui.actions)
		tui.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	frame := tui.frame(true)
	if strings.Contains(frame, "\x1b[48;") {
		t.Fatalf("running action pane must not emit background fills:\n%s", frame)
	}
	plain := sanitizeCompactLine(frame)
	longIdx := strings.Index(plain, "r8 long_task.jar")
	shortIdx := strings.Index(plain, "clang++ short_task.cc")
	if !(longIdx > 0 && shortIdx > longIdx) {
		t.Fatalf("running actions should be ordered oldest-first:\n%s", plain)
	}
	if !strings.Contains(plain, " ╭─ ") || !strings.Contains(plain, " ╰─ ") {
		t.Fatalf("expected rounded left hook (╭─ / ╰─) around running actions:\n%s", plain)
	}
	// Verify mm:ss duration uses elapsedTempColor and description remains uncolored.
	if !strings.Contains(frame, elapsedTempColor(190*time.Second)+" 3:10"+ansiReset+"  r8 long_task.jar") &&
		!strings.Contains(frame, elapsedTempColor(191*time.Second)+" 3:11"+ansiReset+"  r8 long_task.jar") {
		t.Fatalf("expected elapsedTempColor strictly on mm:ss for long action:\n%s", frame)
	}
	// Verify ETA stays yellow (not elapsedTempColor).
	if !strings.Contains(frame, ansiYellow+"1m20s left"+ansiReset) {
		t.Fatalf("status bar ETA should remain yellow:\n%s", frame)
	}

	// Finish action 10, then disconnect to verify remaining action 11 is cleaned up.
	if err := enc.Encode(actionStatusEvent{Type: "action_finish", ID: 10, Total: 100, Finished: 43}); err != nil {
		t.Fatalf("encode finish 10: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tui.mu.Lock()
		n := len(tui.actions)
		tui.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = conn.Close()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tui.mu.Lock()
		n := len(tui.actions)
		tui.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	tui.mu.Lock()
	remaining := len(tui.actions)
	tui.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 running actions after disconnect, got %d", remaining)
	}

	server.close()
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected socket path %s to be removed on close", sockPath)
	}
}
