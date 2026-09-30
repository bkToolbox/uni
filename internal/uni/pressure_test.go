// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestMemoryRetryJobs(t *testing.T) {
	for _, tt := range []struct {
		err, ctxErr error
		jobs, want  int
		retry       bool
	}{
		{errMemoryPressure, nil, 18, 12, true},
		{errMemoryPressure, nil, 12, 8, true},
		{errMemoryPressure, nil, 8, 5, true},
		{errMemoryPressure, nil, 1, 1, true},
		{errMemoryPressure, context.Canceled, 18, 18, false},
		{errors.New("compile failed"), nil, 18, 18, false},
		{nil, nil, 18, 18, false},
	} {
		jobs, retry := memoryRetryJobs(tt.err, tt.ctxErr, tt.jobs)
		if jobs != tt.want || retry != tt.retry {
			t.Fatalf("%+v: got %d, %t", tt, jobs, retry)
		}
	}
}

func TestParallelismRampCapsAtOneAndHalfTimesBase(t *testing.T) {
	t0 := time.Unix(200, 0)
	healthy := MemorySnapshot{Total: 32 * gibibyte, Available: 20 * gibibyte}
	var ramp parallelismRamp

	if got, capJobs, ok := ramp.step(t0, healthy, 0, swapThroughput{}, 12, 18); ok || got != 12 || capJobs != 27 {
		t.Fatalf("baseline step = (%d, %d, %t), want (12, 27, false)", got, capJobs, ok)
	}
	if got, _, ok := ramp.step(t0.Add(parallelismRampInterval-time.Second), healthy, 0, swapThroughput{}, 12, 18); ok || got != 12 {
		t.Fatalf("premature step = (%d, %t), want (12, false)", got, ok)
	}

	cur, capJobs, ok := ramp.step(t0.Add(parallelismRampInterval), healthy, 0, swapThroughput{}, 12, 18)
	if !ok || cur != 15 || capJobs != 27 {
		t.Fatalf("first ramp = (%d, %d, %t), want (15, 27, true)", cur, capJobs, ok)
	}

	tick := t0.Add(2 * parallelismRampInterval)
	for cur < capJobs {
		var raised bool
		cur, capJobs, raised = ramp.step(tick, healthy, 0, swapThroughput{}, cur, 18)
		if !raised {
			t.Fatalf("expected step up from %d toward %d", cur, capJobs)
		}
		tick = tick.Add(parallelismRampInterval)
	}
	if cur != 27 {
		t.Fatalf("final jobs = %d, want 27", cur)
	}
	if next, gotCap, raised := ramp.step(tick.Add(parallelismRampInterval), healthy, 0, swapThroughput{}, cur, 18); raised || next != 27 || gotCap != 27 {
		t.Fatalf("at ceiling = (%d, %d, %t), want (27, 27, false)", next, gotCap, raised)
	}
	if oddCap := adaptiveParallelismCeiling(17); oddCap != 25 {
		t.Fatalf("adaptiveParallelismCeiling(17) = %d, want 25", oddCap)
	}
	if zeroCap := adaptiveParallelismCeiling(0); zeroCap != 0 {
		t.Fatalf("adaptiveParallelismCeiling(0) = %d, want 0", zeroCap)
	}
}

func TestParallelismRampResetsOnMemoryOrPSI(t *testing.T) {
	t0 := time.Unix(200, 0)
	healthy := MemorySnapshot{Total: 32 * gibibyte, Available: 20 * gibibyte}
	lowMem := MemorySnapshot{Total: 32 * gibibyte, Available: 5 * gibibyte}
	var ramp parallelismRamp

	if jobs, _, ok := ramp.step(t0, healthy, 0, swapThroughput{}, 12, 18); ok || jobs != 12 {
		t.Fatal("ramped without stability window")
	}
	if jobs, _, ok := ramp.step(t0.Add(parallelismRampInterval), lowMem, 0, swapThroughput{}, 12, 18); ok || jobs != 12 {
		t.Fatal("ramped despite insufficient available memory")
	}
	if jobs, _, ok := ramp.step(t0.Add(2*parallelismRampInterval), healthy, parallelismRampMaxPSI, swapThroughput{}, 12, 18); ok || jobs != 12 {
		t.Fatal("ramped despite PSI at threshold")
	}
	if jobs, _, ok := ramp.step(t0.Add(3*parallelismRampInterval), healthy, 0, swapThroughput{}, 12, 18); ok || jobs != 12 {
		t.Fatal("did not reset stability timer after unhealthy samples")
	}
}

