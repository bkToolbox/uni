// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	compactTUIRingCapacity    = 4000
	compactTUICaptureTimeout  = 5 * time.Second
	compactTUIRefreshInterval = 85 * time.Millisecond
	compactSpinnerStepTicks   = 1 // 85ms per frame (~11.8 fps), smooth 10-frame braille cadence
	compactMinSplitWidth      = 72
	compactSidebarMinWidth    = 26
	compactSidebarMaxWidth    = 34
)

// Terminal-native SGR styling plus 256-color warm orange-to-red ramp (no background fills).
const (
	ansiReset         = "\x1b[0m"
	ansiBold          = "\x1b[1m"
	ansiDim           = "\x1b[2m"
	ansiReverse       = "\x1b[7m"
	ansiRed           = "\x1b[31m"
	ansiGreen         = "\x1b[32m"
	ansiYellow        = "\x1b[33m"
	ansiBlue          = "\x1b[34m"
	ansiMagenta       = "\x1b[35m"
	ansiCyan          = "\x1b[36m"
	ansiWhite         = "\x1b[37m"
	ansiBrightBlue    = "\x1b[94m"
	ansiBrightMagenta = "\x1b[95m"
	ansiBrightWhite   = "\x1b[97m"
	ansiOrange        = "\x1b[38;5;216m"

	mouseEnableSeq  = "\x1b[?1000h\x1b[?1002h\x1b[?1006h"
	mouseDisableSeq = "\x1b[?1006l\x1b[?1002l\x1b[?1000l"
)

func lerpChannel(a, b int, t float64) int {
	if t <= 0 {
		return a
	}
	if t >= 1 {
		return b
	}
	return int(float64(a) + float64(b-a)*t + 0.5)
}

func rgbForeground(r, g, b int) string {
	return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", r, g, b)
}

type rgbStop struct {
	pos     float64
	r, g, b int
}

func sampleRGBRamp(ratio float64, stops []rgbStop) string {
	if ratio <= stops[0].pos {
		s := stops[0]
		return rgbForeground(s.r, s.g, s.b)
	}
	last := stops[len(stops)-1]
	if ratio >= last.pos {
		return rgbForeground(last.r, last.g, last.b)
	}
	for i := 0; i < len(stops)-1; i++ {
		a, b := stops[i], stops[i+1]
		if ratio >= a.pos && ratio <= b.pos {
			t := (ratio - a.pos) / (b.pos - a.pos)
			return rgbForeground(
				lerpChannel(a.r, b.r, t),
				lerpChannel(a.g, b.g, t),
				lerpChannel(a.b, b.b, t),
			)
		}
	}
	return rgbForeground(last.r, last.g, last.b)
}

var (
	// 0% soft white -> 50% pale apricot -> 100% warm orange (1% precision).
	progressRampStops = []rgbStop{
		{0.00, 240, 238, 244},
		{0.50, 246, 198, 152},
		{1.00, 242, 138, 72},
	}
	// 0% pale peach-orange -> 50% warm orange -> 75% deep orange -> 100% soft red.
	usageHeatStops = []rgbStop{
		{0.00, 248, 214, 178},
		{0.50, 244, 172, 118},
		{0.75, 238, 126, 86},
		{1.00, 228, 78, 78},
	}
	// Elapsed/wait time temperature ramp (0s -> 3m+): soft white -> warm yellow ->
	// warm orange -> toned-down muted coral-red (intentionally softened vs harsh red).
	elapsedTempStops = []rgbStop{
		{0.00, 238, 236, 242},
		{0.18, 244, 216, 152},
		{0.55, 242, 168, 116},
		{1.00, 224, 112, 108},
	}
)

const elapsedTempMaxDuration = 3 * time.Minute

// elapsedTempColor maps wait/elapsed duration to a smooth white->yellow->orange->muted-red ramp.
func elapsedTempColor(d time.Duration) string {
	if d <= 0 {
		return sampleRGBRamp(0, elapsedTempStops)
	}
	ratio := float64(d) / float64(elapsedTempMaxDuration)
	if ratio > 1 {
		ratio = 1
	}
	return sampleRGBRamp(ratio, elapsedTempStops)
}

// progressPercentColor warms continuously per percentage point toward orange.
func progressPercentColor(percent int) string {
	clamped := min(max(percent, 0), 100)
	return sampleRGBRamp(float64(clamped)/100.0, progressRampStops)
}

// usageHeatColor transitions continuously from light orange to red by usage ratio.
func usageHeatColor(ratio float64) string {
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	return sampleRGBRamp(ratio, usageHeatStops)
}

var (
	spinnerFrames      = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	ansiEscapePattern  = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
	soongProgressRegex = regexp.MustCompile(`^\[\s*(\d+)%\s+(\d+)/(\d+)(?:\s+([^\]]+?)\s+remaining)?\]\s*(.*)$`)
)

type compactTaskStatus uint8

const (
	compactTaskPending compactTaskStatus = iota
	compactTaskRunning
	compactTaskDone
	compactTaskFailed
)

type compactTask struct {
	key         string
	label       string
	status      compactTaskStatus
	jobs        int
	started     time.Time
	duration    time.Duration
	percent     int
	done        int
	total       int
	eta         string
	description string
	logs        compactRing
}

type compactRunningAction struct {
	connID      uint64
	id          uint64
	description string
	started     time.Time
}

type compactRing struct {
	items []string
	head  int
	count int
}

func newCompactRing(capacity int) compactRing {
	if capacity < 1 {
		capacity = 1
	}
	return compactRing{items: make([]string, capacity)}
}

func (r *compactRing) len() int {
	return r.count
}

func (r *compactRing) add(line string) {
	if len(r.items) == 0 {
		return
	}
	if r.count < len(r.items) {
		r.items[(r.head+r.count)%len(r.items)] = line
		r.count++
		return
	}
	r.items[r.head] = line
	r.head = (r.head + 1) % len(r.items)
}

func (r *compactRing) recent(limit int) []string {
	if limit <= 0 || r.count == 0 {
		return nil
	}
	if limit > r.count {
		limit = r.count
	}
	start := (r.head + r.count - limit) % len(r.items)
	out := make([]string, limit)
	for i := 0; i < limit; i++ {
		out[i] = r.items[(start+i)%len(r.items)]
	}
	return out
}

type compactMessages struct {
	taskLabels map[string]string
	phases     string
	system     string
	workers    string
	pending    string
	running    string
	done       string
	failed     string
	left       string
	cpu        string
	ram        string
	swap       string
	disk       string
	jobs       string
	idle       string
	scrollHint string
	phaseHint  string
	sideHint   string
	copyHint   string
	stopHint   string
	copyMode   string
	resumeHint string
	copiedHint string
	outputLog  string
	fallback   string
	logWarning string
}

func compactMessagesForLocale(chinese bool) compactMessages {
	if chinese {
		return compactMessages{
			taskLabels: map[string]string{"Graph": "构建图", "Main": "主构建"},
			phases:     "阶段",
			system:     "占用",
			workers:    "编译器",
			pending:    "等待",
			running:    "运行中",
			done:       "完成",
			failed:     "失败",
			left:       "剩余",
			cpu:        "CPU",
			ram:        "内存",
			swap:       "交换",
			disk:       "磁盘",
			jobs:       "并发",
			idle:       "空闲",
			scrollHint: "滚动",
			phaseHint:  "阶段",
			sideHint:   "侧栏",
			copyHint:   "复制",
			stopHint:   "停止",
			copyMode:   "纯日志复制模式",
			resumeHint: "返回",
			copiedHint: "已复制 %d 行日志",
			outputLog:  "uni: 完整输出日志: %s\n",
			fallback:   "uni: TUI 已禁用，回退普通输出: %v\n",
			logWarning: "uni: 输出日志警告: %v\n",
		}
	}
	return compactMessages{
		taskLabels: map[string]string{"Graph": "Graph", "Main": "Main"},
		phases:     "Phases",
		system:     "Usage",
		workers:    "Compilers",
		pending:    "pending",
		running:    "running",
		done:       "done",
		failed:     "failed",
		left:       "left",
		cpu:        "CPU",
		ram:        "RAM",
		swap:       "Swap",
		disk:       "Disk",
		jobs:       "Jobs",
		idle:       "idle",
		scrollHint: "scroll",
		phaseHint:  "phase",
		sideHint:   "sidebar",
		copyHint:   "copy",
		stopHint:   "stop",
		copyMode:   "log-only copy mode",
		resumeHint: "resume",
		copiedHint: "copied %d log line(s)",
		outputLog:  "uni: output log: %s\n",
		fallback:   "uni: TUI disabled; falling back to line output: %v\n",
		logWarning: "uni: output log warning: %v\n",
	}
}

