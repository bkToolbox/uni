// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func ninjaToolSourceNewer(sourceDir, binaryPath string) (bool, error) {
	binaryInfo, err := os.Stat(binaryPath)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	newer := false
	err = filepath.WalkDir(sourceDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || entry.Name() == "build" {
				return filepath.SkipDir
			}
			return nil
		}
		extension := filepath.Ext(path)
		if extension != ".cc" && extension != ".h" && extension != ".py" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(binaryInfo.ModTime()) {
			newer = true
			return fs.SkipAll
		}
		return nil
	})
	return newer, err
}

func verifyAssumeExistingNinja(binaryPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binaryPath, "-d", "list")
	output, _ := command.CombinedOutput()
	if !bytes.Contains(output, []byte("assumeexisting")) ||
		!bytes.Contains(output, []byte("except API validation outputs")) {
		return fmt.Errorf("executor does not expose API-safe assumeexisting mode")
	}
	return nil
}

func n2SourceNewer(sourceDir, binaryPath string) (bool, error) {
	binaryInfo, err := os.Stat(binaryPath)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	newer := false
	err = filepath.WalkDir(sourceDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			name := entry.Name()
			if name == ".git" || name == "target" || name == "benches" || name == "doc" || name == "tests" {
				return filepath.SkipDir
			}
			return nil
		}
		name := entry.Name()
		extension := filepath.Ext(name)
		if extension != ".rs" && extension != ".proto" && name != "Cargo.toml" && name != "Cargo.lock" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(binaryInfo.ModTime()) {
			newer = true
			return fs.SkipAll
		}
		return nil
	})
	return newer, err
}

func verifyUniN2Executor(binaryPath string) error {
	if err := verifyAssumeExistingNinja(binaryPath); err != nil {
		return err
	}
	if !executorSupportsParallelismFile(binaryPath) {
		return fmt.Errorf("n2 executor does not expose --parallelism-file")
	}
	return nil
}

func compareNumericVersions(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var ai, bi int
		if i < len(as) {
			ai, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			bi, _ = strconv.Atoi(bs[i])
		}
		if ai != bi {
			if ai < bi {
				return -1
			}
			return 1
		}
	}
	return strings.Compare(a, b)
}

func findRustToolchain(top string) (cargoPath, rustcPath string, err error) {
	if top != "" {
		base := filepath.Join(top, "prebuilts", "rust-toolchain", "linux-x86")
		entries, readErr := os.ReadDir(base)
		if readErr == nil {
			var versions []string
			for _, entry := range entries {
				if entry.IsDir() {
					versions = append(versions, entry.Name())
				}
			}
			sort.Slice(versions, func(i, j int) bool {
				return compareNumericVersions(versions[i], versions[j]) > 0
			})
			for _, version := range versions {
				binDir := filepath.Join(base, version, "bin")
				cargo := filepath.Join(binDir, "cargo")
				rustc := filepath.Join(binDir, "rustc")
				if cInfo, cErr := os.Stat(cargo); cErr == nil && !cInfo.IsDir() && cInfo.Mode()&0111 != 0 {
					if rInfo, rErr := os.Stat(rustc); rErr == nil && !rInfo.IsDir() && rInfo.Mode()&0111 != 0 {
						return cargo, rustc, nil
					}
				}
			}
		}
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		return "", "", fmt.Errorf("Rust toolchain not found in prebuilts/rust-toolchain or PATH: %w", err)
	}
	rustc, _ := exec.LookPath("rustc")
	return cargo, rustc, nil
}

func stripExecutableInPlace(path string) {
	stripBin, err := exec.LookPath("strip")
	if err != nil {
		return
	}
	_ = exec.Command(stripBin, path).Run()
}

