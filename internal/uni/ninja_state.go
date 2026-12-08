// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	ninjaLogHeader   = "# ninja log v5"
	ninjaDepsHeader  = "# ninjadeps\n"
	ninjaDepsVersion = uint32(4)
	n2DBHeader       = "n2db"
	n2DBVersion      = uint32(2)
	ficlone          = 0x40049409
)

type ninjaLogData struct {
	header string
	lines  map[string]string
	order  []string
}

// Keep the fifth field intact, matching the recovery parser's existing behavior.
func ninjaLogFields(line string) (fields [5]string, ok bool) {
	for index := 0; index < len(fields)-1; index++ {
		var found bool
		fields[index], line, found = strings.Cut(line, "\t")
		if !found {
			return fields, false
		}
	}
	fields[len(fields)-1] = line
	return fields, true
}

func readNinjaLog(path string) (ninjaLogData, error) {
	data := ninjaLogData{lines: make(map[string]string)}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return data, nil
	}
	if err != nil {
		return data, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return data, err
		}
		return data, fmt.Errorf("%s has no Ninja log header", path)
	}
	if !strings.HasPrefix(scanner.Text(), "# ninja log v") {
		return data, fmt.Errorf("%s has an unsupported Ninja log header", path)
	}
	data.header = scanner.Text()
	for scanner.Scan() {
		line := scanner.Text()
		fields, valid := ninjaLogFields(line)
		if !valid || fields[3] == "" {
			continue
		}
		output := fields[3]
		if _, exists := data.lines[output]; !exists {
			data.order = append(data.order, output)
		}
		data.lines[output] = line
	}
	if err := scanner.Err(); err != nil {
		return data, err
	}
	return data, nil
}

func mergeNinjaLogs(older, newer ninjaLogData) ninjaLogData {
	if older.header != "" && newer.header != "" && older.header != newer.header {
		return newer
	}
	merged := ninjaLogData{
		header: older.header,
		lines:  make(map[string]string, len(older.lines)+len(newer.lines)),
		order:  make([]string, 0, len(older.lines)+len(newer.lines)),
	}
	if newer.header != "" {
		merged.header = newer.header
	}
	appendData := func(data ninjaLogData) {
		for _, output := range data.order {
			if _, exists := merged.lines[output]; !exists {
				merged.order = append(merged.order, output)
			}
			merged.lines[output] = data.lines[output]
		}
	}
	appendData(older)
	appendData(newer)
	return merged
}

type restatArtifactRule struct {
	dirMarker string
	suffixes  []string
}

var restatAPIArtifactRules = []restatArtifactRule{
	{
		dirMarker: "/exportable/",
		suffixes:  []string{"-stubs.srcjar", "_annotations.zip", "_api.txt", "_removed.txt"},
	},
	{
		dirMarker: "/everything/",
		suffixes:  []string{"_api.txt", "_removed.txt", "api_lint.timestamp", "check_last_released_api.timestamp"},
	},
}

func isRestatAPIArtifact(output string) bool {
	slash := filepath.ToSlash(output)
	if !strings.Contains(slash, "/.intermediates/") {
		return false
	}
	for _, rule := range restatAPIArtifactRules {
		if !strings.Contains(slash, rule.dirMarker) {
			continue
		}
		for _, suffix := range rule.suffixes {
			if strings.HasSuffix(slash, suffix) {
				return true
			}
		}
	}
	return false
}

func apiNinjaOutput(output string) bool {
	normalized := filepath.ToSlash(output)
	if !strings.Contains(normalized, "/.intermediates/") {
		return false
	}
	for _, marker := range []string{
		"_api.txt",
		"_removed.txt",
		"check_current_api.timestamp",
		"check_last_released_api.timestamp",
		"api_lint.timestamp",
	} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return false
}

func ninjaOutputPath(output, outDir string) string {
	if filepath.IsAbs(output) {
		return output
	}
	rel := filepath.FromSlash(output)
	fromTop := filepath.Join(filepath.Dir(outDir), rel)
	if _, err := os.Stat(fromTop); !errors.Is(err, os.ErrNotExist) {
		return fromTop
	}
	return filepath.Join(outDir, rel)
}

func parseNinjaLogMtime(line string) (int64, bool) {
	fields, ok := ninjaLogFields(line)
	if !ok {
		return 0, false
	}
	mtime, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return 0, false
	}
	return mtime, true
}

func filterNinjaLogEntries(data ninjaLogData, keep func(output, line string) bool) ninjaLogData {
	out := ninjaLogData{
		header: data.header,
		lines:  make(map[string]string, len(data.lines)),
		order:  make([]string, 0, len(data.order)),
	}
	for _, output := range data.order {
		line := data.lines[output]
		if !keep(output, line) {
			continue
		}
		out.order = append(out.order, output)
		out.lines[output] = line
	}
	return out
}

