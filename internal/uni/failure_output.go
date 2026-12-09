// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
)

const (
	failureFallbackTailLines = 40
	failureContextLines      = 8
)

var (
	failureFooterRegex      = regexp.MustCompile(`^\d{2}:\d{2}:\d{2}\s+.*failed with:`)
	soongActionHeaderRegex  = regexp.MustCompile(`^//[^:\s]+:[^\s]+\s+\S+`)
	actionCancelledLineText = "error: action cancelled when ninja exited"
)

func failurePlainLine(raw []byte) string {
	s := strings.TrimRight(string(raw), "\r\n")
	if idx := strings.LastIndexByte(s, '\r'); idx >= 0 {
		s = s[idx+1:]
	}
	return ansiEscapePattern.ReplaceAllString(s, "")
}

func isFailureActionHeader(plain string) bool {
	return soongProgressRegex.MatchString(plain) || soongActionHeaderRegex.MatchString(plain)
}

func isFailureFooter(plain string) bool {
	trimmed := strings.TrimSpace(plain)
	return strings.HasPrefix(trimmed, "ninja: build stopped:") ||
		failureFooterRegex.MatchString(trimmed)
}

func isFailureErrorAnchor(plain string) bool {
	trimmed := strings.TrimSpace(plain)
	if trimmed == "" || trimmed == actionCancelledLineText {
		return false
	}
	if strings.HasPrefix(trimmed, "error:") ||
		strings.HasPrefix(trimmed, "fatal error:") ||
		strings.HasPrefix(trimmed, "ERROR:") ||
		strings.HasPrefix(trimmed, "ninja: error:") ||
		strings.HasPrefix(trimmed, "panic:") ||
		strings.HasPrefix(trimmed, "Traceback (most recent call last):") {
		return true
	}
	if strings.Contains(trimmed, ": error:") ||
		strings.Contains(trimmed, ": fatal error:") ||
		strings.Contains(trimmed, "failed with: exit status") ||
		strings.Contains(trimmed, "terminated by signal") {
		return true
	}
	return false
}

func isCancelledFailedBlock(lines [][]byte) bool {
	hasCancelled := false
	failedIdx := -1
	for i, raw := range lines {
		plain := strings.TrimSpace(failurePlainLine(raw))
		if failedIdx < 0 && strings.HasPrefix(plain, "FAILED:") {
			failedIdx = i
			continue
		}
		if failedIdx < 0 {
			continue
		}
		// Immediately after FAILED:, ninja/n2 prints the command line (or "stderr:").
		if i == failedIdx+1 && plain != actionCancelledLineText {
			continue
		}
		if plain == "" || plain == "stderr:" || isFailureFooter(plain) {
			continue
		}
		if plain == actionCancelledLineText {
			hasCancelled = true
			continue
		}
		// Any other diagnostic line means this block has real failure output.
		return false
	}
	return hasCancelled
}