func compactChineseLocale() bool {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		val := strings.TrimSpace(os.Getenv(key))
		if val == "" {
			continue
		}
		lower := strings.ToLower(val)
		if lower == "c" || lower == "posix" {
			return false
		}
		return strings.HasPrefix(lower, "zh")
	}
	return false
}

func compactColorEnabled(env []string) bool {
	if _, noColor := environmentValue(env, "NO_COLOR"); noColor {
		return false
	}
	term, _ := environmentValue(env, "TERM")
	return term != "" && term != "dumb"
}

type compactTUIContextKey struct{}

type compactTUI struct {
	mu       sync.Mutex
	renderMu sync.Mutex

	input    *os.File
	terminal *os.File

	color        bool
	messages     compactMessages
	backendLabel string
	terminalSize terminalSize

	tasks         []*compactTask
	active        *compactTask
	selectedTask  int
	manualPhase   bool
	logs          compactRing
	actions       []compactRunningAction
	statusSocket  string
	lastActionSec int64

	showSidebar  bool
	copyMode     bool
	scrollOffset int

	// Log-pane geometry and mouse selection state (only the log pane is selectable).
	logTopRow      int
	logRows        int
	logWidth       int
	lastLogLines   []string
	selActive      bool
	selDragging    bool
	selWasAtBottom bool
	selAnchorRow   int
	selAnchorCol   int
	selCursorRow   int
	selCursorCol   int
	lastClickRow   int
	lastClickAt    time.Time
	copyNotice     string
	copyNoticeEnd  time.Time
	onCopy         func(string)

	spinnerIdx int
	dirty      bool

	cpuPercent       float64
	cpuSampled       bool
	load             loadSnapshot
	memoryTotal      int64
	memoryAvailable  int64
	memoryUsed       int64
	swapTotal        int64
	swapFree         int64
	swapUsed         int64
	diskAvailable    int64
	diskAvailableSet bool
	hasSystemSampler bool

	clangCXX int
	clangC   int
	kotlinc  int
	javac    int
	rustc    int
	r8       int

	completion *buildCompletion

	interrupt func()
	stopCh    chan struct{}
	doneCh    chan struct{}
	stopOnce  sync.Once
}

func newCompactTUI(input, terminal *os.File) *compactTUI {
	return newCompactTUIWithOptions(input, terminal, Options{})
}

func newCompactTUIWithOptions(input, terminal *os.File, options Options) *compactTUI {
	chinese := options.TUILang == "zh"
	msgs := compactMessagesForLocale(chinese)
	env := os.Environ()
	backend := strings.TrimSpace(os.Getenv("SOONG_NINJA"))

	tui := &compactTUI{
		input:        input,
		terminal:     terminal,
		color:        compactColorEnabled(env),
		messages:     msgs,
		backendLabel: backend,
		terminalSize: compactTerminalSize(terminal),
		logs:         newCompactRing(compactTUIRingCapacity),
		showSidebar:  !options.TUINoSidebar,
		dirty:        true,
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	tui.tasks = []*compactTask{
		{key: "Graph", label: msgs.taskLabels["Graph"], logs: newCompactRing(compactTUIRingCapacity)},
		{key: "Main", label: msgs.taskLabels["Main"], logs: newCompactRing(compactTUIRingCapacity)},
	}
	if info, err := readMemInfo(); err == nil {
		tui.memoryTotal = info.Total
		tui.memoryAvailable = info.Available
		tui.memoryUsed = info.Used
		tui.swapTotal = info.SwapTotal
		tui.swapFree = info.SwapFree
		tui.swapUsed = info.SwapUsed
	}
	return tui
}

func withCompactTUI(ctx context.Context, tui *compactTUI) context.Context {
	return context.WithValue(ctx, compactTUIContextKey{}, tui)
}

func compactTUIFromContext(ctx context.Context) *compactTUI {
	if ctx == nil {
		return nil
	}
	tui, _ := ctx.Value(compactTUIContextKey{}).(*compactTUI)
	return tui
}

func compactTaskKey(phase string) string {
	lower := strings.ToLower(phase)
	if strings.Contains(lower, "graph") || strings.Contains(lower, "prepare") || strings.Contains(lower, "analysis") {
		return "Graph"
	}
	return "Main"
}

func (t *compactTUI) findTaskIndexLocked(key string) int {
	for i, task := range t.tasks {
		if task.key == key {
			return i
		}
	}
	return max(len(t.tasks)-1, 0)
}

func (t *compactTUI) findTaskLocked(key string) *compactTask {
	if len(t.tasks) == 0 {
		return nil
	}
	return t.tasks[t.findTaskIndexLocked(key)]
}

func (t *compactTUI) viewedTaskLocked() *compactTask {
	if len(t.tasks) == 0 {
		return nil
	}
	idx := min(max(t.selectedTask, 0), len(t.tasks)-1)
	return t.tasks[idx]
}

func (t *compactTUI) viewedLogsLocked() *compactRing {
	if task := t.viewedTaskLocked(); task != nil {
		return &task.logs
	}
	return &t.logs
}

func (t *compactTUI) phaseStarted(phase string, jobs int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	idx := t.findTaskIndexLocked(compactTaskKey(phase))
	task := t.tasks[idx]
	task.status = compactTaskRunning
	task.jobs = jobs
	task.started = time.Now()
	task.duration = 0
	t.active = task
	if !t.manualPhase {
		t.selectedTask = idx
		t.scrollOffset = 0
	}
	t.dirty = true
}

func (t *compactTUI) phaseFinished(phase string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	task := t.findTaskLocked(compactTaskKey(phase))
	if !task.started.IsZero() {
		task.duration = time.Since(task.started)
	}
	if err != nil {
		task.status = compactTaskFailed
	} else {
		task.status = compactTaskDone
		if task.total > 0 {
			task.done = task.total
			task.percent = 100
		}
		task.eta = ""
	}
	if t.active == task {
		t.active = nil
	}
	t.actions = nil
	t.dirty = true
}

func (t *compactTUI) statusSocketPath() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.statusSocket
}

func (t *compactTUI) handleActionEvent(ev actionStatusEvent, connID uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	switch ev.Type {
	case "action_start":
		started := time.Now()
		if ev.StartedUnixNano > 0 {
			started = time.Unix(0, ev.StartedUnixNano)
		}
		desc := strings.TrimSpace(sanitizeCompactLine(ev.Description))
		if desc == "" {
			desc = "action"
		}
		updated := false
		for i := range t.actions {
			if t.actions[i].connID == connID && t.actions[i].id == ev.ID {
				t.actions[i].description = desc
				t.actions[i].started = started
				updated = true
				break
			}
		}
		if !updated {
			t.actions = append(t.actions, compactRunningAction{
				connID:      connID,
				id:          ev.ID,
				description: desc,
				started:     started,
			})
		}
		sort.SliceStable(t.actions, func(i, j int) bool {
			return t.actions[i].started.Before(t.actions[j].started)
		})
		if ev.Total > 0 && t.active != nil {
			t.active.total = ev.Total
		}
		t.dirty = true
	case "action_finish":
		kept := t.actions[:0]
		for _, a := range t.actions {
			if a.connID == connID && a.id == ev.ID {
				continue
			}
			kept = append(kept, a)
		}
		t.actions = kept
		if ev.Total > 0 && t.active != nil {
			t.active.total = ev.Total
			if ev.Finished > 0 {
				done := min(ev.Finished, ev.Total)
				if done > t.active.done {
					t.active.done = done
					t.active.percent = done * 100 / ev.Total
				}
			}
		}
		t.dirty = true
	case "disconnect":
		if len(t.actions) == 0 {
			return
		}
		kept := t.actions[:0]
		for _, a := range t.actions {
			if a.connID == connID {
				continue
			}
			kept = append(kept, a)
		}
		t.actions = kept
		t.dirty = true
	}
}

func (t *compactTUI) updateParallelism(jobs int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active != nil && t.active.jobs != jobs {
		t.active.jobs = jobs
		t.dirty = true
	}
}

