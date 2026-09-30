// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

var errMemoryPressure = errors.New("sustained memory pressure: build stopped and recovery state saved")

const (
	memoryRecoveryPSI          = 10.0
	memoryRecoverySamples      = 3
	memoryRecoveryPollInterval = time.Second
	memoryRecoveryTimeout      = 45 * time.Second
	parallelismRampInterval    = 15 * time.Second
	parallelismRampMaxPSI      = 10.0
	swapInThrashBytesPerSec    = 4 * 1024 * 1024  // 4 MiB/s
	swapOutThrashBytesPerSec   = 16 * 1024 * 1024 // 16 MiB/s
	memoryPressureDuration     = 20 * time.Second
	memorySevereDuration       = 6 * time.Second
)

type swapThroughput struct {
	inBps  float64
	outBps float64
}

func (s swapThroughput) isThrashing() bool {
	return s.inBps >= swapInThrashBytesPerSec || s.outBps >= swapOutThrashBytesPerSec
}

type swapRateTracker struct {
	lastSampleAt time.Time
	lastInPages  uint64
	lastOutPages uint64
	pageBytes    int
}

func (t *swapRateTracker) sample(now time.Time, mem MemorySnapshot) swapThroughput {
	prevAt := t.lastSampleAt
	prevIn := t.lastInPages
	prevOut := t.lastOutPages

	t.lastSampleAt = now
	t.lastInPages = mem.SwapInPage
	t.lastOutPages = mem.SwapOutPage

	if prevAt.IsZero() {
		return swapThroughput{}
	}
	elapsed := now.Sub(prevAt).Seconds()
	if elapsed <= 0 || mem.SwapInPage < prevIn || mem.SwapOutPage < prevOut {
		return swapThroughput{}
	}

	pageSize := t.pageBytes
	if pageSize <= 0 {
		pageSize = os.Getpagesize()
	}
	scale := float64(pageSize) / elapsed
	return swapThroughput{
		inBps:  float64(mem.SwapInPage-prevIn) * scale,
		outBps: float64(mem.SwapOutPage-prevOut) * scale,
	}
}

type parallelismRamp struct {
	stableSince time.Time
	lastStepAt  time.Time
}

type cpuHeadroomSampler struct {
	previous cpuCounters
	ready    bool
}

func (sampler *cpuHeadroomSampler) observe(current cpuCounters, cpus int) bool {
	previous, ready := sampler.previous, sampler.ready
	sampler.previous, sampler.ready = current, true
	if !ready || cpus < 1 || current.total <= previous.total || current.idle < previous.idle {
		return false
	}
	// Require at least one idle logical CPU before exceeding initial admission.
	// I/O wait is not idle capacity available to additional compiler processes.
	return float64(current.idle-previous.idle)*float64(cpus) >= float64(current.total-previous.total)
}

func adaptiveParallelismCeiling(baseJobs int) int {
	if baseJobs <= 0 {
		return 0
	}
	const maxInt = int(^uint(0) >> 1)
	extra := baseJobs / 2
	if baseJobs > maxInt-extra {
		return maxInt
	}
	return baseJobs + extra
}

func (r *parallelismRamp) canRamp(mem MemorySnapshot, fullAvg10 float64, swap swapThroughput, currentJobs, baseJobs, ceiling int) bool {
	if mem.Total <= 0 || currentJobs < 1 || baseJobs < 1 || currentJobs >= ceiling {
		return false
	}
	minFree := max(6*gibibyte, mem.Total/5)
	if mem.Available < minFree || fullAvg10 >= parallelismRampMaxPSI || swap.isThrashing() {
		return false
	}
	return true
}

