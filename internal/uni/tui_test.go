// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newTestCompactTUI(chinese, color bool) *compactTUI {
	msgs := compactMessagesForLocale(chinese)
	t := &compactTUI{
		color:        color,
		messages:     msgs,
		backendLabel: "n2",
		terminalSize: terminalSize{rows: 24, cols: 100},
		logs:         newCompactRing(128),
		showSidebar:  true,
		dirty:        true,
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	t.tasks = []*compactTask{
		{key: "Graph", label: msgs.taskLabels["Graph"], logs: newCompactRing(128)},
		{key: "Main", label: msgs.taskLabels["Main"], logs: newCompactRing(128)},
	}
	return t
}

func TestParseCompactProgressAndSoongLine(t *testing.T) {
	pct, done, total, ok, eta, desc := parseSoongLine("[ 63% 12640/20030 5m12s remaining] //frameworks/base:framework")
	if !ok || pct != 63 || done != 12640 || total != 20030 || eta != "5m12s" || desc != "//frameworks/base:framework" {
		t.Fatalf("unexpected parse: pct=%d done=%d total=%d ok=%t eta=%q desc=%q", pct, done, total, ok, eta, desc)
	}
	pct, done, total, ok = parseCompactProgress("[100% 1/1] bootstrap blueprint")
	if !ok || pct != 100 || done != 1 || total != 1 {
		t.Fatalf("unexpected compact parse: %d %d/%d %t", pct, done, total, ok)
	}
	if _, _, _, ok := parseCompactProgress("plain log line"); ok {
		t.Fatal("non-progress line matched as progress")
	}
}

func TestSanitizeCompactLineStripsANSIAndControlChars(t *testing.T) {
	raw := "\x1b[1;32mhello\x1b[0m\t\x07world\r  "
	if got := sanitizeCompactLine(raw); got != "hello  world" {
		t.Fatalf("sanitizeCompactLine = %q, want %q", got, "hello  world")
	}
}

