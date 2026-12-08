// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestNinjaToolSourceNewer(t *testing.T) {
	directory := t.TempDir()
	sourceDir := filepath.Join(directory, "source")
	if err := os.MkdirAll(filepath.Join(sourceDir, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(sourceDir, "src", "graph.cc")
	binaryPath := filepath.Join(directory, "ninja")
	if err := os.WriteFile(sourcePath, []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binaryPath, []byte("binary"), 0755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(sourcePath, now.Add(-time.Second), now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(binaryPath, now, now); err != nil {
		t.Fatal(err)
	}
	newer, err := ninjaToolSourceNewer(sourceDir, binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if newer {
		t.Fatal("older source forced a Ninja rebuild")
	}
	if err := os.Chtimes(sourcePath, now.Add(time.Second), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	newer, err = ninjaToolSourceNewer(sourceDir, binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if !newer {
		t.Fatal("newer source did not force a Ninja rebuild")
	}
}

func TestPrepareAssumeExistingExecutorPreservesExplicitBinary(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "executor")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' 'assumeexisting, except API validation outputs'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	runner := &commandRunner{top: directory, phasedNinja: "ninja", baseEnv: []string{"UNI_NINJA_BIN=" + binary}}
	selected, err := runner.prepareAssumeExistingExecutor(directory)
	if err != nil || selected != binary {
		t.Fatalf("selected executor = %q, error = %v", selected, err)
	}
}

func TestVerifyAssumeExistingRejectsUnsafeCapability(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "executor")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' 'assumeexisting trust unlogged outputs'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if verifyAssumeExistingNinja(binary) == nil {
		t.Fatal("accepted executor without API-safe reuse")
	}
}

func TestFindRustToolchainPrefersNewestPrebuilt(t *testing.T) {
	top := t.TempDir()
	for _, version := range []string{"1.95.0", "1.96.0"} {
		binDir := filepath.Join(top, "prebuilts", "rust-toolchain", "linux-x86", version, "bin")
		if err := os.MkdirAll(binDir, 0755); err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"cargo", "rustc"} {
			if err := os.WriteFile(filepath.Join(binDir, tool), []byte("#!/bin/sh\n"), 0755); err != nil {
				t.Fatal(err)
			}
		}
	}
	cargo, rustc, err := findRustToolchain(top)
	if err != nil {
		t.Fatal(err)
	}
	wantCargo := filepath.Join(top, "prebuilts", "rust-toolchain", "linux-x86", "1.96.0", "bin", "cargo")
	wantRustc := filepath.Join(top, "prebuilts", "rust-toolchain", "linux-x86", "1.96.0", "bin", "rustc")
	if cargo != wantCargo || rustc != wantRustc {
		t.Fatalf("toolchain = (%q, %q), want (%q, %q)", cargo, rustc, wantCargo, wantRustc)
	}
}

func TestDefaultLocalExecutorPrefersEnhancedN2(t *testing.T) {
	top := t.TempDir()
	n2Bin := filepath.Join(top, "prebuilts", "bktoolbox", "linux-x86", "bin", "n2")
	if err := os.MkdirAll(filepath.Dir(n2Bin), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n2Bin, []byte("#!/bin/sh\nprintf '%s\\n' '--parallelism-file'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveExecutorPath("n2", top); err != nil || got != n2Bin {
		t.Fatalf("resolveExecutorPath(\"n2\") = (%q, %v), want %q", got, err, n2Bin)
	}
	if got := phasedNinjaExecutorForTree("", top); got != "n2" {
		t.Fatalf("phasedNinjaExecutorForTree(\"\") = %q, want n2", got)
	}
	if got := phasedNinjaExecutorForTree("siso", top); got != "n2" {
		t.Fatalf("phasedNinjaExecutorForTree(\"siso\") = %q, want n2", got)
	}
	if got := phasedNinjaExecutorForTree("ninja", top); got != "ninja" {
		t.Fatalf("phasedNinjaExecutorForTree(\"ninja\") = %q, want ninja", got)
	}
}

func TestN2DBCheckpointAndRecovery(t *testing.T) {
	outDir := t.TempDir()
	dbPath := filepath.Join(outDir, ".n2_db")
	valid := []byte{'n', '2', 'd', 'b', 2, 0, 0, 0, 1, 2, 3, 4}
	if err := os.WriteFile(dbPath, valid, 0644); err != nil {
		t.Fatal(err)
	}
	if err := checkpointNinjaState(outDir, false, false); err != nil {
		t.Fatal(err)
	}
	// Simulate corrupted/zeroed .n2_db and verify recovery restores the checkpoint.
	if err := os.WriteFile(dbPath, []byte("bad"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := prepareNinjaState(outDir, false); err != nil {
		t.Fatal(err)
	}
	recovered, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(recovered) != string(valid) {
		t.Fatalf("recovered .n2_db = %x, want %x", recovered, valid)
	}
}

func TestEnsureAssumeExistingNinjaIntegration(t *testing.T) {
	top := os.Getenv("UNI_TEST_TOP")
	if top == "" {
		t.Skip("UNI_TEST_TOP is not set")
	}
	outDir := filepath.Join(t.TempDir(), "out")
	path, err := ensureAssumeExistingNinja(top, outDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyAssumeExistingNinja(path); err != nil {
		t.Fatal(err)
	}
	checkAssumeExistingBehavior(t, path)
	checkRuntimeAdmission(t, path)
	checkExecutorOptions(t, path)
	checkAssumeExistingRunner(t, top, path)
	checkNormalNinjaRunner(t, top, outDir, path)
}

func checkAssumeExistingBehavior(t *testing.T, path string) {
	t.Helper()
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	buildFile := "rule generate\n" +
		"  command = cp input output && printf 'run\\n' >> marker\n" +
		"build output: generate input\n" +
		"rule generate_api\n" +
		"  command = cp input $out && printf 'api\\n' >> api-marker\n" +
		"build out/soong/.intermediates/frameworks/base/api/stubs/generated_api.txt: generate_api input\n"
	if err := os.WriteFile(filepath.Join(workspace, "build.ninja"), []byte(buildFile), 0644); err != nil {
		t.Fatal(err)
	}
	inputPath := filepath.Join(workspace, "input")
	outputPath := filepath.Join(workspace, "output")
	markerPath := filepath.Join(workspace, "marker")
	if err := os.WriteFile(inputPath, []byte("input"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outputPath, []byte("existing"), 0644); err != nil {
		t.Fatal(err)
	}
	runNinja := func(args ...string) {
		command := exec.Command(path, args...)
		command.Dir = workspace
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("Ninja failed: %v\n%s", err, output)
		}
	}
	runNinja("output")
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("normal Ninja trusted an unlogged output: %v", err)
	}
	for _, candidate := range []string{filepath.Join(workspace, ".ninja_log"), markerPath} {
		if err := os.Remove(candidate); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(outputPath, future, future); err != nil {
		t.Fatal(err)
	}
	runNinja("-d", "assumeexisting", "output")
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("assumeexisting rebuilt an existing output: %v", err)
	}
	newerInput := future.Add(2 * time.Second)
	if err := os.Chtimes(inputPath, newerInput, newerInput); err != nil {
		t.Fatal(err)
	}
	runNinja("-d", "assumeexisting", "output")
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("assumeexisting ignored a newer input: %v", err)
	}
	apiOutput := filepath.Join(workspace, "out/soong/.intermediates/frameworks/base/api/stubs/generated_api.txt")
	if err := os.MkdirAll(filepath.Dir(apiOutput), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(apiOutput, []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(apiOutput, newerInput.Add(2*time.Second), newerInput.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	runNinja("-d", "assumeexisting", "out/soong/.intermediates/frameworks/base/api/stubs/generated_api.txt")
	if _, err := os.Stat(filepath.Join(workspace, "api-marker")); err != nil {
		t.Fatalf("assumeexisting trusted an API output missing from the build log: %v", err)
	}
}