func (r *parallelismRamp) step(now time.Time, mem MemorySnapshot, fullAvg10 float64, swap swapThroughput, currentJobs, baseJobs int) (nextJobs, ceiling int, increased bool) {
	ceiling = adaptiveParallelismCeiling(baseJobs)
	if !r.canRamp(mem, fullAvg10, swap, currentJobs, baseJobs, ceiling) {
		r.reset()
		return currentJobs, ceiling, false
	}
	if r.stableSince.IsZero() {
		r.stableSince = now
		return currentJobs, ceiling, false
	}
	if now.Sub(r.stableSince) < parallelismRampInterval {
		return currentJobs, ceiling, false
	}
	if !r.lastStepAt.IsZero() && now.Sub(r.lastStepAt) < parallelismRampInterval {
		return currentJobs, ceiling, false
	}

	increment := max(1, baseJobs/6)
	candidate := currentJobs + increment
	if candidate > ceiling || candidate < currentJobs {
		candidate = ceiling
	}
	if candidate <= currentJobs {
		return currentJobs, ceiling, false
	}
	r.lastStepAt = now
	return candidate, ceiling, true
}

func (r *parallelismRamp) reset() {
	r.stableSince = time.Time{}
}

func memoryRetryJobs(err, contextErr error, jobs int) (int, bool) {
	if !errors.Is(err, errMemoryPressure) || contextErr != nil || jobs < 1 {
		return jobs, false
	}
	return max(1, jobs*2/3), true
}

type memoryPressureGuard struct {
	since time.Time
}

func (guard *memoryPressureGuard) observe(now time.Time, memory MemorySnapshot, fullAvg10 float64, swap swapThroughput, linkerHeavy bool) bool {
	if memory.Total <= 0 || memory.Available < 0 {
		guard.since = time.Time{}
		return false
	}
	reserve := max(3*gibibyte, memory.Total/8)
	pressured := memory.Available < reserve && fullAvg10 >= 20
	// Available memory does not rule out swap-backed reclaim stalls.
	if fullAvg10 >= 20 && swap.isThrashing() {
		pressured = true
	}
	if memory.Available < memory.Total/3 && fullAvg10 >= 45 {
		pressured = true
	}
	if linkerHeavy && memory.Available < 2*reserve && fullAvg10 >= 35 {
		pressured = true
	}
	if memory.Available >= 0 && memory.Available < gibibyte/2 {
		pressured = true
	}
	if !pressured {
		guard.since = time.Time{}
		return false
	}
	if guard.since.IsZero() {
		guard.since = now
	}
	duration := memoryPressureDuration
	if fullAvg10 >= 45 || (linkerHeavy && fullAvg10 >= 35) {
		duration = memorySevereDuration
	}
	if memory.Available < gibibyte/2 {
		duration = 2 * time.Second
	}
	return now.Sub(guard.since) >= duration
}

type memoryRecoveryGuard struct {
	healthy int
}

func (guard *memoryRecoveryGuard) observe(memory MemorySnapshot, fullAvg10 float64) bool {
	if memory.Total <= 0 || memory.Available < 0 {
		guard.healthy = 0
		return false
	}
	reserve := max(4*gibibyte, memory.Total/8)
	if memory.Available < reserve || fullAvg10 > memoryRecoveryPSI {
		guard.healthy = 0
		return false
	}
	guard.healthy++
	return guard.healthy >= memoryRecoverySamples
}

func waitForMemoryRecovery(ctx context.Context, timeout time.Duration) (time.Duration, bool) {
	started := time.Now()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(memoryRecoveryPollInterval)
	defer ticker.Stop()
	var guard memoryRecoveryGuard
	for {
		memory, memoryErr := ReadMemorySnapshot()
		psi, psiErr := readMemoryPSI()
		if memoryErr == nil && psiErr == nil && guard.observe(memory, psi.full.avg10) {
			return time.Since(started), true
		}
		select {
		case <-ctx.Done():
			return time.Since(started), false
		case <-deadline.C:
			return time.Since(started), false
		case <-ticker.C:
		}
	}
}

func replaceParallelArgs(args []string, jobs int) []string {
	result := []string{"-j" + strconv.Itoa(jobs)}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return append(result, args[i:]...)
		}
		if arg == "-j" && i+1 < len(args) {
			if _, err := strconv.Atoi(args[i+1]); err == nil {
				i++
				continue
			}
		}
		if strings.HasPrefix(arg, "-j") {
			if _, err := strconv.Atoi(strings.TrimPrefix(arg, "-j")); err == nil {
				continue
			}
		}
		result = append(result, arg)
	}
	return result
}