func TestSplitLayoutCleanNativeSymbolsAndColors(t *testing.T) {
	tui := newTestCompactTUI(false, true)
	tui.phaseStarted("graph-analysis", 18)
	tui.consume("[100% 1/1] bootstrap blueprint")
	tui.phaseFinished("graph-analysis", nil)
	tui.phaseStarted("ninja", 18)
	tui.consume("uni: starting build")
	tui.consume("[ 42% 42/100 1m20s remaining] compile framework.cc")
	tui.updateTelemetry(TelemetrySample{
		CPUPercent:      72,
		Load:            loadSnapshot{one: "12.4"},
		MemoryTotal:     32 * gibibyte,
		MemoryAvailable: 14 * gibibyte,
		SwapTotal:       50 * gibibyte,
		SwapFree:        48 * gibibyte,
		DiskAvailable:   173 * gibibyte,
		ClangCXX:        12,
		Rustc:           2,
		R8:              1,
	})

	frame := tui.frame(true)
	if strings.Contains(frame, "\x1b[48;") {
		t.Fatalf("TUI must not paint background fills:\n%s", frame)
	}
	// Verify green dot + colored text for completed task, bright blue log prefix, white counter, and AGY orange bar.
	if !strings.Contains(frame, ansiGreen+"●"+ansiReset+" "+ansiYellow+"Graph"+ansiReset) {
		t.Fatalf("expected green dot + colored label for completed phase:\n%s", frame)
	}
	if !strings.Contains(frame, ansiBrightBlue+"[ 42% 42/100 1m20s remaining]"+ansiReset) {
		t.Fatalf("expected light blue progress bracket in log pane:\n%s", frame)
	}
	if !strings.Contains(frame, ansiBrightWhite+"42/100"+ansiReset) {
		t.Fatalf("expected bright white build counter in status bar:\n%s", frame)
	}
	if !strings.Contains(frame, ansiOrange+"#####") || !strings.Contains(frame, ansiBrightWhite+"───") {
		t.Fatalf("expected AGY orange progress bar fill with pure bright white remaining track:\n%s", frame)
	}
	if !strings.Contains(frame, ansiBrightWhite+"|"+ansiReset) {
		t.Fatalf("expected white classic spinner:\n%s", frame)
	}
	if progressPercentColor(10) == progressPercentColor(15) || progressPercentColor(50) == progressPercentColor(98) {
		t.Fatal("progress percentage color should change smoothly per percentage point")
	}
	if usageHeatColor(0.10) == usageHeatColor(0.20) || usageHeatColor(0.50) == usageHeatColor(0.95) {
		t.Fatal("usage heat color should change smoothly across usage percentages")
	}
	if elapsedTempColor(0) == elapsedTempColor(45*time.Second) || elapsedTempColor(45*time.Second) == elapsedTempColor(3*time.Minute) {
		t.Fatal("elapsed wait temperature color should transition smoothly with duration")
	}
	if !strings.Contains(frame, ansiYellow+"1m20s left"+ansiReset) {
		t.Fatalf("expected yellow ETA in status bar:\n%s", frame)
	}
	if !strings.Contains(frame, ansiDim+" ↑↓ scroll   Tab phase   Ctrl+S sidebar   Ctrl+P copy   Ctrl+C stop"+ansiReset) {
		t.Fatalf("expected uniform dim gray-white footer:\n%s", frame)
	}
	frameLines := strings.Split(frame, "\n")
	if frameLines[0] != "" || frameLines[len(frameLines)-3] != "" {
		t.Fatalf("expected top and bottom breathing rows around split divider:\n%s", frame)
	}

	plain := sanitizeCompactLine(frame)
	// Usage rows must be sorted by value length ascending: 173.0G (6) -> 18 (n2) (7) -> ... -> 18.0G/32.0G (11).
	diskIdx := strings.Index(plain, "173.0G")
	jobsIdx := strings.Index(plain, "18 (n2)")
	ramIdx := strings.Index(plain, "18.0G/32.0G")
	if !(diskIdx > 0 && diskIdx < jobsIdx && jobsIdx < ramIdx) {
		t.Fatalf("usage rows are not sorted by value length ascending (with parenthesized backend):\n%s", plain)
	}
	for _, forbidden := range []string{"·", "✓", "⠋", "Active", "进行中", "uni ·", "⎿", "42/100 |", "scroll  |"} {
		if strings.Contains(plain, forbidden) {
			t.Errorf("frame must not contain %q:\n%s", forbidden, plain)
		}
	}
	for _, want := range []string{
		"uni: starting build",
		"[ 42% 42/100 1m20s remaining] compile framework.cc",
		"│",
		"Phases",
		"● Graph",
		"| Main",
		"Usage",
		"72% (12.4)",
		"Compilers",
		"C++ 12",
		"Rust 2",
		"R8 1",
		"42%  42/100 / 1m20s left",
		"#####",
		"↑↓ scroll   Tab phase   Ctrl+S sidebar   Ctrl+P copy   Ctrl+C stop",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("frame missing %q:\n%s", want, plain)
		}
	}
}

func TestSplitTUITogglesSidebarCopyScrollAndLocale(t *testing.T) {
	tui := newTestCompactTUI(true, false)
	tui.phaseStarted("ninja", 12)
	for i := 0; i < 40; i++ {
		tui.consume("log line entry")
	}

	frame := tui.frame(true)
	if !strings.Contains(frame, "│") || !strings.Contains(frame, "阶段") || !strings.Contains(frame, "占用") {
		t.Fatalf("expected split layout with Chinese sidebar:\n%s", frame)
	}
	if strings.Contains(frame, "编译器") || strings.Contains(frame, "空闲") {
		t.Fatalf("idle compiler section should be hidden when all counts are zero:\n%s", frame)
	}

	// Ctrl+S hides the right sidebar for full-width logs.
	tui.handleInput([]byte{0x13})
	frame = tui.frame(true)
	if strings.Contains(frame, "│") {
		t.Fatalf("Ctrl+S did not hide sidebar:\n%s", frame)
	}

	// Arrow up scrolls logs upward and shows space-separated scroll indicator.
	tui.handleInput([]byte{0x1b, '[', 'A'})
	frame = tui.frame(true)
	if tui.scrollOffset != 1 || !strings.Contains(frame, "+1   ↑↓") {
		t.Fatalf("scroll offset did not update: offset=%d frame:\n%s", tui.scrollOffset, frame)
	}

	// Ctrl+P enters log-only copy mode (hides sidebar and progress bar).
	tui.handleInput([]byte{0x10})
	frame = tui.frame(true)
	if !strings.Contains(frame, "纯日志复制模式") || strings.Contains(frame, "│") || strings.Contains(frame, "阶段") {
		t.Fatalf("Ctrl+P did not switch to log-only copy mode:\n%s", frame)
	}

	// Ctrl+C triggers interrupt callback.
	interrupted := false
	tui.interrupt = func() { interrupted = true }
	tui.handleInput([]byte{0x03})
	if !interrupted {
		t.Fatal("Ctrl+C did not trigger interrupt")
	}
}