func appendRawLines(buf *bytes.Buffer, lines [][]byte) {
	for _, line := range lines {
		buf.Write(line)
		if len(line) == 0 || line[len(line)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
}

func extractFailureOutput(r io.Reader) ([]byte, error) {
	reader := bufio.NewReaderSize(r, 64*1024)

	var (
		failedBlocks  [][][]byte
		currentBlock  [][]byte
		inFailedBlock bool
		footers       [][]byte

		prevRaw   []byte
		prevPlain string

		recentContext [][]byte
		errorLines    [][]byte
		capturingErr  bool
		tailLines     [][]byte
	)

	finishFailedBlock := func() {
		if !inFailedBlock || len(currentBlock) == 0 {
			inFailedBlock = false
			currentBlock = nil
			return
		}
		failedBlocks = append(failedBlocks, currentBlock)
		inFailedBlock = false
		currentBlock = nil
	}

	for {
		raw, err := reader.ReadBytes('\n')
		if len(raw) > 0 {
			// Copy raw so bufio internal slices are never aliased across reads.
			lineCopy := make([]byte, len(raw))
			copy(lineCopy, raw)
			plain := failurePlainLine(lineCopy)
			trimmed := strings.TrimSpace(plain)
			if strings.HasPrefix(trimmed, "#### failed to build some targets") {
				continue
			}

			tailLines = append(tailLines, lineCopy)
			if len(tailLines) > failureFallbackTailLines {
				tailLines = tailLines[1:]
			}

			if strings.HasPrefix(trimmed, "FAILED:") {
				finishFailedBlock()
				inFailedBlock = true
				if len(prevRaw) > 0 && isFailureActionHeader(prevPlain) {
					currentBlock = append(currentBlock, prevRaw)
				}
				currentBlock = append(currentBlock, lineCopy)
			} else if inFailedBlock {
				if isFailureFooter(plain) {
					currentBlock = append(currentBlock, lineCopy)
					footers = append(footers, lineCopy)
					finishFailedBlock()
				} else if isFailureActionHeader(plain) {
					finishFailedBlock()
				} else {
					currentBlock = append(currentBlock, lineCopy)
				}
			} else if isFailureFooter(plain) {
				footers = append(footers, lineCopy)
			}

			if capturingErr {
				if soongProgressRegex.MatchString(plain) {
					capturingErr = false
					errorLines = nil
					recentContext = append(recentContext[:0], lineCopy)
				} else {
					errorLines = append(errorLines, lineCopy)
				}
			} else if isFailureErrorAnchor(plain) {
				capturingErr = true
				start := len(recentContext)
				for i := len(recentContext) - 1; i >= 0; i-- {
					ctxPlain := strings.TrimSpace(failurePlainLine(recentContext[i]))
					if ctxPlain == "" {
						break
					}
					start = i
					if isFailureActionHeader(ctxPlain) {
						break
					}
				}
				errorLines = append(errorLines, recentContext[start:]...)
				errorLines = append(errorLines, lineCopy)
			} else {
				recentContext = append(recentContext, lineCopy)
				if len(recentContext) > failureContextLines {
					recentContext = recentContext[1:]
				}
			}

			prevRaw = lineCopy
			prevPlain = plain
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	finishFailedBlock()

	var out bytes.Buffer
	if len(failedBlocks) > 0 {
		var realBlocks [][][]byte
		for _, block := range failedBlocks {
			if !isCancelledFailedBlock(block) {
				realBlocks = append(realBlocks, block)
			}
		}
		selected := realBlocks
		if len(selected) == 0 {
			selected = failedBlocks
		}
		for _, block := range selected {
			appendRawLines(&out, block)
		}
		// Ensure trailing build failure footer (e.g. "ninja failed with: exit status 1")
		// is preserved if it was not already at the end of the last selected block.
		if len(footers) > 0 {
			lastBlock := selected[len(selected)-1]
			lastFooter := footers[len(footers)-1]
			alreadyIncluded := false
			for _, line := range lastBlock {
				if bytes.Equal(line, lastFooter) {
					alreadyIncluded = true
					break
				}
			}
			if !alreadyIncluded {
				appendRawLines(&out, [][]byte{lastFooter})
			}
		}
		return out.Bytes(), nil
	}

	if len(errorLines) > 0 {
		appendRawLines(&out, errorLines)
		return out.Bytes(), nil
	}

	if len(tailLines) > 0 {
		appendRawLines(&out, tailLines)
		return out.Bytes(), nil
	}
	return nil, nil
}

func writeCompactFailureOutput(w io.Writer, logPath string) error {
	if w == nil || logPath == "" {
		return nil
	}
	f, err := os.Open(logPath)
	if err != nil {
		return err
	}
	defer f.Close()

	content, err := extractFailureOutput(f)
	if err != nil || len(content) == 0 {
		return err
	}
	content = bytes.TrimRight(content, "\r\n")
	if len(content) == 0 {
		return nil
	}
	if _, err := w.Write([]byte("\n")); err != nil {
		return err
	}
	if _, err := w.Write(content); err != nil {
		return err
	}
	if _, err := w.Write([]byte("\n")); err != nil {
		return err
	}
	if bytes.IndexByte(content, 0x1b) >= 0 {
		_, _ = w.Write([]byte(ansiReset))
	}
	return nil
}
