// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

type moduleInfoEntry struct {
	Class     []string `json:"class"`
	Installed []string `json:"installed"`
}

type adbDeviceEntry struct {
	serial string
	state  string
}

func resolveModuleAPKs(sourceRoot, productOut, module string) ([]string, error) {
	infoPath := filepath.Join(productOut, "module-info.json")
	raw, err := os.ReadFile(infoPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", infoPath, err)
	}
	var index map[string]moduleInfoEntry
	if err := json.Unmarshal(raw, &index); err != nil {
		return nil, fmt.Errorf("decode %s: %w", infoPath, err)
	}
	entry, found := index[module]
	if !found {
		return nil, fmt.Errorf("module %q not found in %s", module, infoPath)
	}
	if !slices.Contains(entry.Class, "APPS") {
		return nil, fmt.Errorf("module %q is not an APPS target (classes: %s)", module, strings.Join(entry.Class, ", "))
	}

	seen := make(map[string]struct{}, len(entry.Installed))
	apks := make([]string, 0, len(entry.Installed))
	for _, rel := range entry.Installed {
		if !strings.EqualFold(filepath.Ext(rel), ".apk") {
			continue
		}
		candidate := rel
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(sourceRoot, candidate)
		}
		candidate = filepath.Clean(candidate)
		if _, dup := seen[candidate]; dup {
			continue
		}
		st, err := os.Stat(candidate)
		if err != nil {
			return nil, fmt.Errorf("APK for %q missing at %s: %w", module, candidate, err)
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("APK for %q is not a regular file: %s", module, candidate)
		}
		seen[candidate] = struct{}{}
		apks = append(apks, candidate)
	}
	if len(apks) == 0 {
		return nil, fmt.Errorf("module %q has no installed APK under %s", module, productOut)
	}
	sort.Strings(apks)
	return apks, nil
}

func parseADBDeviceList(raw string) []adbDeviceEntry {
	var result []adbDeviceEntry
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "List of devices") {
			continue
		}
		cols := strings.Fields(trimmed)
		if len(cols) < 2 {
			continue
		}
		result = append(result, adbDeviceEntry{serial: cols[0], state: cols[1]})
	}
	return result
}

func pickADBSerial(devices []adbDeviceEntry, requested string) (string, error) {
	online := make([]string, 0, len(devices))
	summary := make([]string, 0, len(devices))
	for _, dev := range devices {
		summary = append(summary, fmt.Sprintf("%s (%s)", dev.serial, dev.state))
		if dev.state == "device" {
			online = append(online, dev.serial)
		}
	}

	if requested != "" {
		if slices.Contains(online, requested) {
			return requested, nil
		}
		return "", fmt.Errorf("requested device %q is not online (found: %s)", requested, strings.Join(summary, ", "))
	}

	switch len(online) {
	case 0:
		if len(summary) == 0 {
			return "", fmt.Errorf("no online ADB devices detected")
		}
		return "", fmt.Errorf("no online ADB devices detected (found: %s)", strings.Join(summary, ", "))
	case 1:
		return online[0], nil
	default:
		return "", fmt.Errorf("multiple ADB devices online (%s); specify --target or ANDROID_SERIAL", strings.Join(online, ", "))
	}
}

func buildADBInstallArgs(serial string, apks []string) []string {
	subcmd := "install"
	if len(apks) > 1 {
		subcmd = "install-multiple"
	}
	args := make([]string, 0, 4+len(apks))
	args = append(args, "-s", serial, subcmd, "-r")
	return append(args, apks...)
}

func installTargetAPK(ctx context.Context, sourceRoot string, state State, module, requestedSerial string) error {
	apks, err := resolveModuleAPKs(sourceRoot, state.ProductOut, module)
	if err != nil {
		return err
	}
	adbPath, err := exec.LookPath("adb")
	if err != nil {
		return fmt.Errorf("locate adb: %w", err)
	}
	rawDevices, err := exec.CommandContext(ctx, adbPath, "devices").CombinedOutput()
	if err != nil {
		return fmt.Errorf("query adb devices: %w: %s", err, strings.TrimSpace(string(rawDevices)))
	}

	targetSerial := strings.TrimSpace(requestedSerial)
	if targetSerial == "" {
		targetSerial = strings.TrimSpace(os.Getenv("ANDROID_SERIAL"))
	}
	serial, err := pickADBSerial(parseADBDeviceList(string(rawDevices)), targetSerial)
	if err != nil {
		return err
	}

	fmt.Printf("uni: installing %d APK(s) for %s onto %s\n", len(apks), module, serial)
	cmd := exec.CommandContext(ctx, adbPath, buildADBInstallArgs(serial, apks)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("adb install failed: %w", err)
	}
	return nil
}