func (t *compactTUI) setBackendLabel(label string) {
	label = strings.TrimSpace(label)
	if label == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.backendLabel != label {
		t.backendLabel = label
		t.dirty = true
	}
}

func (t *compactTUI) updateSystemMetrics(m SystemMetrics) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m.CPUSampled && m.CPUPercent >= 0 {
		t.cpuPercent = m.CPUPercent
		t.cpuSampled = true
	}
	if m.LoadOK && m.Load.one != "" {
		t.load = m.Load
	}
	if m.MemoryOK {
		t.memoryTotal = m.MemoryTotal
		t.memoryAvailable = m.MemoryAvailable
		t.memoryUsed = m.MemoryUsed
		t.swapTotal = m.SwapTotal
		t.swapFree = m.SwapFree
		t.swapUsed = m.SwapUsed
	}
	if m.DiskAvailableSet {
		t.diskAvailable = m.DiskAvailable
		t.diskAvailableSet = true
	}
	t.dirty = true
}

func (t *compactTUI) updateTelemetry(sample TelemetrySample) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.hasSystemSampler {
		if sample.CPUSampled && sample.CPUPercent >= 0 {
			t.cpuPercent = sample.CPUPercent
			t.cpuSampled = true
		}
		if sample.Load.one != "" {
			t.load = sample.Load
		}
		if sample.MemoryTotal > 0 {
			t.memoryTotal = sample.MemoryTotal
			t.memoryAvailable = sample.MemoryAvailable
			t.memoryUsed = max(sample.MemoryTotal-sample.MemoryAvailable, 0)
		}
		if sample.SwapTotal > 0 {
			t.swapTotal = sample.SwapTotal
			t.swapFree = sample.SwapFree
			t.swapUsed = max(sample.SwapTotal-sample.SwapFree, 0)
		}
		if sample.DiskAvailable > 0 {
			t.diskAvailable = sample.DiskAvailable
			t.diskAvailableSet = true
		}
	}
	t.clangCXX = sample.ClangCXX
	t.clangC = sample.ClangC
	if t.clangCXX == 0 && t.clangC == 0 && sample.Clang > 0 {
		t.clangCXX = sample.Clang
	}
	t.kotlinc = sample.Kotlinc
	t.javac = sample.Javac
	t.rustc = sample.Rustc
	t.r8 = sample.R8
	t.dirty = true
}

func sanitizeCompactLine(line string) string {
	cleaned := ansiEscapePattern.ReplaceAllString(line, "")
	cleaned = strings.TrimRight(cleaned, "\r\n")
	if idx := strings.LastIndexByte(cleaned, '\r'); idx >= 0 {
		for idx >= 0 {
			tail := strings.TrimSpace(cleaned[idx+1:])
			if tail != "" {
				cleaned = cleaned[idx+1:]
				break
			}
			cleaned = cleaned[:idx]
			idx = strings.LastIndexByte(cleaned, '\r')
		}
	}
	cleaned = strings.ReplaceAll(cleaned, "\t", "  ")
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if !unicode.IsControl(r) {
			b.WriteRune(r)
		}
	}
	return strings.TrimRight(b.String(), " ")
}

func parseCompactProgress(line string) (percent, done, total int, ok bool) {
	pct, d, tot, matched, _, _ := parseSoongLine(line)
	return pct, d, tot, matched
}

func parseSoongLine(line string) (percent, done, total int, ok bool, eta, desc string) {
	plain := strings.TrimSpace(sanitizeCompactLine(line))
	m := soongProgressRegex.FindStringSubmatch(plain)
	if m == nil {
		return 0, 0, 0, false, "", ""
	}
	pct, err1 := strconv.Atoi(m[1])
	d, err2 := strconv.Atoi(m[2])
	tot, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil || tot <= 0 {
		return 0, 0, 0, false, "", ""
	}
	return pct, d, tot, true, strings.TrimSpace(m[4]), strings.TrimSpace(m[5])
}

func (t *compactTUI) consume(line string) {
	if strings.ContainsRune(line, '\n') {
		for _, part := range strings.Split(line, "\n") {
			t.consumeSingleLine(part)
		}
		return
	}
	t.consumeSingleLine(line)
}

func (t *compactTUI) consumeSingleLine(line string) {
	plain := sanitizeCompactLine(line)
	if strings.TrimSpace(plain) == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	t.logs.add(plain)
	logTarget := t.active
	if logTarget == nil && len(t.tasks) > 0 {
		logTarget = t.tasks[0]
	}
	if logTarget != nil {
		if len(logTarget.logs.items) == 0 {
			logTarget.logs = newCompactRing(compactTUIRingCapacity)
		}
		logTarget.logs.add(plain)
	}
	if (t.selDragging || t.scrollOffset > 0) && (logTarget == nil || logTarget == t.viewedTaskLocked()) {
		t.scrollOffset++
	}

	if pct, done, total, ok, eta, desc := parseSoongLine(plain); ok {
		target := t.active
		if target == nil && len(t.tasks) > 0 {
			target = t.tasks[len(t.tasks)-1]
		}
		if target != nil {
			target.percent = pct
			target.done = done
			target.total = total
			target.eta = eta
			if desc != "" {
				target.description = desc
			}
		}
	}
	t.dirty = true
}

func (t *compactTUI) finish(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active != nil {
		if !t.active.started.IsZero() {
			t.active.duration = time.Since(t.active.started)
		}
		if err != nil {
			t.active.status = compactTaskFailed
		} else {
			t.active.status = compactTaskDone
		}
		t.active = nil
	}
	t.actions = nil
	t.dirty = true
}

func (t *compactTUI) styled(code, text string) string {
	if !t.color || code == "" {
		return text
	}
	return code + text + ansiReset
}

func compactDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	sec := int(d.Round(time.Second).Seconds())
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
	}
	return fmt.Sprintf("%dm%02ds", m, s)
}

func compactMemory(bytes int64) string {
	if bytes <= 0 {
		return "0M"
	}
	const tib = 1024.0 * 1024.0 * 1024.0 * 1024.0
	const gib = 1024.0 * 1024.0 * 1024.0
	const mib = 1024.0 * 1024.0
	if bytes >= 1024*1024*1024*1024 {
		return fmt.Sprintf("%.1fT", float64(bytes)/tib)
	}
	if bytes >= 1024*1024*1024 {
		return fmt.Sprintf("%.1fG", float64(bytes)/gib)
	}
	return fmt.Sprintf("%.0fM", float64(bytes)/mib)
}

func compactRuneWidth(r rune) int {
	if r == 0 || unicode.IsControl(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
		return 0
	}
	if r >= 0x1100 && (r <= 0x115f ||
		r == 0x2329 || r == 0x232a ||
		(r >= 0x2e80 && r <= 0xa4cf && r != 0x303f) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe19) ||
		(r >= 0xfe30 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x20000 && r <= 0x3fffd)) {
		return 2
	}
	return 1
}

func compactTextWidth(s string) int {
	plain := ansiEscapePattern.ReplaceAllString(s, "")
	w := 0
	for _, r := range plain {
		w += compactRuneWidth(r)
	}
	return w
}