func TestCompactTUISummaryUsesColoredDots(t *testing.T) {
	tui := newTestCompactTUI(false, true)
	tui.phaseStarted("graph-analysis", 8)
	tui.phaseFinished("graph-analysis", nil)
	tui.phaseStarted("ninja", 16)
	tui.finish(errors.New("build failed"))

	lines := tui.summaryLines()
	if len(lines) != 2 {
		t.Fatalf("summaryLines = %v, want 2 entries", lines)
	}
	if !strings.Contains(lines[0], ansiGreen+"●"+ansiReset) || !strings.Contains(lines[0], ansiYellow+"Graph"+ansiReset) {
		t.Fatalf("unexpected success summary line: %q", lines[0])
	}
	if !strings.Contains(lines[1], ansiRed+"●"+ansiReset) || !strings.Contains(lines[1], ansiRed+"Main"+ansiReset) {
		t.Fatalf("unexpected failure summary line: %q", lines[1])
	}
}

func TestShouldUseCompactTUI(t *testing.T) {
	if !shouldUseCompactTUI(Options{}, true, true, "xterm-256color") {
		t.Fatal("interactive terminal should enable TUI")
	}
	if shouldUseCompactTUI(Options{}, false, true, "xterm-256color") {
		t.Fatal("non-TTY stdin should disable TUI")
	}
	if shouldUseCompactTUI(Options{}, true, true, "dumb") {
		t.Fatal("dumb terminal should disable TUI")
	}
	for name, opts := range map[string]Options{
		"tui_off":       {TUIDisabled: true},
		"show_commands": {ShowCommands: true},
		"plan":          {Plan: true},
		"clean_logs":    {CleanLogs: true},
		"init_keys":     {InitSigningKeys: "keys"},
	} {
		t.Run(name, func(t *testing.T) {
			if shouldUseCompactTUI(opts, true, true, "xterm-256color") {
				t.Fatalf("TUI should be disabled for %s", name)
			}
		})
	}
}

func TestOutputLogPathSortsByTimestamp(t *testing.T) {
	first := outputLogPath("/tmp/out", time.Date(2026, 12, 8, 1, 0, 0, 1, time.UTC))
	second := outputLogPath("/tmp/out", time.Date(2026, 12, 8, 1, 0, 1, 0, time.UTC))
	if !(first < second) {
		t.Fatalf("expected chronological sort: %q < %q", first, second)
	}
}

func TestCaptureCompactOutputPreservesRawBytes(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "out.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	tui := newTestCompactTUI(false, false)
	tui.phaseStarted("ninja", 4)

	payload := "[ 50% 1/2] compile a.cc\nline two\n"
	go func() {
		_, _ = writer.WriteString(payload)
		_ = writer.Close()
	}()

	if err := captureCompactOutput(reader, logFile, tui); err != nil {
		t.Fatal(err)
	}
	_ = logFile.Close()
	_ = reader.Close()

	saved, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, []byte(payload)) {
		t.Fatalf("saved log = %q, want %q", saved, payload)
	}
	if tui.active.percent != 50 || tui.active.done != 1 || tui.active.total != 2 {
		t.Fatalf("TUI did not parse captured progress: %+v", tui.active)
	}
}