func outputMtimeMatchesLog(output string, diskMtime, loggedMtime int64) bool {
	if diskMtime == loggedMtime {
		return true
	}
	// Restat API rules keep existing artifact mtimes when outputs are byte-identical
	// while Ninja records the newer input mtime in .ninja_log.
	return diskMtime < loggedMtime && isRestatAPIArtifact(output)
}

func filterNinjaLogByOutputs(data ninjaLogData, outDir string) ninjaLogData {
	return filterNinjaLogEntries(data, func(output, line string) bool {
		loggedMtime, ok := parseNinjaLogMtime(line)
		if !ok {
			return false
		}
		info, err := os.Stat(ninjaOutputPath(output, outDir))
		if err != nil {
			return false
		}
		return outputMtimeMatchesLog(output, info.ModTime().UnixNano(), loggedMtime)
	})
}

func filterNinjaLogByInterruptedOutputs(data ninjaLogData, outDir string) ninjaLogData {
	return filterNinjaLogEntries(data, func(output, line string) bool {
		loggedMtime, ok := parseNinjaLogMtime(line)
		if !ok {
			return false
		}
		info, err := os.Stat(ninjaOutputPath(output, outDir))
		if err != nil {
			return false
		}
		diskMtime := info.ModTime().UnixNano()
		if diskMtime > loggedMtime && !isRestatAPIArtifact(output) {
			return false
		}
		return true
	})
}

func filterNinjaLogByAPIOutputs(data ninjaLogData, outDir string, apiMismatch bool) ninjaLogData {
	return filterNinjaLogEntries(data, func(output, line string) bool {
		if !apiNinjaOutput(output) {
			return true
		}
		if apiMismatch {
			return false
		}
		loggedMtime, ok := parseNinjaLogMtime(line)
		if !ok {
			return false
		}
		info, err := os.Stat(ninjaOutputPath(output, outDir))
		if err != nil {
			return false
		}
		return outputMtimeMatchesLog(output, info.ModTime().UnixNano(), loggedMtime)
	})
}

func apiSnapshotMismatch(outDir string) (bool, error) {
	top := filepath.Dir(outDir)
	pairs := []struct {
		source string
		output string
	}{
		{"current.txt", "api-stubs-docs-non-updatable"},
		{"system-current.txt", "system-api-stubs-docs-non-updatable"},
		{"module-lib-current.txt", "module-lib-api-stubs-docs-non-updatable"},
		{"test-current.txt", "test-api-stubs-docs-non-updatable"},
		{"removed.txt", "api-stubs-docs-non-updatable"},
		{"system-removed.txt", "system-api-stubs-docs-non-updatable"},
		{"module-lib-removed.txt", "module-lib-api-stubs-docs-non-updatable"},
		{"test-removed.txt", "test-api-stubs-docs-non-updatable"},
	}
	for _, pair := range pairs {
		source := filepath.Join(top, "frameworks/base/core/api", pair.source)
		if _, err := os.Stat(source); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return false, err
		}
		suffix := "_api.txt"
		if strings.HasSuffix(pair.source, "removed.txt") {
			suffix = "_removed.txt"
		}
		output := filepath.Join(outDir, "soong/.intermediates/frameworks/base/api", pair.output,
			"android_common/everything", pair.output+suffix)
		equal, err := filesEqual(source, output)
		if err != nil {
			return false, err
		}
		if !equal {
			return true, nil
		}
	}
	return false, nil
}

func writeNinjaLogAtomic(path string, data ninjaLogData) error {
	if err := os.MkdirAll(filepath.Dir(path), 0777); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".ninja-log-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)

	writer := bufio.NewWriterSize(temporary, 256*1024)
	header := data.header
	if header == "" {
		header = ninjaLogHeader
	}
	if _, err = fmt.Fprintln(writer, header); err == nil {
		for _, output := range data.order {
			if _, err = fmt.Fprintln(writer, data.lines[output]); err != nil {
				break
			}
		}
	}
	if err == nil {
		err = writer.Flush()
	}
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(temporaryPath, 0664); err != nil {
		return err
	}
	return renameAndSync(temporaryPath, path)
}

func renameAndSync(source, destination string) error {
	if err := os.Rename(source, destination); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(destination))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func validNinjaDeps(path string) (bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	header := make([]byte, len(ninjaDepsHeader)+4)
	if _, err := io.ReadFull(file, header); err != nil {
		return false, nil
	}
	return string(header[:len(ninjaDepsHeader)]) == ninjaDepsHeader &&
		binary.LittleEndian.Uint32(header[len(ninjaDepsHeader):]) == ninjaDepsVersion, nil
}