func truncateCompactLine(line string, width int) string {
	if width <= 0 {
		return ""
	}
	if compactTextWidth(line) <= width {
		return line
	}
	if width <= 3 {
		return strings.Repeat(".", width)
	}
	var b strings.Builder
	used := 0
	for _, r := range line {
		rw := compactRuneWidth(r)
		if used+rw > width-3 {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	b.WriteString("...")
	return b.String()
}

func padDisplayRight(s string, width int) string {
	w := compactTextWidth(s)
	if w > width {
		s = truncateStyledLine(s, width)
		w = compactTextWidth(s)
	}
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

func truncateStyledLine(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if compactTextWidth(s) <= width {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	used := 0
	hasANSI := false
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			if loc := ansiEscapePattern.FindStringIndex(s[i:]); loc != nil && loc[0] == 0 {
				b.WriteString(s[i : i+loc[1]])
				hasANSI = true
				i += loc[1]
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		rw := compactRuneWidth(r)
		if used+rw > width {
			break
		}
		b.WriteString(s[i : i+size])
		used += rw
		i += size
	}
	if hasANSI {
		b.WriteString(ansiReset)
	}
	return b.String()
}

func (t *compactTUI) styleLogLine(line string, width int) string {
	clipped := truncateCompactLine(line, width)
	if !t.color || clipped == "" {
		return clipped
	}
	lower := strings.ToLower(clipped)
	if strings.Contains(lower, "error:") || strings.HasPrefix(clipped, "FAILED:") {
		return t.styled(ansiRed, clipped)
	}
	if strings.Contains(lower, "warning:") {
		return t.styled(ansiYellow, clipped)
	}
	if strings.HasPrefix(clipped, "uni:") {
		rest := strings.TrimPrefix(clipped, "uni:")
		return t.styled(ansiBold+ansiBrightMagenta, "uni:") + rest
	}
	if strings.HasPrefix(clipped, "[") {
		if idx := strings.IndexByte(clipped, ']'); idx > 0 {
			prefix := clipped[:idx+1]
			rest := clipped[idx+1:]
			return t.styled(ansiBrightBlue, prefix) + rest
		}
	}
	return clipped
}

func (t *compactTUI) currentTaskLocked() *compactTask {
	if t.active != nil {
		return t.active
	}
	for i := len(t.tasks) - 1; i >= 0; i-- {
		if t.tasks[i].status != compactTaskPending {
			return t.tasks[i]
		}
	}
	if len(t.tasks) > 0 {
		return t.tasks[0]
	}
	return nil
}

func (t *compactTUI) sidebarLinesLocked(width, height int) []string {
	var lines []string
	add := func(s string) {
		if len(lines) < height {
			lines = append(lines, truncateStyledLine(s, width))
		}
	}
	kv := func(label, value, valueColor string) string {
		l := t.styled(ansiDim, label)
		rawVal := truncateCompactLine(value, max(width-compactTextWidth(label)-1, 1))
		v := t.styled(valueColor, rawVal)
		gap := width - compactTextWidth(label) - compactTextWidth(rawVal)
		if gap < 1 {
			return l + " " + v
		}
		return l + strings.Repeat(" ", gap) + v
	}

	// Phases
	add(t.styled(ansiBold+ansiBrightBlue, t.messages.phases))
	for idx, task := range t.tasks {
		var inner, right string
		switch task.status {
		case compactTaskRunning:
			spin := t.styled(ansiBrightWhite, spinnerFrames[t.spinnerIdx%len(spinnerFrames)])
			inner = spin + " " + t.styled(ansiBold, task.label)
			if !task.started.IsZero() {
				right = t.styled(ansiBrightBlue, compactDuration(time.Since(task.started)))
			} else {
				right = t.styled(ansiBrightBlue, t.messages.running)
			}
		case compactTaskDone:
			inner = t.styled(ansiGreen, "●") + " " + t.styled(ansiYellow, task.label)
			right = t.styled(ansiBrightBlue, compactDuration(task.duration))
		case compactTaskFailed:
			inner = t.styled(ansiRed, "●") + " " + t.styled(ansiRed, task.label)
			right = t.styled(ansiRed, t.messages.failed)
		default:
			inner = t.styled(ansiDim, "○ "+task.label)
			right = t.styled(ansiDim, t.messages.pending)
		}
		prefix := "   "
		if idx == t.selectedTask {
			prefix = t.styled(ansiBrightWhite, "->") + " "
		}
		left := prefix + inner

		gap := width - compactTextWidth(left) - compactTextWidth(right)
		if gap < 1 {
			add(left + " " + right)
		} else {
			add(left + strings.Repeat(" ", gap) + right)
		}
	}

	// System usage: values warm continuously from light orange to red, ordered
	// by displayed value length (longest to shortest) for a clean visual taper.
	add("")
	add(t.styled(ansiBold+ansiBrightMagenta, t.messages.system))
	type usageRow struct {
		priority int
		rawVal   string
		line     string
	}
	makeUsageRow := func(priority int, label, value, valueColor string) usageRow {
		rawVal := truncateCompactLine(value, max(width-compactTextWidth(label)-1, 1))
		return usageRow{
			priority: priority,
			rawVal:   rawVal,
			line:     kv(label, rawVal, valueColor),
		}
	}

	cpuVal := "—"
	cpuColor := ansiDim
	if t.cpuSampled {
		cpuVal = fmt.Sprintf("%.0f%%", t.cpuPercent)
		if t.load.one != "" {
			cpuVal = fmt.Sprintf("%s (%s)", cpuVal, t.load.one)
		}
		cpuColor = usageHeatColor(t.cpuPercent / 100.0)
	}

	ramVal := "—"
	ramColor := ansiDim
	if t.memoryTotal > 0 {
		used := min(max(t.memoryUsed, 0), t.memoryTotal)
		ramVal = fmt.Sprintf("%s/%s", compactMemory(used), compactMemory(t.memoryTotal))
		ramColor = usageHeatColor(float64(used) / float64(t.memoryTotal))
	}

	swapVal := "—"
	swapColor := ansiDim
	if t.swapTotal > 0 {
		used := min(max(t.swapUsed, 0), t.swapTotal)
		swapVal = fmt.Sprintf("%s/%s", compactMemory(used), compactMemory(t.swapTotal))
		swapColor = usageHeatColor(float64(used) / float64(t.swapTotal))
	}

	diskVal := "—"
	diskColor := ansiDim
	if t.diskAvailableSet {
		diskVal = compactMemory(t.diskAvailable)
		// Map free disk space smoothly: >= 200 GiB -> 0.0 (light orange), <= 10 GiB -> 1.0 (red).
		const calmFree = 200.0 * float64(gibibyte)
		const criticalFree = 10.0 * float64(gibibyte)
		pressure := (calmFree - float64(t.diskAvailable)) / (calmFree - criticalFree)
		diskColor = usageHeatColor(pressure)
	}

	jobs := 0
	if t.active != nil {
		jobs = t.active.jobs
	}
	jobsLabel := t.styled(ansiDim, t.messages.jobs)
	jobsRaw := strconv.Itoa(jobs)
	jobsStyled := t.styled(ansiBold+ansiOrange, jobsRaw)
	if t.backendLabel != "" {
		backendTag := "(" + t.backendLabel + ")"
		jobsRaw = fmt.Sprintf("%d %s", jobs, backendTag)
		jobsStyled = t.styled(ansiBold+ansiOrange, strconv.Itoa(jobs)) + " " + t.styled(ansiBrightMagenta, backendTag)
	}
	jobsGap := width - compactTextWidth(t.messages.jobs) - compactTextWidth(jobsRaw)
	var jobsLine string
	if jobsGap < 1 {
		jobsLine = jobsLabel + " " + jobsStyled
	} else {
		jobsLine = jobsLabel + strings.Repeat(" ", jobsGap) + jobsStyled
	}

	usageRows := []usageRow{
		makeUsageRow(0, t.messages.ram, ramVal, ramColor),
		makeUsageRow(1, t.messages.swap, swapVal, swapColor),
		makeUsageRow(2, t.messages.cpu, cpuVal, cpuColor),
		makeUsageRow(3, t.messages.disk, diskVal, diskColor),
		{priority: 4, rawVal: jobsRaw, line: jobsLine},
	}
	sort.SliceStable(usageRows, func(i, j int) bool {
		wi := compactTextWidth(usageRows[i].rawVal)
		wj := compactTextWidth(usageRows[j].rawVal)
		if wi != wj {
			return wi < wj
		}
		return usageRows[i].priority < usageRows[j].priority
	})
	for _, row := range usageRows {
		add(row.line)
	}

	// Active compilers: only render the section when at least one compiler is active.
	type workerCell struct {
		raw    string
		styled string
	}
	var cells []workerCell
	for _, w := range []struct {
		name  string
		count int
		color string
	}{
		{"C++", t.clangCXX, ansiBrightBlue},
		{"C", t.clangC, ansiCyan},
		{"Kt", t.kotlinc, ansiBrightMagenta},
		{"Java", t.javac, ansiYellow},
		{"Rust", t.rustc, ansiOrange},
		{"R8", t.r8, ansiGreen},
	} {
		if w.count > 0 {
			num := strconv.Itoa(w.count)
			cells = append(cells, workerCell{
				raw:    w.name + " " + num,
				styled: t.styled(w.color, w.name) + " " + t.styled(ansiBold, num),
			})
		}
	}
		if len(cells) > 0 {
		add("")
		add(t.styled(ansiBold+ansiYellow, t.messages.workers))
		colWidth := max(width/2, 8)
		for i := 0; i < len(cells); i += 2 {
			if i+1 < len(cells) {
				leftW := compactTextWidth(cells[i].raw)
				rightW := compactTextWidth(cells[i+1].raw)
				gap := max(colWidth-leftW, 2)
				if leftW+gap+rightW > width {
					gap = width - leftW - rightW
				}
				if gap >= 1 {
					add(cells[i].styled + strings.Repeat(" ", gap) + cells[i+1].styled)
				} else {
					add(cells[i].styled)
					add(cells[i+1].styled)
				}
			} else {
				add(cells[i].styled)
			}
		}
	}

	return lines
}

func (t *compactTUI) statusBarLineLocked(width int) string {
	cur := t.currentTaskLocked()
	var lead string
	barFillColor := ansiOrange
	pct := 0
	hasProgress := cur != nil && cur.total > 0
	if hasProgress {
		pct = cur.percent
	}
	pctColor := ansiBold + progressPercentColor(pct)
	switch {
	case t.active != nil:
		lead = " " + t.styled(ansiBrightWhite, spinnerFrames[t.spinnerIdx%len(spinnerFrames)])
	case cur != nil && cur.status == compactTaskDone:
		lead = " " + t.styled(ansiGreen, "●")
		pctColor = ansiBold + progressPercentColor(100)
	case cur != nil && cur.status == compactTaskFailed:
		lead = " " + t.styled(ansiRed, "●")
		barFillColor = ansiRed
		pctColor = ansiBold + ansiRed
	default:
		lead = " " + t.styled(ansiDim, "○")
	}

	right := ""
	if hasProgress {
		right = " " + t.styled(pctColor, fmt.Sprintf("%d%%", cur.percent)) +
			"  " + t.styled(ansiBrightWhite, fmt.Sprintf("%d/%d", cur.done, cur.total))
		if cur.eta != "" {
			right += " " + t.styled(ansiDim, "/") + " " + t.styled(ansiYellow, cur.eta+" "+t.messages.left)
		}
		right += " "
	} else if cur != nil {
		right = " " + t.styled(ansiYellow, cur.label) + " "
	}

	leadW := compactTextWidth(lead)
	rightW := compactTextWidth(right)
	midW := width - leadW - rightW - 2
	if midW < 4 {
		return truncateCompactLine(lead+right, width)
	}

	var bar string
	if hasProgress {
		clamped := min(max(pct, 0), 100)
		filled := clamped * midW / 100
		bar = t.styled(barFillColor, strings.Repeat("#", filled)) +
			t.styled(ansiBrightWhite, strings.Repeat("─", midW-filled))
	} else {
		bar = t.styled(ansiBrightWhite, strings.Repeat("─", midW))
	}
	return lead + " " + bar + " " + right
}

func (t *compactTUI) selectionBoundsLocked() (r0, c0, r1, c1 int, ok bool) {
	if !t.selActive {
		return 0, 0, 0, 0, false
	}
	r0, c0 = t.selAnchorRow, t.selAnchorCol
	r1, c1 = t.selCursorRow, t.selCursorCol
	if r0 > r1 || (r0 == r1 && c0 > c1) {
		r0, r1 = r1, r0
		c0, c1 = c1, c0
	}
	if r0 == r1 && c0 == c1 {
		return 0, 0, 0, 0, false
	}
	return r0, c0, r1, c1, true
}

func sliceByDisplayCols(plain string, startCol, endCol int) (before, selected, after string) {
	col := 0
	var bBefore, bSel, bAfter strings.Builder
	for _, r := range plain {
		rw := compactRuneWidth(r)
		if col+rw <= startCol {
			bBefore.WriteRune(r)
		} else if col < endCol {
			bSel.WriteRune(r)
		} else {
			bAfter.WriteRune(r)
		}
		col += rw
	}
	return bBefore.String(), bSel.String(), bAfter.String()
}

func (t *compactTUI) styleLogLineWithSelectionLocked(row int, line string, width int) string {
	clipped := truncateCompactLine(line, width)
	r0, c0, r1, c1, hasSel := t.selectionBoundsLocked()
	if !hasSel || row < r0 || row > r1 {
		return t.styleLogLine(clipped, width)
	}
	lineWidth := compactTextWidth(clipped)
	startCol := 0
	endCol := lineWidth
	if row == r0 {
		startCol = min(max(c0, 0), lineWidth)
	}
	if row == r1 {
		endCol = min(max(c1+1, 0), lineWidth)
	}
	if startCol >= endCol {
		return t.styleLogLine(clipped, width)
	}
	before, sel, after := sliceByDisplayCols(clipped, startCol, endCol)
	return before + t.styled(ansiReverse, sel) + after
}

func (t *compactTUI) extractSelectedLogTextLocked() (string, int) {
	r0, c0, r1, c1, hasSel := t.selectionBoundsLocked()
	if !hasSel || len(t.lastLogLines) == 0 {
		return "", 0
	}
	r0 = min(max(r0, 0), len(t.lastLogLines)-1)
	r1 = min(max(r1, 0), len(t.lastLogLines)-1)
	if r0 > r1 {
		return "", 0
	}
	var out []string
	for r := r0; r <= r1; r++ {
		plain := t.lastLogLines[r]
		lineW := compactTextWidth(plain)
		startCol := 0
		endCol := lineW
		if r == r0 {
			startCol = min(max(c0, 0), lineW)
		}
		if r == r1 {
			endCol = min(max(c1+1, 0), lineW)
		}
		if startCol < endCol {
			_, sel, _ := sliceByDisplayCols(plain, startCol, endCol)
			out = append(out, sel)
		} else if r0 != r1 {
			out = append(out, "")
		}
	}
	if len(out) == 0 {
		return "", 0
	}
	return strings.Join(out, "\n"), len(out)
}

func (t *compactTUI) writeClipboard(text string) {
	if text == "" {
		return
	}
	if t.onCopy != nil {
		t.onCopy(text)
		return
	}
	if t.terminal != nil {
		encoded := base64.StdEncoding.EncodeToString([]byte(text))
		t.writeTerminal("\x1b]52;c;" + encoded + "\x07")
	}
	go func(payload string) {
		for _, candidate := range [][]string{
			{"wl-copy"},
			{"xclip", "-selection", "clipboard"},
			{"xsel", "--clipboard", "--input"},
		} {
			bin, err := exec.LookPath(candidate[0])
			if err != nil {
				continue
			}
			cmd := exec.Command(bin, candidate[1:]...)
			cmd.Stdin = strings.NewReader(payload)
			if cmd.Run() == nil {
				return
			}
		}
	}(text)
}

func (t *compactTUI) footerLineLocked(width int) string {
	var parts []string
	if t.copyNotice != "" && time.Now().Before(t.copyNoticeEnd) {
		parts = append(parts, t.copyNotice)
	}
	if t.scrollOffset > 0 {
		parts = append(parts, fmt.Sprintf("+%d", t.scrollOffset))
	}
	if t.copyMode {
		parts = append(parts,
			t.messages.copyMode,
			"Ctrl+P "+t.messages.resumeHint,
			"Ctrl+C "+t.messages.stopHint,
		)
	} else {
		parts = append(parts,
			"↑↓ "+t.messages.scrollHint,
			"Tab "+t.messages.phaseHint,
			"Ctrl+S "+t.messages.sideHint,
			"Ctrl+P "+t.messages.copyHint,
			"Ctrl+C "+t.messages.stopHint,
		)
	}

	line := " " + strings.Join(parts, "   ")
	return t.styled(ansiDim, truncateCompactLine(line, width))
}

func (t *compactTUI) formatRunningActionLineLocked(action compactRunningAction, idx, total, width int) string {
	elapsed := time.Since(action.started)
	if elapsed < 0 {
		elapsed = 0
	}
	sec := int(elapsed.Seconds())
	durText := fmt.Sprintf("%d:%02d", sec/60, sec%60)
	durGap := strings.Repeat(" ", max(5-len(durText), 0)+1)
	desc := action.description
	if desc == "" {
		desc = "action"
	}
	hookGlyph := "│ "
	switch {
	case total <= 1:
		hookGlyph = "╰─"
	case idx == 0:
		hookGlyph = "╭─"
	case idx == total-1:
		hookGlyph = "╰─"
	}
	prefixRaw := " " + hookGlyph + " " + durText + durGap
	maxDesc := width - compactTextWidth(prefixRaw)
	if maxDesc < 1 {
		return t.styled(elapsedTempColor(elapsed), truncateCompactLine(durText, width))
	}
	clippedDesc := truncateCompactLine(desc, maxDesc)
	return " " + t.styled(ansiDim, hookGlyph) + " " + t.styled(elapsedTempColor(elapsed), durText) + durGap + clippedDesc
}

func (t *compactTUI) frame(force bool) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !force && !t.dirty {
		return ""
	}
	t.dirty = false

	size := compactTerminalSize(t.terminal)
	t.terminalSize = size
	width := max(int(size.cols), 40)
	rows := max(int(size.rows), 8)

	// In copy mode, render only pure log lines + a 1-line footer so native
	// terminal selection can never accidentally include sidebar or status chrome.
	if t.copyMode {
		bodyHeight := max(rows-1, 1)
		logRing := t.viewedLogsLocked()
		totalLogs := logRing.len()
		maxOffset := max(totalLogs-bodyHeight, 0)
		if t.scrollOffset > maxOffset {
			t.scrollOffset = maxOffset
		}
		window := logRing.recent(bodyHeight + t.scrollOffset)
		end := max(len(window)-t.scrollOffset, 0)
		start := max(end-bodyHeight, 0)
		visibleLogs := window[start:end]

		t.logTopRow = 0
		t.logRows = bodyHeight
		t.logWidth = width
		t.lastLogLines = make([]string, len(visibleLogs))
		page := make([]string, 0, rows)
		for row := 0; row < bodyHeight; row++ {
			if row < len(visibleLogs) {
				clipped := truncateCompactLine(visibleLogs[row], width)
				t.lastLogLines[row] = clipped
				page = append(page, t.styleLogLine(clipped, width))
			} else {
				page = append(page, "")
			}
		}
		page = append(page, t.footerLineLocked(width))
		return strings.Join(page, "\n")
	}

	// Reserve 1 top breathing row, 1 bottom breathing row, and 2 rows for
	// status bar + footer so the split divider never touches screen edges.
	topPad := 0
	bottomPad := 0
	if rows >= 12 {
		topPad = 1
		bottomPad = 1
	}
	bodyHeight := max(rows-2-topPad-bottomPad, 1)

	useSplit := t.showSidebar && width >= compactMinSplitWidth
	leftWidth := width
	sideWidth := 0
	if useSplit {
		sideWidth = min(max(width/4, compactSidebarMinWidth), compactSidebarMaxWidth)
		leftWidth = width - sideWidth - 3 // " │ "
	}

	actionRows := 0
	logHeight := bodyHeight
	if len(t.actions) > 0 && bodyHeight >= 6 {
		maxActions := max(bodyHeight/3, 3)
		actionRows = min(len(t.actions), maxActions)
		if bodyHeight-actionRows-1 < 2 {
			actionRows = max(bodyHeight-3, 0)
		}
		if actionRows > 0 {
			logHeight = bodyHeight - actionRows - 1
		}
	}

	logRing := t.viewedLogsLocked()
	totalLogs := logRing.len()
	maxOffset := max(totalLogs-logHeight, 0)
	if t.scrollOffset > maxOffset {
		t.scrollOffset = maxOffset
	}
	window := logRing.recent(logHeight + t.scrollOffset)
	end := max(len(window)-t.scrollOffset, 0)
	start := max(end-logHeight, 0)
	visibleLogs := window[start:end]

	t.logTopRow = topPad
	t.logRows = logHeight
	t.logWidth = leftWidth
	t.lastLogLines = make([]string, len(visibleLogs))
	for i, line := range visibleLogs {
		t.lastLogLines[i] = truncateCompactLine(line, leftWidth)
	}

	var sideLines []string
	if useSplit {
		sideLines = t.sidebarLinesLocked(sideWidth, bodyHeight)
	}

	page := make([]string, 0, rows)
	for i := 0; i < topPad; i++ {
		page = append(page, "")
	}
	for row := 0; row < bodyHeight; row++ {
		leftText := ""
		switch {
		case row < logHeight:
			if row < len(visibleLogs) {
				leftText = t.styleLogLineWithSelectionLocked(row, visibleLogs[row], leftWidth)
			}
		case actionRows > 0 && row == logHeight:
			leftText = ""
		case actionRows > 0:
			actionIdx := row - logHeight - 1
			if actionIdx >= 0 && actionIdx < len(t.actions) {
				leftText = t.formatRunningActionLineLocked(t.actions[actionIdx], actionIdx, actionRows, leftWidth)
			}
		}
		if !useSplit {
			page = append(page, leftText)
			continue
		}
		sideText := ""
		if row < len(sideLines) {
			sideText = truncateStyledLine(sideLines[row], sideWidth)
		}
		glyph := "│"
		if bodyHeight >= 3 {
			switch row {
			case 0:
				glyph = "╷"
			case bodyHeight - 1:
				glyph = "╵"
			}
		}
		sep := " " + t.styled(ansiDim, glyph) + " "
		page = append(page, padDisplayRight(leftText, leftWidth)+sep+sideText)
	}
	for i := 0; i < bottomPad; i++ {
		page = append(page, "")
	}

	page = append(page, t.statusBarLineLocked(width))
	page = append(page, t.footerLineLocked(width))

	return strings.Join(page, "\n")
}

func (t *compactTUI) writeTerminal(s string) {
	if t.terminal == nil || s == "" {
		return
	}
	t.renderMu.Lock()
	defer t.renderMu.Unlock()
	_, _ = io.WriteString(t.terminal, s)
}

func (t *compactTUI) render(force bool) {
	if t.terminal == nil {
		return
	}
	t.mu.Lock()
	if t.copyMode && !force {
		t.mu.Unlock()
		return
	}
	t.mu.Unlock()

	content := t.frame(force)
	if content == "" {
		return
	}
	t.mu.Lock()
	maxRows := max(int(t.terminalSize.rows), 1)
	t.mu.Unlock()

	rows := strings.Split(content, "\n")
	if len(rows) > maxRows {
		rows = rows[:maxRows]
	}
	var out strings.Builder
	out.Grow(len(content) + len(rows)*16 + 32)
	out.WriteString("\x1b[?2026h\x1b[?25l")
	for i, row := range rows {
		fmt.Fprintf(&out, "\x1b[%d;1H\x1b[2K", i+1)
		out.WriteString(row)
		out.WriteString(ansiReset)
	}
	if len(rows) < maxRows {
		fmt.Fprintf(&out, "\x1b[%d;1H\x1b[J", len(rows)+1)
	}
	out.WriteString("\x1b[?2026l")
	t.writeTerminal(out.String())
}

func (t *compactTUI) start() {
	if t.terminal != nil {
		t.writeTerminal("\x1b[?1049h\x1b[2J\x1b[H\x1b[?25l" + mouseEnableSeq)
	}
	t.render(true)
	go t.runLoop()
	if t.input != nil {
		go t.inputLoop()
	}
}

func (t *compactTUI) runLoop() {
	defer close(t.doneCh)
	ticker := time.NewTicker(compactTUIRefreshInterval)
	defer ticker.Stop()
	ticks := 0
	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			ticks++
			size := compactTerminalSize(t.terminal)
			t.mu.Lock()
			if size != t.terminalSize {
				t.dirty = true
			}
			if t.copyNotice != "" && !time.Now().Before(t.copyNoticeEnd) {
				t.copyNotice = ""
				t.dirty = true
			}
			if t.active != nil && !t.copyMode && ticks%compactSpinnerStepTicks == 0 {
				t.spinnerIdx = (t.spinnerIdx + 1) % len(spinnerFrames)
				t.dirty = true
			}
			if len(t.actions) > 0 && !t.copyMode {
				if nowSec := time.Now().Unix(); nowSec != t.lastActionSec {
					t.lastActionSec = nowSec
					t.dirty = true
				}
			}
			t.mu.Unlock()
			t.render(false)
		}
	}
}

func (t *compactTUI) close() {
	t.stopOnce.Do(func() {
		close(t.stopCh)
	})
	<-t.doneCh
	if t.terminal != nil {
		t.writeTerminal("\x1b[?2026l" + mouseDisableSeq + "\x1b[?25h\x1b[?1049l")
	}
}

func (t *compactTUI) inputLoop() {
	fd := int(t.input.Fd())
	buf := make([]byte, 128)
	var pending []byte
	for {
		select {
		case <-t.stopCh:
			return
		default:
		}
		readable, closed, err := pollInputReadable(fd, 80*time.Millisecond)
		if err != nil {
			return
		}
		if !readable {
			if closed {
				return
			}
			continue
		}
		n, err := syscall.Read(fd, buf)
		if n > 0 {
			pending = t.handleInput(append(pending, buf[:n]...))
		}
		if n == 0 && err == nil {
			return
		}
		if err != nil && !errors.Is(err, syscall.EINTR) && !errors.Is(err, syscall.EAGAIN) {
			return
		}
	}
}

func (t *compactTUI) toggleSidebar() {
	t.mu.Lock()
	t.showSidebar = !t.showSidebar
	t.dirty = true
	t.mu.Unlock()
	t.render(true)
}

func (t *compactTUI) cyclePhase(delta int) {
	t.mu.Lock()
	if len(t.tasks) == 0 {
		t.mu.Unlock()
		return
	}
	next := (t.selectedTask + delta) % len(t.tasks)
	if next < 0 {
		next += len(t.tasks)
	}
	t.selectedTask = next
	t.manualPhase = t.active != nil && t.tasks[next] != t.active
	t.scrollOffset = 0
	t.selActive = false
	t.selDragging = false
	t.dirty = true
	t.mu.Unlock()
	t.render(true)
}

func (t *compactTUI) toggleCopyMode() {
	t.mu.Lock()
	t.copyMode = !t.copyMode
	t.selActive = false
	t.selDragging = false
	t.dirty = true
	copyMode := t.copyMode
	t.mu.Unlock()
	if t.terminal != nil {
		if copyMode {
			t.writeTerminal(mouseDisableSeq)
		} else {
			t.writeTerminal(mouseEnableSeq)
		}
	}
	t.render(true)
}

func (t *compactTUI) handleInput(data []byte) []byte {
	for i := 0; i < len(data); {
		b := data[i]
		switch b {
		case 0x03: // Ctrl+C
			if t.interrupt != nil {
				t.interrupt()
			}
			i++
		case 0x09: // Tab: switch viewed phase
			t.cyclePhase(1)
			i++
		case 0x13: // Ctrl+S: toggle right sidebar
			t.toggleSidebar()
			i++
		case 0x10: // Ctrl+P: toggle log-only native copy mode
			t.toggleCopyMode()
			i++
		case 0x1b: // Escape sequence
			if i+1 >= len(data) {
				return data[i:]
			}
			next := data[i+1]
			if next == 'O' { // SS3 application cursor arrows
				if i+2 >= len(data) {
					return data[i:]
				}
				switch data[i+2] {
				case 'A':
					t.scrollHistory(1)
				case 'B':
					t.scrollHistory(-1)
				}
				i += 3
				continue
			}
			if next != '[' {
				i += 2
				continue
			}
			// Parse full CSI sequence: ESC [ <params> <final byte 0x40..0x7E>
			end := i + 2
			for end < len(data) && (data[end] < 0x40 || data[end] > 0x7e) {
				end++
			}
			if end >= len(data) {
				if len(data)-i > 32 {
					i++
					continue
				}
				return data[i:]
			}
			params := string(data[i+2 : end])
			final := data[end]
			i = end + 1

			switch final {
			case 'M', 'm':
				if strings.HasPrefix(params, "<") {
					t.handleSGRMouse(params[1:], final == 'm')
				}
			case 'A': // Up
				t.scrollHistory(1)
			case 'B': // Down
				t.scrollHistory(-1)
			case 'Z': // Shift+Tab
				t.cyclePhase(-1)
			case '~':
				switch params {
				case "5": // PgUp
					t.scrollHistory(8)
				case "6": // PgDn
					t.scrollHistory(-8)
				}
			case 'u': // Kitty / CSI-u modified keys
				switch params {
				case "9", "9;1": // Tab
					t.cyclePhase(1)
				case "9;2": // Shift+Tab
					t.cyclePhase(-1)
				case "115;5", "83;5": // Ctrl+S
					t.toggleSidebar()
				case "112;5", "80;5": // Ctrl+P
					t.toggleCopyMode()
				case "99;5", "67;5": // Ctrl+C
					if t.interrupt != nil {
						t.interrupt()
					}
				}
			}
		default:
			i++
		}
	}
	return nil
}

func (t *compactTUI) handleSGRMouse(body string, release bool) {
	parts := strings.Split(body, ";")
	if len(parts) != 3 {
		return
	}
	cb, err1 := strconv.Atoi(parts[0])
	cx, err2 := strconv.Atoi(parts[1])
	cy, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return
	}
	col := cx - 1
	row := cy - 1

	// Mouse wheel scrolls the log pane.
	if cb&64 != 0 {
		if cb&1 == 0 {
			t.scrollHistory(3)
		} else {
			t.scrollHistory(-3)
		}
		return
	}

	button := cb & 0x03
	isMotion := cb&32 != 0

	var copiedText string
	var needRender bool
	t.mu.Lock()
	inLogY := row >= t.logTopRow && row < t.logTopRow+t.logRows
	inLogX := col >= 0 && col < t.logWidth

	switch {
	case !release && !isMotion && button == 0: // Left button press
		if inLogY && inLogX && len(t.lastLogLines) > 0 {
			logRow := min(row-t.logTopRow, len(t.lastLogLines)-1)
			now := time.Now()
			if logRow == t.lastClickRow && !t.lastClickAt.IsZero() && now.Sub(t.lastClickAt) <= 400*time.Millisecond {
				// Double-click copies the entire log line.
				line := t.lastLogLines[logRow]
				t.lastClickAt = time.Time{}
				t.selActive = false
				t.selDragging = false
				if line != "" {
					copiedText = line
					t.copyNotice = fmt.Sprintf(t.messages.copiedHint, 1)
					t.copyNoticeEnd = now.Add(2500 * time.Millisecond)
				}
				t.dirty = true
				needRender = true
			} else {
				t.lastClickRow = logRow
				t.lastClickAt = now
				t.selWasAtBottom = t.scrollOffset == 0
				t.selActive = true
				t.selDragging = true
				t.selAnchorRow = logRow
				t.selAnchorCol = col
				t.selCursorRow = logRow
				t.selCursorCol = col
				t.dirty = true
				needRender = true
			}
		} else if t.selActive {
			// Clicks outside the log pane (sidebar, divider, status bar) cannot select.
			t.selActive = false
			t.selDragging = false
			t.dirty = true
			needRender = true
		}
	case !release && isMotion && button == 0: // Left button drag
		if t.selDragging && len(t.lastLogLines) > 0 {
			// Clamp selection strictly inside the log pane so sidebar/divider never leak in.
			logRow := min(max(row-t.logTopRow, 0), len(t.lastLogLines)-1)
			logCol := min(max(col, 0), max(t.logWidth-1, 0))
			if logRow != t.selCursorRow || logCol != t.selCursorCol {
				t.selCursorRow = logRow
				t.selCursorCol = logCol
				t.dirty = true
				needRender = true
			}
		}
	case release && button == 0: // Left button release
		if t.selDragging {
			if len(t.lastLogLines) > 0 {
				t.selCursorRow = min(max(row-t.logTopRow, 0), len(t.lastLogLines)-1)
				t.selCursorCol = min(max(col, 0), max(t.logWidth-1, 0))
			}
			var lineCount int
			copiedText, lineCount = t.extractSelectedLogTextLocked()
			t.selDragging = false
			t.selActive = false
			if t.selWasAtBottom {
				t.scrollOffset = 0
				t.selWasAtBottom = false
			}
			if copiedText != "" {
				t.copyNotice = fmt.Sprintf(t.messages.copiedHint, lineCount)
				t.copyNoticeEnd = time.Now().Add(2500 * time.Millisecond)
			}
			t.dirty = true
			needRender = true
		}
	}
	t.mu.Unlock()

	if copiedText != "" {
		t.writeClipboard(copiedText)
	}
	if needRender {
		t.render(true)
	}
}