func TestWaitCompactCaptureTimesOutWhenWriterLeaks(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	tui := newTestCompactTUI(false, false)
	done := make(chan error, 1)
	go func() {
		done <- captureCompactOutput(reader, nil, tui)
	}()
	if err := waitCompactCapture(done, reader, 20*time.Millisecond); err == nil {
		t.Fatal("expected timeout error when pipe stays open")
	}
}

func TestDefaultTUIUsesEnglishAndRespectsTUIOption(t *testing.T) {
	t.Setenv("LANG", "zh_CN.UTF-8")
	def := newCompactTUI(nil, nil)
	if def.messages.phases != "Phases" || def.messages.system != "Usage" {
		t.Fatalf("default TUI must be English regardless of LANG, got %+v", def.messages)
	}
	zh := newCompactTUIWithOptions(nil, nil, Options{TUILang: "zh", TUINoSidebar: true})
	if zh.messages.phases != "阶段" || zh.messages.system != "占用" || zh.showSidebar {
		t.Fatalf("--tui=zh,no-sidebar was not applied: phases=%q sidebar=%t", zh.messages.phases, zh.showSidebar)
	}
}

func TestMouseSelectionOnlyCopiesLogPaneAndBlocksOtherRegions(t *testing.T) {
	tui := newTestCompactTUI(false, false)
	tui.phaseStarted("ninja", 18)
	tui.consume("alpha log line")
	tui.consume("beta log line")
	_ = tui.frame(true) // populate logTopRow/logWidth/lastLogLines

	var copied []string
	tui.onCopy = func(text string) {
		copied = append(copied, text)
	}

	// Attempt to drag inside the right sidebar (col beyond logWidth): must copy nothing.
	sidebarCol := tui.logWidth + 6
	row1 := tui.logTopRow + 1 // 1-based cy = row1 + 1
	tui.handleInput([]byte("\x1b[<0;" + strconv.Itoa(sidebarCol) + ";" + strconv.Itoa(row1) + "M"))
	tui.handleInput([]byte("\x1b[<32;" + strconv.Itoa(sidebarCol+8) + ";" + strconv.Itoa(row1+1) + "M"))
	tui.handleInput([]byte("\x1b[<0;" + strconv.Itoa(sidebarCol+8) + ";" + strconv.Itoa(row1+1) + "m"))
	if len(copied) != 0 {
		t.Fatalf("sidebar drag unexpectedly copied text: %q", copied)
	}

	// Attempt to drag on the bottom status bar row: must copy nothing.
	statusRow := int(tui.terminalSize.rows) - 1
	tui.handleInput([]byte("\x1b[<0;2;" + strconv.Itoa(statusRow) + "M"))
	tui.handleInput([]byte("\x1b[<32;20;" + strconv.Itoa(statusRow) + "M"))
	tui.handleInput([]byte("\x1b[<0;20;" + strconv.Itoa(statusRow) + "m"))
	if len(copied) != 0 {
		t.Fatalf("status bar drag unexpectedly copied text: %q", copied)
	}

	// Drag inside the log pane and overshoot into the sidebar: must clamp to log text only.
	tui.handleInput([]byte("\x1b[<0;1;" + strconv.Itoa(tui.logTopRow+1) + "M"))
	tui.handleInput([]byte("\x1b[<32;" + strconv.Itoa(tui.logWidth+20) + ";" + strconv.Itoa(tui.logTopRow+2) + "M"))
	tui.handleInput([]byte("\x1b[<0;" + strconv.Itoa(tui.logWidth+20) + ";" + strconv.Itoa(tui.logTopRow+2) + "m"))
	if len(copied) != 1 {
		t.Fatalf("expected 1 copy event from log pane, got %d", len(copied))
	}
	want := "alpha log line\nbeta log line"
	if copied[0] != want {
		t.Fatalf("copied log text = %q, want %q", copied[0], want)
	}

	// Double-click on row 2 inside the log pane copies that full log line.
	cy := strconv.Itoa(tui.logTopRow + 2)
	tui.handleInput([]byte("\x1b[<0;3;" + cy + "M\x1b[<0;3;" + cy + "m"))
	tui.handleInput([]byte("\x1b[<0;3;" + cy + "M\x1b[<0;3;" + cy + "m"))
	if len(copied) != 2 || copied[1] != "beta log line" {
		t.Fatalf("double-click copy = %q, want %q", copied, "beta log line")
	}
}