func cloneOrCopyFileAtomic(source, destination string) error {
	sourceFile, err := os.Open(source)
	if err != nil {
		return err
	}
	defer sourceFile.Close()
	info, err := sourceFile.Stat()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0777); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(destination), ".ninja-state-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)

	_, _, cloneErr := syscall.Syscall(syscall.SYS_IOCTL, temporary.Fd(), ficlone, sourceFile.Fd())
	if cloneErr != 0 {
		if err := temporary.Truncate(0); err != nil {
			temporary.Close()
			return err
		}
		if _, err := sourceFile.Seek(0, io.SeekStart); err != nil {
			temporary.Close()
			return err
		}
		if _, err := io.CopyBuffer(temporary, sourceFile, make([]byte, 1024*1024)); err != nil {
			temporary.Close()
			return err
		}
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Chmod(info.Mode().Perm()); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Chtimes(temporaryPath, info.ModTime(), info.ModTime()); err != nil {
		return err
	}
	return renameAndSync(temporaryPath, destination)
}

func filesEqual(first, second string) (bool, error) {
	firstInfo, err := os.Stat(first)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	secondInfo, err := os.Stat(second)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if firstInfo.Size() != secondInfo.Size() {
		return false, nil
	}

	firstFile, err := os.Open(first)
	if err != nil {
		return false, err
	}
	defer firstFile.Close()
	secondFile, err := os.Open(second)
	if err != nil {
		return false, err
	}
	defer secondFile.Close()

	firstBuffer := make([]byte, 256*1024)
	secondBuffer := make([]byte, len(firstBuffer))
	for {
		firstCount, firstErr := firstFile.Read(firstBuffer)
		secondCount, secondErr := secondFile.Read(secondBuffer)
		if firstCount != secondCount || !bytes.Equal(firstBuffer[:firstCount], secondBuffer[:secondCount]) {
			return false, nil
		}
		if errors.Is(firstErr, io.EOF) && errors.Is(secondErr, io.EOF) {
			return true, nil
		}
		if firstErr != nil {
			return false, firstErr
		}
		if secondErr != nil {
			return false, secondErr
		}
	}
}

func ninjaRecoveryDirectory(outDir string) string {
	return filepath.Join(outDir, "uni", ".ninja-state")
}

func ninjaRecoveryRequiredPath(outDir string) string {
	return filepath.Join(ninjaRecoveryDirectory(outDir), ".recovery-required")
}