func (t *compactTUI) scrollHistory(delta int) {
	t.mu.Lock()
	next := max(t.scrollOffset+delta, 0)
	if next != t.scrollOffset {
		t.scrollOffset = next
		t.dirty = true
	}
	t.mu.Unlock()
	t.render(true)
}

func (t *compactTUI) setCompletion(c buildCompletion) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := c
	if len(c.lines) > 0 {
		cp.lines = append([]string(nil), c.lines...)
	}
	t.completion = &cp
}

func (t *compactTUI) completionInfo() *buildCompletion {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.completion == nil {
		return nil
	}
	cp := *t.completion
	if len(t.completion.lines) > 0 {
		cp.lines = append([]string(nil), t.completion.lines...)
	}
	return &cp
}

func (t *compactTUI) summaryLines() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for _, task := range t.tasks {
		if task.status == compactTaskPending {
			continue
		}
		if task.status == compactTaskFailed {
			out = append(out, fmt.Sprintf("  %s %s (%s)",
				t.styled(ansiRed, "●"),
				t.styled(ansiRed, task.label),
				t.styled(ansiRed, compactDuration(task.duration))))
		} else {
			out = append(out, fmt.Sprintf("  %s %s (%s)",
				t.styled(ansiGreen, "●"),
				t.styled(ansiYellow, task.label),
				t.styled(ansiGreen, compactDuration(task.duration))))
		}
	}
	return out
}