func TestInputLoopSurvivesIdleAndHandlesShortcuts(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	defer reader.Close()
	defer writer.Close()

	tui := newCompactTUI(reader, nil)
	tui.color = false
	tui.consume("line 1")
	tui.consume("line 2")
	_ = tui.frame(true)

	done := make(chan struct{})
	go func() {
		defer close(done)
		tui.inputLoop()
	}()

	// Wait longer than poll timeout (80ms) to ensure inputLoop stays alive across idle periods.
	time.Sleep(220 * time.Millisecond)

	// Send Ctrl+S (toggle sidebar off), Ctrl+P (toggle copy mode on), SS3 Up arrow, and CSI-u Ctrl+S (sidebar back on).
	if _, err := writer.Write([]byte{0x13, 0x10}); err != nil {
		t.Fatalf("write Ctrl+S/Ctrl+P: %v", err)
	}
	if _, err := writer.Write([]byte("\x1bOA\x1b[115;5u")); err != nil {
		t.Fatalf("write SS3 Up and CSI-u Ctrl+S: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		tui.mu.Lock()
		ok := tui.showSidebar && tui.copyMode && tui.scrollOffset == 1
		tui.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tui.mu.Lock()
	gotSidebar, gotCopy, gotScroll := tui.showSidebar, tui.copyMode, tui.scrollOffset
	tui.mu.Unlock()
	if !gotSidebar || !gotCopy || gotScroll != 1 {
		t.Fatalf("inputLoop state after idle shortcuts = (sidebar=%t, copyMode=%t, scroll=%d), want (true, true, 1)",
			gotSidebar, gotCopy, gotScroll)
	}

	close(tui.stopCh)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("inputLoop did not exit after stopCh closed")
	}
}

func TestTabSwitchesPhasesAndLogs(t *testing.T) {
	tui := newTestCompactTUI(false, false)
	tui.phaseStarted("graph-analysis", 18)
	tui.consume("graph only line")
	tui.phaseFinished("graph-analysis", nil)

	tui.phaseStarted("ninja", 18)
	tui.consume("main only line")

	// Auto-follows active Main phase.
	mainFrame := tui.frame(true)
	if !strings.Contains(mainFrame, "main only line") || strings.Contains(mainFrame, "graph only line") {
		t.Fatalf("expected Main phase logs by default:\n%s", mainFrame)
	}
	if !strings.Contains(mainFrame, "-> | Main") || !strings.Contains(mainFrame, "   ● Graph") {
		t.Fatalf("expected '-> | Main' selected and '   ● Graph' unselected:\n%s", mainFrame)
	}

	// Tab switches to Graph phase and shows Graph logs.
	tui.handleInput([]byte{0x09})
	graphFrame := tui.frame(true)
	if !strings.Contains(graphFrame, "graph only line") || strings.Contains(graphFrame, "main only line") {
		t.Fatalf("expected Graph phase logs after Tab:\n%s", graphFrame)
	}
	if !strings.Contains(graphFrame, "-> ● Graph") || !strings.Contains(graphFrame, "   | Main") {
		t.Fatalf("expected '-> ● Graph' selected and '   | Main' unselected:\n%s", graphFrame)
	}

	// Shift+Tab cycles back to Main phase.
	tui.handleInput([]byte("\x1b[Z"))
	backFrame := tui.frame(true)
	if !strings.Contains(backFrame, "main only line") {
		t.Fatalf("expected Main phase logs after Shift+Tab:\n%s", backFrame)
	}
}
