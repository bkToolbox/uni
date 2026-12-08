// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	sysmonWarmupDelay    = 200 * time.Millisecond
	sysmonSampleInterval = 500 * time.Millisecond
)

type cpuStat struct {
	total  uint64
	busy   uint64
	idle   uint64
	iowait uint64
}

type memInfo struct {
	Total         int64
	Free          int64
	Available     int64
	Used          int64
	Buffers       int64
	Cached        int64
	SReclaimable  int64
	Shmem         int64
	SwapTotal     int64
	SwapFree      int64
	SwapCached    int64
	SwapUsed      int64
	HaveAvailable bool
}

type SystemMetrics struct {
	CPUPercent       float64
	IOWaitPercent    float64
	CPUSampled       bool
	Load             loadSnapshot
	LoadOK           bool
	MemoryTotal      int64
	MemoryAvailable  int64
	MemoryUsed       int64
	SwapTotal        int64
	SwapFree         int64
	SwapCached       int64
	SwapUsed         int64
	MemoryOK         bool
	DiskAvailable    int64
	DiskAvailableSet bool
}

// readCPUStat parses the aggregate "cpu" line of /proc/stat:
// cpu user nice system idle iowait irq softirq steal [guest guest_nice]
// guest and guest_nice are already accounted for inside user and nice.
func readCPUStat() (cpuStat, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuStat{}, err
	}
	line, _, _ := strings.Cut(string(data), "\n")
	var stat cpuStat
	var parseErr error
	idx := 0
	for field := range strings.FieldsSeq(line) {
		if idx == 0 {
			if field != "cpu" {
				return cpuStat{}, fmt.Errorf("invalid /proc/stat cpu line")
			}
			idx++
			continue
		}
		if idx > 8 {
			break
		}
		val, err := strconv.ParseUint(field, 10, 64)
		if err != nil && parseErr == nil {
			parseErr = err
		}
		switch idx {
		case 1, 2, 3, 6, 7, 8: // user, nice, system, irq, softirq, steal
			stat.busy += val
		case 4: // idle
			stat.idle = val
		case 5: // iowait
			stat.iowait = val
		}
		idx++
	}
	if idx < 5 {
		return cpuStat{}, fmt.Errorf("invalid /proc/stat cpu line")
	}
	if parseErr != nil {
		return cpuStat{}, parseErr
	}
	stat.total = stat.busy + stat.idle + stat.iowait
	return stat, nil
}

// calcCPUUsage computes busy and iowait percentages from two /proc/stat snapshots.
// Computing each delta monotonically avoids underflow when tickless kernels
// briefly report a slightly lower iowait counter.
func calcCPUUsage(current, previous cpuStat) (cpuPercent, ioWaitPercent float64, ok bool) {
	busyDelta := counterDelta(current.busy, previous.busy)
	idleDelta := counterDelta(current.idle, previous.idle)
	ioWaitDelta := counterDelta(current.iowait, previous.iowait)
	totalDelta := busyDelta + idleDelta + ioWaitDelta
	if totalDelta == 0 {
		return 0, 0, false
	}
	cpuPercent = 100.0 * float64(busyDelta) / float64(totalDelta)
	ioWaitPercent = 100.0 * float64(ioWaitDelta) / float64(totalDelta)
	if cpuPercent < 0 {
		cpuPercent = 0
	} else if cpuPercent > 100 {
		cpuPercent = 100
	}
	if ioWaitPercent < 0 {
		ioWaitPercent = 0
	} else if ioWaitPercent > 100 {
		ioWaitPercent = 100
	}
	return cpuPercent, ioWaitPercent, true
}