func shouldUseCompactTUI(options Options, stdinTTY, stdoutTTY bool, term string) bool {
	if options.TUIDisabled {
		return false
	}
	if !stdinTTY || !stdoutTTY || term == "" || term == "dumb" {
		return false
	}
	if options.ShowCommands || options.Plan || options.CleanLogs || options.InitSigningKeys != "" {
		return false
	}
	return true
}

func outputLogPath(outDir string, now time.Time) string {
	return filepath.Join(outDir, "uni-output_"+now.Format("20060102-150405.000000000")+".log")
}

func captureCompactOutput(reader *os.File, logFile *os.File, tui *compactTUI) error {
	bufReader := bufio.NewReaderSize(reader, 64*1024)
	var logErr error
	for {
		line, err := bufReader.ReadBytes('\n')
		if len(line) > 0 {
			if logFile != nil && logErr == nil {
				if _, wErr := logFile.Write(line); wErr != nil {
					logErr = wErr
				}
			}
			if tui != nil {
				tui.consume(strings.TrimRight(string(line), "\r\n"))
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return logErr
			}
			return errors.Join(logErr, err)
		}
	}
}

func waitCompactCapture(captured <-chan error, reader *os.File, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-captured:
		return err
	case <-timer.C:
		_ = reader.Close()
		err := <-captured
		if err == nil {
			return fmt.Errorf("output pipe remained open after build exit")
		}
		return fmt.Errorf("output pipe remained open after build exit: %w", err)
	}
}