func TestParallelismRampPausesDuringSwapThrash(t *testing.T) {
	t0 := time.Unix(200, 0)
	healthy := MemorySnapshot{Total: 32 * gibibyte, Available: 20 * gibibyte}
	thrashing := swapThroughput{inBps: swapInThrashBytesPerSec}
	var ramp parallelismRamp

	ramp.step(t0, healthy, 0, swapThroughput{}, 12, 18)
	if jobs, _, ok := ramp.step(t0.Add(parallelismRampInterval), healthy, 0, thrashing, 12, 18); ok || jobs != 12 {
		t.Fatal("ramped while swap-in thrashing was active")
	}
	if jobs, _, ok := ramp.step(t0.Add(2*parallelismRampInterval), healthy, 0, swapThroughput{}, 12, 18); ok || jobs != 12 {
		t.Fatal("failed to restart healthy timer after swap cleared")
	}
	if jobs, _, ok := ramp.step(t0.Add(3*parallelismRampInterval), healthy, 0, swapThroughput{}, 12, 18); !ok || jobs != 15 {
		t.Fatalf("failed to resume ramp after clean window: (%d, %t)", jobs, ok)
	}
}

func TestSwapRateTrackerRatesAndCounterReset(t *testing.T) {
	t0 := time.Unix(200, 0)
	tracker := swapRateTracker{pageBytes: 4096}

	if r := tracker.sample(t0, MemorySnapshot{SwapInPage: 100, SwapOutPage: 200}); r.isThrashing() {
		t.Fatal("initial baseline sample must not report thrashing")
	}
	// +2 MiB/s swap-in (512 pages), +8 MiB/s swap-out (2048 pages): both below thresholds.
	r := tracker.sample(t0.Add(time.Second), MemorySnapshot{SwapInPage: 612, SwapOutPage: 2248})
	if math.Abs(r.inBps-2*1024*1024) > 1 || math.Abs(r.outBps-8*1024*1024) > 1 {
		t.Fatalf("unexpected rates: in=%.0f out=%.0f", r.inBps, r.outBps)
	}
	if r.isThrashing() {
		t.Fatal("sub-threshold swap rates reported as thrashing")
	}
	// Counter regression (e.g. vmstat reset) must yield zero instead of underflow.
	if r := tracker.sample(t0.Add(2*time.Second), MemorySnapshot{SwapInPage: 1, SwapOutPage: 1}); r.isThrashing() || r.inBps != 0 || r.outBps != 0 {
		t.Fatalf("counter regression produced invalid rates: %+v", r)
	}
	// +16 MiB/s swap-out (4096 pages) triggers thrashing.
	if r := tracker.sample(t0.Add(3*time.Second), MemorySnapshot{SwapInPage: 1, SwapOutPage: 4097}); !r.isThrashing() {
		t.Fatal("threshold swap-out rate was not detected as thrashing")
	}
}

func TestPressureGuardRejectsInvalidMemory(t *testing.T) {
	var guard memoryPressureGuard
	for _, memory := range []MemorySnapshot{{}, {Total: 32 * gibibyte, Available: -1}} {
		guard.since = time.Unix(1, 0)
		if guard.observe(time.Unix(100, 0), memory, 100, swapThroughput{}, true) || !guard.since.IsZero() {
			t.Fatal("invalid observation caused recovery")
		}
	}
}

func TestPressureGuardRequiresSustainedPressure(t *testing.T) {
	start := time.Unix(100, 0)
	memory := MemorySnapshot{Total: 32 * gibibyte, Available: 2 * gibibyte}
	var guard memoryPressureGuard
	for i := 0; i < 3; i++ {
		if guard.observe(start.Add(time.Duration(i)*2*time.Second), memory, 46, swapThroughput{}, false) {
			t.Fatal("transient pressure stopped the build")
		}
	}
	if !guard.observe(start.Add(6*time.Second), memory, 46, swapThroughput{}, false) {
		t.Fatal("observed pre-oomd pressure did not stop the build")
	}
}