func readMemInfo() (memInfo, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return memInfo{}, err
	}
	var info memInfo
	for line := range strings.SplitSeq(string(data), "\n") {
		var name, raw string
		for field := range strings.FieldsSeq(line) {
			if name == "" {
				name = field
			} else {
				raw = field
				break
			}
		}
		if name == "" || raw == "" {
			continue
		}
		switch name {
		case "MemTotal:", "MemFree:", "MemAvailable:", "Buffers:", "Cached:",
			"SReclaimable:", "Shmem:", "SwapTotal:", "SwapFree:", "SwapCached:":
			val, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || val < 0 {
				continue
			}
			bytes := val * 1024
			switch name {
			case "MemTotal:":
				info.Total = bytes
			case "MemFree:":
				info.Free = bytes
			case "MemAvailable:":
				info.Available = bytes
				info.HaveAvailable = true
			case "Buffers:":
				info.Buffers = bytes
			case "Cached:":
				info.Cached = bytes
			case "SReclaimable:":
				info.SReclaimable = bytes
			case "Shmem:":
				info.Shmem = bytes
			case "SwapTotal:":
				info.SwapTotal = bytes
			case "SwapFree:":
				info.SwapFree = bytes
			case "SwapCached:":
				info.SwapCached = bytes
			}
		}
	}
	if !info.HaveAvailable {
		avail := info.Free + info.Buffers + info.Cached + info.SReclaimable - info.Shmem
		if avail < 0 {
			avail = info.Free
		}
		if info.Total > 0 && avail > info.Total {
			avail = info.Total
		}
		info.Available = avail
	}
	if info.Total > 0 {
		used := info.Total - info.Available
		if used < 0 {
			used = 0
		} else if used > info.Total {
			used = info.Total
		}
		info.Used = used
	}
	if info.SwapTotal > 0 {
		swapUsed := info.SwapTotal - info.SwapFree
		if swapUsed < 0 {
			swapUsed = 0
		} else if swapUsed > info.SwapTotal {
			swapUsed = info.SwapTotal
		}
		info.SwapUsed = swapUsed
	}
	return info, nil
}

func readDiskFreeBytes(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	blockSize := uint64(stat.Frsize)
	if blockSize == 0 {
		blockSize = uint64(stat.Bsize)
	}
	if blockSize == 0 || stat.Bavail == 0 {
		return 0, nil
	}
	if stat.Bavail > math.MaxInt64/blockSize {
		return math.MaxInt64, nil
	}
	return int64(stat.Bavail * blockSize), nil
}

type systemSampler struct {
	outDir string
	sink   func(SystemMetrics)

	prevCPU     cpuStat
	havePrevCPU bool

	stop chan struct{}
	done chan struct{}
	once sync.Once
}

func startSystemSampler(outDir string, sink func(SystemMetrics)) *systemSampler {
	s := &systemSampler{
		outDir: outDir,
		sink:   sink,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	s.sample()
	go s.loop()
	return s
}

func (s *systemSampler) loop() {
	defer close(s.done)
	warmup := time.NewTimer(sysmonWarmupDelay)
	select {
	case <-s.stop:
		warmup.Stop()
		return
	case <-warmup.C:
		s.sample()
	}
	ticker := time.NewTicker(sysmonSampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.sample()
		}
	}
}

func (s *systemSampler) sample() {
	if s.sink == nil {
		return
	}
	var m SystemMetrics
	if cur, err := readCPUStat(); err == nil {
		if s.havePrevCPU {
			if cpuPct, ioPct, ok := calcCPUUsage(cur, s.prevCPU); ok {
				m.CPUPercent = cpuPct
				m.IOWaitPercent = ioPct
				m.CPUSampled = true
			}
		}
		s.prevCPU = cur
		s.havePrevCPU = true
	}
	if load, err := readLoadSnapshot(); err == nil {
		m.Load = load
		m.LoadOK = true
	}
	if mem, err := readMemInfo(); err == nil {
		m.MemoryTotal = mem.Total
		m.MemoryAvailable = mem.Available
		m.MemoryUsed = mem.Used
		m.SwapTotal = mem.SwapTotal
		m.SwapFree = mem.SwapFree
		m.SwapCached = mem.SwapCached
		m.SwapUsed = mem.SwapUsed
		m.MemoryOK = true
	}
	if s.outDir != "" {
		if free, err := readDiskFreeBytes(s.outDir); err == nil {
			m.DiskAvailable = free
			m.DiskAvailableSet = true
		}
	}
	s.sink(m)
}

func (s *systemSampler) close() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		close(s.stop)
	})
	<-s.done
}