func redirectCompactProcessOutput(writer *os.File) (*os.File, func() error, error) {
	savedStdout, err := syscall.Dup(syscall.Stdout)
	if err != nil {
		return nil, nil, fmt.Errorf("duplicate terminal stdout: %w", err)
	}
	syscall.CloseOnExec(savedStdout)
	savedStderr, err := syscall.Dup(syscall.Stderr)
	if err != nil {
		_ = syscall.Close(savedStdout)
		return nil, nil, fmt.Errorf("duplicate terminal stderr: %w", err)
	}
	syscall.CloseOnExec(savedStderr)
	terminalFD, err := syscall.Dup(syscall.Stdout)
	if err != nil {
		_ = syscall.Close(savedStdout)
		_ = syscall.Close(savedStderr)
		return nil, nil, fmt.Errorf("duplicate terminal display: %w", err)
	}
	syscall.CloseOnExec(terminalFD)
	terminal := os.NewFile(uintptr(terminalFD), "uni-terminal")
	if err := syscall.Dup2(int(writer.Fd()), syscall.Stdout); err != nil {
		_ = terminal.Close()
		_ = syscall.Close(savedStdout)
		_ = syscall.Close(savedStderr)
		return nil, nil, fmt.Errorf("redirect process stdout: %w", err)
	}
	if err := syscall.Dup2(int(writer.Fd()), syscall.Stderr); err != nil {
		_ = syscall.Dup2(savedStdout, syscall.Stdout)
		_ = terminal.Close()
		_ = syscall.Close(savedStdout)
		_ = syscall.Close(savedStderr)
		return nil, nil, fmt.Errorf("redirect process stderr: %w", err)
	}
	var restoreOnce sync.Once
	var restoreErr error
	restore := func() error {
		restoreOnce.Do(func() {
			stdoutErr := syscall.Dup2(savedStdout, syscall.Stdout)
			stderrErr := syscall.Dup2(savedStderr, syscall.Stderr)
			_ = syscall.Close(savedStdout)
			_ = syscall.Close(savedStderr)
			restoreErr = errors.Join(stdoutErr, stderrErr)
		})
		return restoreErr
	}
	return terminal, restore, nil
}