func TestPressureGuardStopsBeforeOOMDWithAvailableMemory(t *testing.T) {
	start := time.Unix(100, 0)
	memory := MemorySnapshot{Total: 32 * gibibyte, Available: 7 * gibibyte}
	var guard memoryPressureGuard
	if guard.observe(start, memory, 40, swapThroughput{}, false) {
		t.Fatal("pressure without concurrent linkers stopped the build")
	}
	for i := 0; i < 3; i++ {
		if guard.observe(start.Add(time.Duration(i)*2*time.Second), memory, 40, swapThroughput{}, true) {
			t.Fatal("transient pressure stopped the build")
		}
	}
	if !guard.observe(start.Add(6*time.Second), memory, 40, swapThroughput{}, true) {
		t.Fatal("sustained pressure above oomd limit did not stop the build")
	}
}

func TestPressureGuardSwapWithPSIWindow(t *testing.T) {
	t0 := time.Unix(200, 0)
	thrash := swapThroughput{inBps: swapInThrashBytesPerSec}
	var guard memoryPressureGuard

	// Swap activity with sub-20 PSI should not trigger pressure even when memory is tighter.
	for _, avail := range []int64{20 * gibibyte, 8 * gibibyte} {
		snap := MemorySnapshot{Total: 32 * gibibyte, Available: avail}
		for step := 0; step < 20; step++ {
			if guard.observe(t0.Add(time.Duration(step*2)*time.Second), snap, 15, thrash, false) {
				t.Fatalf("triggered with PSI=15 and avail=%d", avail)
			}
		}
	}

	// Sustained PSI>=20 + swap thrashing must trip after memoryPressureDuration (20s),
	// even if MemAvailable still appears high (reclaim stalls).
	for _, tc := range []struct {
		avail int64
		psi   float64
	}{
		{8 * gibibyte, 25},
		{14 * gibibyte, 32.5},
	} {
		guard = memoryPressureGuard{}
		snap := MemorySnapshot{Total: 32 * gibibyte, Available: tc.avail}
		for sec := 0; sec < 20; sec += 2 {
			if guard.observe(t0.Add(time.Duration(sec)*time.Second), snap, tc.psi, thrash, false) {
				t.Fatalf("tripped prematurely at %ds for %+v", sec, tc)
			}
		}
		if !guard.observe(t0.Add(20*time.Second), snap, tc.psi, thrash, false) {
			t.Fatalf("did not trip at 20s for %+v", tc)
		}
		if guard.observe(t0.Add(22*time.Second), snap, 0, thrash, false) || !guard.since.IsZero() {
			t.Fatal("timer did not clear once PSI dropped to zero")
		}
	}
}

func TestPressureGuardStopsOOMDPressureWithoutLinkers(t *testing.T) {
	start := time.Unix(100, 0)
	memory := MemorySnapshot{Total: 32577777664, Available: 7862628352}
	var guard memoryPressureGuard
	for i := 0; i < 3; i++ {
		if guard.observe(start.Add(time.Duration(i)*2*time.Second), memory, 63.49, swapThroughput{}, false) {
			t.Fatal("transient memory pressure stopped the build")
		}
	}
	if !guard.observe(start.Add(6*time.Second), memory, 63.49, swapThroughput{}, false) {
		t.Fatal("sustained pressure matching the oomd kill was ignored")
	}
}

func TestPressureGuardResetsAfterRecovery(t *testing.T) {
	start := time.Unix(100, 0)
	memory := MemorySnapshot{Total: 32 * gibibyte, Available: 2 * gibibyte}
	var guard memoryPressureGuard
	guard.observe(start, memory, 25, swapThroughput{}, false)
	if guard.observe(start.Add(10*time.Second), memory, 0, swapThroughput{}, false) {
		t.Fatal("low free memory without stalls is not an OOM prediction")
	}
	if guard.observe(start.Add(12*time.Second), memory, 25, swapThroughput{}, false) {
		t.Fatal("reused stale pressure interval")
	}
}

