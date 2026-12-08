// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type releasePackageMetadata struct {
	brand       string
	version     string
	date        string
	releaseType string
	device      string
	isHachimi   bool
	signed      bool
}

type publishedPackage struct {
	path     string
	checksum string
}

func readProperties(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	properties := make(map[string]string)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if found {
			properties[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return properties, nil
}

func readBuildProperties(productOut string) (map[string]string, error) {
	candidates := []string{
		filepath.Join(productOut, "system", "build.prop"),
		filepath.Join(productOut, "system", "system", "build.prop"),
		filepath.Join(productOut, "product", "etc", "build.prop"),
	}
	merged := make(map[string]string)
	loaded := 0
	var lastErr error
	for _, candidate := range candidates {
		props, err := readProperties(candidate)
		if err != nil {
			if !os.IsNotExist(err) {
				lastErr = err
			}
			continue
		}
		loaded++
		for k, v := range props {
			merged[k] = v
		}
	}
	if loaded == 0 {
		if lastErr != nil {
			return nil, fmt.Errorf("read release metadata from %s: %w", productOut, lastErr)
		}
		return nil, fmt.Errorf("read release metadata from %s: no build.prop found", productOut)
	}
	return merged, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func hasPropertyPrefix(properties map[string]string, prefix string) bool {
	for key, value := range properties {
		if strings.HasPrefix(key, prefix) && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func brandFromProduct(targetProduct string) string {
	prefix, _, found := strings.Cut(strings.TrimSpace(targetProduct), "_")
	if found && prefix != "" {
		return prefix
	}
	if trimmed := strings.TrimSpace(targetProduct); trimmed != "" {
		return trimmed
	}
	return "android"
}

func releaseMetadata(state State) (releasePackageMetadata, error) {
	properties, err := readBuildProperties(state.ProductOut)
	if err != nil {
		return releasePackageMetadata{}, err
	}

	isHachimi := hasPropertyPrefix(properties, "ro.hachimi.")
	device := firstNonEmpty(
		properties["ro.hachimi.device"],
		properties["ro.product.product.device"],
		properties["ro.product.device"],
		properties["ro.lineage.device"],
		properties["ro.build.product"],
		filepath.Base(state.ProductOut),
	)

	date := firstNonEmpty(properties["ro.hachimi.build_date"])
	if date == "" {
		dateUTC := firstNonEmpty(properties["ro.product.build.date.utc"], properties["ro.build.date.utc"])
		if timestamp, parseErr := strconv.ParseInt(dateUTC, 10, 64); parseErr == nil && timestamp > 0 {
			date = time.Unix(timestamp, 0).UTC().Format("20060102")
		} else {
			date = time.Now().UTC().Format("20060102")
		}
	}

	var brand, version, releaseType string
	if isHachimi {
		brand = "hachimi"
		version = firstNonEmpty(properties["ro.hachimi.version"], properties["ro.build.version.release"])
	} else {
		brand = brandFromProduct(state.TargetProduct)
		version = firstNonEmpty(
			properties["ro.lineage.build.version"],
			properties["ro.build.version.release"],
			properties["ro.build.id"],
		)
		releaseType = firstNonEmpty(properties["ro.lineage.releasetype"], properties["ro.build.type"])
	}

	metadata := releasePackageMetadata{
		brand:       brand,
		version:     version,
		date:        date,
		releaseType: releaseType,
		device:      device,
		isHachimi:   isHachimi,
		signed:      strings.Contains(properties["ro.build.tags"], "release-keys"),
	}
	if err := validatePackageSegment("device", metadata.device); err != nil {
		return releasePackageMetadata{}, err
	}
	for name, value := range map[string]string{
		"brand":        metadata.brand,
		"version":      metadata.version,
		"date":         metadata.date,
		"release type": metadata.releaseType,
	} {
		if value == "" {
			continue
		}
		if err := validatePackageSegment(name, value); err != nil {
			return releasePackageMetadata{}, err
		}
	}
	return metadata, nil
}

func validatePackageSegment(name, value string) error {
	if value == "" {
		return fmt.Errorf("release %s is empty", name)
	}
	for _, char := range value {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' ||
			char >= '0' && char <= '9' || char == '.' || char == '_' || char == '-' {
			continue
		}
		return fmt.Errorf("release %s %q contains an unsafe filename character", name, value)
	}
	return nil
}

func releasePackageName(metadata releasePackageMetadata, signed, fastboot bool) string {
	if metadata.isHachimi {
		versionDate := ""
		switch {
		case metadata.version != "" && metadata.date != "":
			versionDate = metadata.version + "_" + metadata.date
		case metadata.version != "":
			versionDate = metadata.version
		case metadata.date != "":
			versionDate = metadata.date
		}
		segments := []string{"hachimi"}
		if versionDate != "" {
			segments = append(segments, versionDate)
		}
		segments = append(segments, metadata.device)
		if fastboot {
			segments = append(segments, "fastboot")
		} else {
			segments = append(segments, "package")
		}
		return strings.Join(segments, "-") + ".zip"
	}

	signing := "unsigned"
	if signed {
		signing = "signed"
	}
	segments := make([]string, 0, 7)
	for _, part := range []string{
		metadata.brand,
		metadata.version,
		metadata.date,
		metadata.releaseType,
		metadata.device,
		signing,
	} {
		if part != "" {
			segments = append(segments, part)
		}
	}
	if fastboot {
		segments = append(segments, "fastboot")
	}
	return strings.Join(segments, "-") + ".zip"
}

func relocateChecksum(source, packagePath string) (string, error) {
	if source == "" {
		return "", nil
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return "", fmt.Errorf("checksum file is empty: %s", source)
	}
	destination := packagePath + ".sha256"
	line := fmt.Sprintf("%s  %s\n", fields[0], filepath.Base(packagePath))
	if err := os.WriteFile(destination, []byte(line), 0644); err != nil {
		return "", err
	}
	if filepath.Clean(source) != filepath.Clean(destination) {
		if err := os.Remove(source); err != nil {
			return "", err
		}
	}
	return destination, nil
}

func packageModes(mode string) ([]string, error) {
	switch mode {
	case "":
		return nil, nil
	case packageModeOTA:
		return []string{packageModeOTA}, nil
	case packageModeFastboot:
		return []string{packageModeFastboot}, nil
	case packageModeBoth:
		return []string{packageModeOTA, packageModeFastboot}, nil
	default:
		return nil, fmt.Errorf("unknown release package mode %q", mode)
	}
}

func publishReleasePackage(state State, mode, signedPackage, checksum string) (publishedPackage, error) {
	metadata, err := releaseMetadata(state)
	if err != nil {
		return publishedPackage{}, err
	}

	fastboot := mode == packageModeFastboot
	source := signedPackage
	if source == "" {
		suffix := "-ota.zip"
		if fastboot {
			suffix = "-img.zip"
		}
		source = filepath.Join(state.ProductOut, state.TargetProduct+suffix)
	}
	info, err := os.Stat(source)
	if err != nil {
		return publishedPackage{}, fmt.Errorf("locate built package %s: %w", source, err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return publishedPackage{}, fmt.Errorf("built package is empty or not a regular file: %s", source)
	}

	destination := filepath.Join(filepath.Dir(source), releasePackageName(metadata, metadata.signed || signedPackage != "", fastboot))
	if filepath.Clean(source) != filepath.Clean(destination) {
		if err := os.Rename(source, destination); err != nil {
			return publishedPackage{}, fmt.Errorf("rename release package: %w", err)
		}
	}
	publishedChecksum, err := relocateChecksum(checksum, destination)
	if err != nil {
		return publishedPackage{}, fmt.Errorf("rename release checksum: %w", err)
	}
	return publishedPackage{path: destination, checksum: publishedChecksum}, nil
}

func publishReleasePackages(state State, options Options, signedOTA, signedFastboot, checksum string) ([]publishedPackage, error) {
	modes, err := packageModes(options.PackageMode)
	if err != nil {
		return nil, err
	}
	packages := make([]publishedPackage, 0, len(modes))
	for _, mode := range modes {
		modeSignedPackage, modeChecksum := "", ""
		if mode == packageModeOTA {
			modeSignedPackage, modeChecksum = signedOTA, checksum
		} else if mode == packageModeFastboot {
			modeSignedPackage = signedFastboot
		}
		published, err := publishReleasePackage(state, mode, modeSignedPackage, modeChecksum)
		if err != nil {
			return nil, err
		}
		packages = append(packages, published)
	}
	return packages, nil
}