func RunWithCompactTUI(ctx context.Context, options Options) (runErr error) {
	if !shouldUseCompactTUI(options, terminalIsTTY(os.Stdin), terminalIsTTY(os.Stdout), os.Getenv("TERM")) {
		return Run(ctx, options)
	}
	top, err := findTop()
	if err != nil {
		return Run(ctx, options)
	}
	outDir, err := outputDirectory(top)
	if err != nil {
		return Run(ctx, options)
	}
	messages := compactMessagesForLocale(options.TUILang == "zh")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, messages.fallback, err)
		return Run(ctx, options)
	}
	logPath := outputLogPath(outDir, time.Now())
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		fmt.Fprintf(os.Stderr, messages.fallback, err)
		return Run(ctx, options)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		logFile.Close()
		_ = os.Remove(logPath)
		fmt.Fprintf(os.Stderr, messages.fallback, err)
		return Run(ctx, options)
	}
	terminalState, err := makeCompactTerminal(os.Stdin)
	if err != nil {
		reader.Close()
		writer.Close()
		logFile.Close()
		_ = os.Remove(logPath)
		fmt.Fprintf(os.Stderr, messages.fallback, err)
		return Run(ctx, options)
	}

	originalStdout, originalStderr := os.Stdout, os.Stderr
	tui := newCompactTUIWithOptions(os.Stdin, originalStdout, options)
	tui.hasSystemSampler = true
	terminal, restoreProcessOutput, redirectErr := redirectCompactProcessOutput(writer)
	if redirectErr != nil {
		reader.Close()
		writer.Close()
		logFile.Close()
		_ = os.Remove(logPath)
		terminalState.restore()
		fmt.Fprintf(originalStderr, messages.fallback, redirectErr)
		return Run(ctx, options)
	}
	tui.terminal = terminal
	sampler := startSystemSampler(outDir, tui.updateSystemMetrics)
	statusServer, statusErr := startActionStatusServer(tui)
	if statusErr == nil {
		tui.statusSocket = statusServer.socketPath()
	}
	tui.interrupt = func() {
		if process, err := os.FindProcess(os.Getpid()); err == nil {
			_ = process.Signal(os.Interrupt)
		}
	}
	captured := make(chan error, 1)
	go func() { captured <- captureCompactOutput(reader, logFile, tui) }()
	os.Stdout, os.Stderr = writer, writer
	tui.start()

	defer func() {
		sampler.close()
		statusServer.close()
		_ = restoreProcessOutput()
		os.Stdout, os.Stderr = originalStdout, originalStderr
		_ = writer.Close()
		captureErr := waitCompactCapture(captured, reader, compactTUICaptureTimeout)
		_ = logFile.Close()
		tui.finish(runErr)
		tui.render(true)
		tui.close()
		_ = terminal.Close()
		terminalState.restore()
		fmt.Fprintf(originalStdout, tui.messages.outputLog, logPath)
		for _, line := range tui.summaryLines() {
			fmt.Fprintln(originalStdout, line)
		}
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			if err := writeCompactFailureOutput(originalStderr, logPath); err != nil {
				fmt.Fprintf(originalStderr, tui.messages.logWarning, err)
			}
		}
		if _, pruneErr := pruneOutputLogs(outDir, automaticOutputLogLimit); pruneErr != nil {
			fmt.Fprintf(originalStderr, tui.messages.logWarning, pruneErr)
		}
		if captureErr != nil {
			fmt.Fprintf(originalStderr, tui.messages.logWarning, captureErr)
		}
		if completion := tui.completionInfo(); completion != nil {
			target := originalStdout
			if completion.failed {
				target = originalStderr
			}
			for _, line := range completion.lines {
				fmt.Fprintln(target, line)
			}
			if completion.banner != "" {
				fmt.Fprintln(target)
				fmt.Fprintln(target, formatBuildBanner(completion.banner, completion.failed, tui.color))
				fmt.Fprintln(target)
			}
		}
	}()

	runErr = Run(withCompactTUI(ctx, tui), options)
	return runErr
}