func TestPressureGuardAllowsHealthyParallelism(t *testing.T) {
	var guard memoryPressureGuard
	memory := MemorySnapshot{Total: 32 * gibibyte, Available: 12 * gibibyte}
	for i := 0; i < 100; i++ {
		if guard.observe(time.Unix(int64(i+100), 0), memory, 40, swapThroughput{}, true) {
			t.Fatal("plenty of available memory should not stop the build")
		}
	}
}

func TestPressureGuardAllowsExtremePSIWithFreeMemory(t *testing.T) {
	start := time.Unix(100, 0)
	memory := MemorySnapshot{Total: 32577765376, Available: 17234452480}
	var guard memoryPressureGuard
	for i := 0; i < 30; i++ {
		if guard.observe(start.Add(time.Duration(i)*2*time.Second), memory, 65.60, swapThroughput{}, true) {
			t.Fatal("PSI alone stopped the build despite available memory")
		}
	}
	memory.Available = 2 * gibibyte
	if guard.observe(start.Add(time.Minute), memory, 65.60, swapThroughput{}, true) {
		t.Fatal("high-PSI samples with free memory started the low-memory timer")
	}
	if !guard.observe(start.Add(time.Minute+6*time.Second), memory, 65.60, swapThroughput{}, true) {
		t.Fatal("sustained low memory no longer stops the build")
	}
}

func TestPressureGuardStopsMemoryExhaustionWithoutPSI(t *testing.T) {
	start := time.Unix(100, 0)
	memory := MemorySnapshot{Total: 32 * gibibyte, Available: gibibyte / 4}
	var guard memoryPressureGuard
	if guard.observe(start, memory, 0, swapThroughput{}, false) {
		t.Fatal("single observation stopped the build")
	}
	if !guard.observe(start.Add(6*time.Second), memory, 0, swapThroughput{}, false) {
		t.Fatal("memory exhaustion without PSI did not stop the build")
	}
}

func TestMemoryRecoveryGuardRequiresStableRecovery(t *testing.T) {
	healthy := MemorySnapshot{Total: 32 * gibibyte, Available: 20 * gibibyte}
	var guard memoryRecoveryGuard
	for i := 1; i < memoryRecoverySamples; i++ {
		if guard.observe(healthy, memoryRecoveryPSI) {
			t.Fatal("unstable recovery was accepted")
		}
	}
	if !guard.observe(healthy, memoryRecoveryPSI) {
		t.Fatal("stable recovery was not accepted")
	}
}

func TestMemoryRecoveryGuardResetsOnPressure(t *testing.T) {
	healthy := MemorySnapshot{Total: 32 * gibibyte, Available: 20 * gibibyte}
	pressured := MemorySnapshot{Total: 32 * gibibyte, Available: 2 * gibibyte}
	var guard memoryRecoveryGuard
	guard.observe(healthy, 0)
	guard.observe(healthy, 0)
	if guard.observe(pressured, 0) {
		t.Fatal("low memory was accepted as recovered")
	}
	if guard.observe(healthy, 0) {
		t.Fatal("recovery samples survived renewed pressure")
	}
	if guard.observe(healthy, memoryRecoveryPSI+1) {
		t.Fatal("high PSI was accepted as recovered")
	}
}

func TestReplaceParallelArgsPreservesBuildInputs(t *testing.T) {
	for _, args := range [][]string{
		{"-j18", "Settings", "A=B"},
		{"-j", "18", "Settings", "A=B"},
		{"Settings", "A=B"},
	} {
		if got := replaceParallelArgs(args, 12); !reflect.DeepEqual(got, []string{"-j12", "Settings", "A=B"}) {
			t.Fatalf("args %v became %v", args, got)
		}
	}
	if got := replaceParallelArgs([]string{"--", "-j18"}, 12); !reflect.DeepEqual(got, []string{"-j12", "--", "-j18"}) {
		t.Fatalf("modified target after --: %v", got)
	}
}