func ensureN2Executor(top, outDir string) (string, error) {
	sourceDir := filepath.Join(top, "build", "n2")
	manifestPath := filepath.Join(sourceDir, "Cargo.toml")
	_, hasSource := os.Stat(manifestPath)
	if hasSource != nil {
		if prebuilt, err := resolveExecutorPath("n2", top); err == nil {
			if verifyUniN2Executor(prebuilt) == nil {
				return prebuilt, nil
			}
		}
		return "", fmt.Errorf("custom n2 source is unavailable: %w", hasSource)
	}

	binaryPath := filepath.Join(outDir, "host", "linux-x86", "bin", "n2")
	rebuild, err := n2SourceNewer(sourceDir, binaryPath)
	if err != nil {
		return "", err
	}
	if !rebuild {
		if verifyUniN2Executor(binaryPath) == nil {
			return binaryPath, nil
		}
	}

	cargoPath, rustcPath, err := findRustToolchain(top)
	if err != nil {
		if prebuilt, preErr := resolveExecutorPath("n2", top); preErr == nil && verifyUniN2Executor(prebuilt) == nil {
			return prebuilt, nil
		}
		return "", err
	}
	targetDir := filepath.Join(outDir, "uni", "n2-target")
	if err := os.MkdirAll(filepath.Dir(binaryPath), 0777); err != nil {
		return "", err
	}
	fmt.Printf("uni: build n2 from build/n2\n")
	command := exec.Command(cargoPath, "build", "--release", "--manifest-path", manifestPath, "--target-dir", targetDir)
	command.Dir = sourceDir
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	envOverrides := []string{}
	if rustcPath != "" {
		envOverrides = append(envOverrides, "RUSTC="+rustcPath)
		binDir := filepath.Dir(rustcPath)
		if currentPath := os.Getenv("PATH"); currentPath != "" {
			envOverrides = append(envOverrides, "PATH="+binDir+string(os.PathListSeparator)+currentPath)
		} else {
			envOverrides = append(envOverrides, "PATH="+binDir)
		}
	}
	if len(envOverrides) > 0 {
		command.Env = overrideEnvironment(os.Environ(), envOverrides...)
	}
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("build n2 executor: %w", err)
	}
	builtBinary := filepath.Join(targetDir, "release", "n2")
	if err := verifyUniN2Executor(builtBinary); err != nil {
		return "", err
	}
	staged := binaryPath + ".tmp"
	if err := cloneOrCopyFileAtomic(builtBinary, staged); err != nil {
		return "", err
	}
	stripExecutableInPlace(staged)
	if err := os.Chmod(staged, 0755); err != nil {
		_ = os.Remove(staged)
		return "", err
	}
	if err := renameAndSync(staged, binaryPath); err != nil {
		_ = os.Remove(staged)
		return "", err
	}
	_ = os.RemoveAll(targetDir)
	return binaryPath, nil
}

func (runner *commandRunner) prepareAssumeExistingExecutor(outDir string) (string, error) {
	executor := runner.phasedNinja
	if configured, _ := environmentValue(runner.baseEnv, "UNI_NINJA_BIN"); configured != "" {
		executor = configured
	}
	if executor != "ninja" {
		if binary, err := resolveExecutorPath(executor, runner.top); err == nil {
			if verifyAssumeExistingNinja(binary) == nil {
				return binary, nil
			}
		}
	}
	if binary, err := ensureN2Executor(runner.top, outDir); err == nil {
		return binary, nil
	}
	return ensureAssumeExistingNinja(runner.top, outDir)
}

func ensureAssumeExistingNinja(top, outDir string) (string, error) {
	sourceDir := filepath.Join(top, "external", "ninja")
	configurePath := filepath.Join(sourceDir, "configure.py")
	if _, err := os.Stat(configurePath); err != nil {
		if binary, n2Err := ensureN2Executor(top, outDir); n2Err == nil {
			return binary, nil
		}
		return "", fmt.Errorf("custom Ninja source is unavailable: %w", err)
	}
	buildDir := filepath.Join(outDir, "uwuCLI", "ninja-assume-existing")
	builtBinary := filepath.Join(buildDir, "ninja")
	binaryPath := filepath.Join(outDir, "uwuCLI", "bin", "ninja-assume-existing")
	rebuild, err := ninjaToolSourceNewer(sourceDir, binaryPath)
	if err != nil {
		return "", err
	}
	if !rebuild {
		if err := verifyAssumeExistingNinja(binaryPath); err == nil {
			return binaryPath, nil
		}
	}
	if err := os.MkdirAll(buildDir, 0777); err != nil {
		return "", err
	}
	pythonPath := filepath.Join(top, "prebuilts", "build-tools", "path", "linux-x86", "python3")
	compilerPath := filepath.Join(top, "prebuilts", "clang", "host", "linux-x86", "clang-r584948b", "bin", "clang++")
	archiverPath := filepath.Join(filepath.Dir(compilerPath), "llvm-ar")
	for _, path := range []string{pythonPath, compilerPath, archiverPath} {
		if info, err := os.Stat(path); err != nil || info.Mode()&0111 == 0 {
			return "", fmt.Errorf("required Ninja build tool is unavailable: %s", path)
		}
	}
	fmt.Printf("uni: build Ninja compatibility executor\n")
	command := exec.Command(pythonPath, configurePath, "--bootstrap", "--with-python="+pythonPath)
	command.Dir = buildDir
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	command.Env = overrideEnvironment(os.Environ(),
		"CXX="+compilerPath,
		"AR="+archiverPath,
		"CXXFLAGS="+strings.TrimSpace(os.Getenv("CXXFLAGS")))
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("build assume-existing Ninja: %w", err)
	}
	if err := verifyAssumeExistingNinja(builtBinary); err != nil {
		return "", err
	}
	if err := cloneOrCopyFileAtomic(builtBinary, binaryPath); err != nil {
		return "", err
	}
	return binaryPath, nil
}