func markNinjaRecoveryRequired(outDir string) error {
	path := ninjaRecoveryRequiredPath(outDir)
	if err := os.MkdirAll(filepath.Dir(path), 0777); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0664)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func clearNinjaRecoveryRequired(outDir string) error {
	path := ninjaRecoveryRequiredPath(outDir)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func ninjaRecoveryRequired(outDir string) (bool, error) {
	_, err := os.Stat(ninjaRecoveryRequiredPath(outDir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func recoverNinjaLog(outDir string, forceMerge, trustOutput bool) error {
	currentPath := filepath.Join(outDir, ".ninja_log")
	backupPath := filepath.Join(ninjaRecoveryDirectory(outDir), ".ninja_log")
	backup, backupErr := readNinjaLog(backupPath)
	current, currentErr := readNinjaLog(currentPath)
	if backupErr != nil && currentErr != nil {
		return errors.Join(backupErr, currentErr)
	}
	if currentErr != nil && len(backup.lines) == 0 {
		return currentErr
	}
	if backupErr != nil && len(current.lines) == 0 {
		return backupErr
	}
	if backupErr != nil {
		backup = ninjaLogData{lines: make(map[string]string)}
	}
	if currentErr != nil {
		current = ninjaLogData{lines: make(map[string]string)}
	}
	if forceMerge && !trustOutput {
		backup = filterNinjaLogByOutputs(backup, outDir)
		current = filterNinjaLogByOutputs(current, outDir)
	}
	apiMismatch, err := apiSnapshotMismatch(outDir)
	if err != nil {
		return err
	}
	if forceMerge && !trustOutput {
		backup = filterNinjaLogByInterruptedOutputs(backup, outDir)
		current = filterNinjaLogByInterruptedOutputs(current, outDir)
	}
	backup = filterNinjaLogByAPIOutputs(backup, outDir, apiMismatch)
	current = filterNinjaLogByAPIOutputs(current, outDir, apiMismatch)
	merged := mergeNinjaLogs(backup, current)
	if merged.header == "" {
		return nil
	}
	if err := writeNinjaLogAtomic(currentPath, merged); err != nil {
		return err
	}
	return writeNinjaLogAtomic(backupPath, merged)
}

func recoverNinjaDeps(outDir string) error {
	currentPath := filepath.Join(outDir, ".ninja_deps")
	backupPath := filepath.Join(ninjaRecoveryDirectory(outDir), ".ninja_deps")
	backupValid, err := validNinjaDeps(backupPath)
	if err != nil {
		return err
	}
	currentValid, err := validNinjaDeps(currentPath)
	if err != nil {
		return err
	}
	if !backupValid {
		if !currentValid {
			return nil
		}
		return cloneOrCopyFileAtomic(currentPath, backupPath)
	}
	if !currentValid {
		return cloneOrCopyFileAtomic(backupPath, currentPath)
	}
	return nil
}

func checkpointNinjaDeps(outDir string) error {
	currentDeps := filepath.Join(outDir, ".ninja_deps")
	valid, err := validNinjaDeps(currentDeps)
	if err != nil {
		return err
	}
	if !valid {
		if _, statErr := os.Stat(currentDeps); errors.Is(statErr, os.ErrNotExist) {
			return nil
		} else if statErr != nil {
			return statErr
		}
		return fmt.Errorf("%s has an invalid Ninja deps header", currentDeps)
	}
	backupDeps := filepath.Join(ninjaRecoveryDirectory(outDir), ".ninja_deps")
	currentInfo, err := os.Stat(currentDeps)
	if err != nil {
		return err
	}
	backupInfo, backupErr := os.Stat(backupDeps)
	if backupErr == nil && currentInfo.Size() == backupInfo.Size() &&
		currentInfo.ModTime().Equal(backupInfo.ModTime()) {
		return nil
	}
	if backupErr != nil && !errors.Is(backupErr, os.ErrNotExist) {
		return backupErr
	}
	return cloneOrCopyFileAtomic(currentDeps, backupDeps)
}

func validN2DB(path string) (bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	header := make([]byte, len(n2DBHeader)+4)
	if _, err := io.ReadFull(file, header); err != nil {
		return false, nil
	}
	return string(header[:len(n2DBHeader)]) == n2DBHeader &&
		binary.LittleEndian.Uint32(header[len(n2DBHeader):]) == n2DBVersion, nil
}

func recoverN2DB(outDir string) error {
	currentPath := filepath.Join(outDir, ".n2_db")
	backupPath := filepath.Join(ninjaRecoveryDirectory(outDir), ".n2_db")
	backupValid, err := validN2DB(backupPath)
	if err != nil {
		return err
	}
	currentValid, err := validN2DB(currentPath)
	if err != nil {
		return err
	}
	if !backupValid {
		if !currentValid {
			return nil
		}
		return cloneOrCopyFileAtomic(currentPath, backupPath)
	}
	if !currentValid {
		return cloneOrCopyFileAtomic(backupPath, currentPath)
	}
	return nil
}

func checkpointN2DB(outDir string) error {
	currentDB := filepath.Join(outDir, ".n2_db")
	valid, err := validN2DB(currentDB)
	if err != nil {
		return err
	}
	if !valid {
		if _, statErr := os.Stat(currentDB); errors.Is(statErr, os.ErrNotExist) {
			return nil
		} else if statErr != nil {
			return statErr
		}
		return nil
	}
	backupDB := filepath.Join(ninjaRecoveryDirectory(outDir), ".n2_db")
	currentInfo, err := os.Stat(currentDB)
	if err != nil {
		return err
	}
	backupInfo, backupErr := os.Stat(backupDB)
	if backupErr == nil && currentInfo.Size() == backupInfo.Size() &&
		currentInfo.ModTime().Equal(backupInfo.ModTime()) {
		return nil
	}
	if backupErr != nil && !errors.Is(backupErr, os.ErrNotExist) {
		return backupErr
	}
	return cloneOrCopyFileAtomic(currentDB, backupDB)
}

func checkpointNinjaState(outDir string, interrupted, trustOutput bool) error {
	currentLog := filepath.Join(outDir, ".ninja_log")
	backupLog := filepath.Join(ninjaRecoveryDirectory(outDir), ".ninja_log")
	if interrupted {
		if err := recoverNinjaLog(outDir, true, trustOutput); err != nil {
			return err
		}
		if err := recoverNinjaDeps(outDir); err != nil {
			return err
		}
		if err := recoverN2DB(outDir); err != nil {
			return err
		}
	} else if _, err := os.Stat(currentLog); err == nil {
		if err := cloneOrCopyFileAtomic(currentLog, backupLog); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := checkpointNinjaDeps(outDir); err != nil {
		return err
	}
	return checkpointN2DB(outDir)
}

func prepareNinjaState(outDir string, trustOutput bool) error {
	forceMerge, err := ninjaRecoveryRequired(outDir)
	if err != nil {
		return err
	}
	if err := recoverNinjaLog(outDir, forceMerge, trustOutput); err != nil {
		return err
	}
	if err := recoverNinjaDeps(outDir); err != nil {
		return err
	}
	return recoverN2DB(outDir)
}
