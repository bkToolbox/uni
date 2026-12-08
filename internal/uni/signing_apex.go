// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	defaultAOSPSecurityDir = "build/make/target/product/security"
	defaultAOSPDevCert     = defaultAOSPSecurityDir + "/testkey"
	maxSigningMetadataSize = 16 * 1024 * 1024
)

var (
	apexFileName      = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.(?:apex|capex)$`)
	quotedAttrPattern = regexp.MustCompile(`([A-Za-z0-9_]+)="([^"]*)"`)
	safeCertNameChars = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

	// Keys required in every signing directory before a signed build starts.
	baseSigningKeyNames = []string{"releasekey", "platform", "shared", "media"}

	// Additional Android platform/mainline keys required by sign_target_files_apks -d
	// and SELinux mac_permissions.xml (including nfc, which -d omits in AOSP).
	autoCoreSigningKeyNames = []string{"bluetooth", "networkstack", "sdk_sandbox", "nfc"}

	// Maps default dev-certificate basenames to destination key basenames in keysDir.
	defaultKeyNameMapping = map[string]string{
		"testkey":      "releasekey",
		"devkey":       "releasekey",
		"media":        "media",
		"shared":       "shared",
		"platform":     "platform",
		"networkstack": "networkstack",
		"sdk_sandbox":  "sdk_sandbox",
		"bluetooth":    "bluetooth",
		"nfc":          "nfc",
	}

	// Keys already mapped by sign_target_files_apks -d <keysDir> for <devKeyDir>.
	signToolDefaultMappedNames = map[string]bool{
		"testkey":      true,
		"devkey":       true,
		"media":        true,
		"shared":       true,
		"platform":     true,
		"networkstack": true,
		"sdk_sandbox":  true,
		"bluetooth":    true,
	}

	specialCertStrings = map[string]bool{
		"":          true,
		"PRESIGNED": true,
		"EXTERNAL":  true,
	}
)

type apkCertEntry struct {
	name       string
	certBase   string
	compressed string
}

type apexKeySpec struct {
	name               string
	presigned          bool
	payloadPrivateKey  string
	containerKeyBase   string
}

type targetFilesSigningPlan struct {
	devKeyDir         string
	autoKeyMappings   map[string]string
	autoApexAPKs      map[string]string
	autoApexPayloads  map[string]string
	coreKeyCount      int
	extraCertCount    int
	apexCount         int
	presignedApexes   int
}

func parseQuotedAttributes(line string) map[string]string {
	matches := quotedAttrPattern.FindAllStringSubmatch(line, -1)
	if len(matches) == 0 {
		return nil
	}
	attrs := make(map[string]string, len(matches))
	for _, m := range matches {
		attrs[m[1]] = m[2]
	}
	return attrs
}

func readZipMetadataFile(archive *zip.ReadCloser, name string) (string, bool, error) {
	for _, file := range archive.File {
		if file.Name != name {
			continue
		}
		if file.UncompressedSize64 > maxSigningMetadataSize {
			return "", true, fmt.Errorf("%s is unexpectedly large", name)
		}
		reader, err := file.Open()
		if err != nil {
			return "", true, err
		}
		defer reader.Close()
		data, err := io.ReadAll(io.LimitReader(reader, maxSigningMetadataSize+1))
		if err != nil {
			return "", true, err
		}
		if len(data) > maxSigningMetadataSize {
			return "", true, fmt.Errorf("%s is unexpectedly large", name)
		}
		return string(data), true, nil
	}
	return "", false, nil
}

func parseDefaultDevCert(miscInfo string) (string, string) {
	devCert := defaultAOSPDevCert
	for _, raw := range strings.Split(miscInfo, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(key) == "default_system_dev_certificate" {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				devCert = trimmed
			}
		}
	}
	cleaned := filepath.ToSlash(devCert)
	dir := path.Dir(cleaned)
	base := path.Base(cleaned)
	if dir == "." || dir == "" {
		return defaultAOSPSecurityDir, "testkey"
	}
	if base == "." || base == "" {
		base = "testkey"
	}
	return dir, base
}

func parseApkCertEntries(data string) ([]apkCertEntry, error) {
	var entries []apkCertEntry
	for _, raw := range strings.Split(data, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		attrs := parseQuotedAttributes(line)
		name := attrs["name"]
		cert := attrs["certificate"]
		privKey := attrs["private_key"]
		if name == "" || cert == "" {
			continue
		}
		if specialCertStrings[cert] && privKey == "" {
			entries = append(entries, apkCertEntry{
				name:       name,
				certBase:   cert,
				compressed: attrs["compressed"],
			})
			continue
		}
		const pubSuffix = ".x509.pem"
		const privSuffix = ".pk8"
		if !strings.HasSuffix(cert, pubSuffix) || !strings.HasSuffix(privKey, privSuffix) {
			return nil, fmt.Errorf("invalid APK signing entry: %q", line)
		}
		certBase := strings.TrimSuffix(cert, pubSuffix)
		privBase := strings.TrimSuffix(privKey, privSuffix)
		if certBase != privBase {
			return nil, fmt.Errorf("mismatched APK signing key pair: %q", line)
		}
		entries = append(entries, apkCertEntry{
			name:       name,
			certBase:   filepath.ToSlash(certBase),
			compressed: attrs["compressed"],
		})
	}
	return entries, nil
}

func parseApexKeySpecs(data string) ([]apexKeySpec, error) {
	var specs []apexKeySpec
	seen := make(map[string]bool)
	for _, raw := range strings.Split(data, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		attrs := parseQuotedAttributes(line)
		name := attrs["name"]
		pubKey := attrs["public_key"]
		privKey := attrs["private_key"]
		contCert := attrs["container_certificate"]
		contPriv := attrs["container_private_key"]
		if name == "" || pubKey == "" || privKey == "" || contCert == "" || contPriv == "" || !apexFileName.MatchString(name) {
			return nil, fmt.Errorf("invalid APEX signing entry: %q", line)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate APEX signing entry: %s", name)
		}
		seen[name] = true
		presigned := privKey == "PRESIGNED" || contCert == "PRESIGNED" || contPriv == "PRESIGNED"
		if presigned {
			if privKey != "PRESIGNED" || contCert != "PRESIGNED" || contPriv != "PRESIGNED" {
				return nil, fmt.Errorf("mixed PRESIGNED and signing keys for APEX %s", name)
			}
			specs = append(specs, apexKeySpec{name: name, presigned: true})
			continue
		}
		const pubSuffix = ".x509.pem"
		const privSuffix = ".pk8"
		containerBase := ""
		if strings.HasSuffix(contCert, pubSuffix) && strings.HasSuffix(contPriv, privSuffix) &&
			strings.TrimSuffix(contCert, pubSuffix) == strings.TrimSuffix(contPriv, privSuffix) {
			containerBase = filepath.ToSlash(strings.TrimSuffix(contCert, pubSuffix))
		}
		specs = append(specs, apexKeySpec{
			name:              name,
			payloadPrivateKey: filepath.ToSlash(privKey),
			containerKeyBase:  containerBase,
		})
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].name < specs[j].name })
	return specs, nil
}

func x509CertFingerprint(pemPath string) (string, bool) {
	data, err := os.ReadFile(pemPath)
	if err != nil {
		return "", false
	}
	for len(data) > 0 {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" && len(block.Bytes) > 0 {
			sum := sha256.Sum256(block.Bytes)
			return hex.EncodeToString(sum[:]), true
		}
	}
	return "", false
}

func resolveSourceCertPEM(top, keyBase string) string {
	pathWithExt := keyBase + ".x509.pem"
	if filepath.IsAbs(pathWithExt) {
		return filepath.Clean(pathWithExt)
	}
	if top == "" {
		return filepath.Clean(pathWithExt)
	}
	return filepath.Join(top, filepath.FromSlash(pathWithExt))
}

func isPathWithinDir(dir, candidate string) bool {
	if dir == "" || candidate == "" {
		return false
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	absCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absCandidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func ensureFlatSigningKeyPair(ctx context.Context, keysDir, name string) (string, bool, error) {
	base := filepath.Join(keysDir, name)
	if err := requireSigningKey(keysDir, name); err == nil {
		return base, false, nil
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	staging, err := os.MkdirTemp(keysDir, ".uni-key-")
	if err != nil {
		return "", false, fmt.Errorf("create missing signing key %s in %s: %w", name, keysDir, err)
	}
	defer os.RemoveAll(staging)
	if err := createSigningKeyPair(staging, name, 2048, false); err != nil {
		return "", false, err
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	installed := make([]string, 0, 2)
	for _, suffix := range []string{".pk8", ".x509.pem"} {
		file := name + suffix
		target := filepath.Join(keysDir, file)
		if err := os.Link(filepath.Join(staging, file), target); err != nil {
			for _, created := range installed {
				_ = os.Remove(created)
			}
			if errors.Is(err, os.ErrExist) {
				if reqErr := requireSigningKey(keysDir, name); reqErr == nil {
					return base, false, nil
				}
			}
			return "", false, fmt.Errorf("install signing key %s: %w", file, err)
		}
		installed = append(installed, target)
	}
	return base, true, nil
}

func ensureCoreSigningKeys(ctx context.Context, keysDir string) error {
	for _, name := range autoCoreSigningKeyNames {
		if err := requireSigningKey(keysDir, name); err == nil {
			continue
		}
		_, created, err := ensureFlatSigningKeyPair(ctx, keysDir, name)
		if err != nil {
			return fmt.Errorf("missing required signing key %s in %s (and could not initialize automatically): %w", name, keysDir, err)
		}
		if created {
			fmt.Printf("uni: initialized missing signing key: %s\n", name)
		}
	}
	return nil
}

func stableExtraCertID(srcKey string) string {
	base := safeCertNameChars.ReplaceAllString(path.Base(srcKey), "_")
	base = strings.Trim(base, "._-")
	if base == "" {
		base = "cert"
	}
	if len(base) > 64 {
		base = base[:64]
	}
	sum := sha256.Sum256([]byte(srcKey))
	return base + "-" + hex.EncodeToString(sum[:4])
}

func ensureExtraCertSigningKey(ctx context.Context, keysDir, srcKey string, reservedTargets map[string]bool) (string, error) {
	// Reuse a matching top-level flat key (e.g. keysDir/cyngn-app) if present and not reserved.
	baseName := path.Base(srcKey)
	if baseName != "" && !strings.ContainsAny(baseName, `/\`) && baseName != "." && baseName != ".." {
		candidate := filepath.Join(keysDir, baseName)
		if !reservedTargets[candidate] && requireSigningKey(keysDir, baseName) == nil {
			return candidate, nil
		}
	}

	root := filepath.Join(keysDir, "certs")
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("invalid extra signing key directory: %s", root)
	}
	certID := stableExtraCertID(srcKey)
	base, created, err := ensureFlatSigningKeyPair(ctx, root, certID)
	if err != nil {
		return "", err
	}
	if created {
		fmt.Printf("uni: initialized APK certificate key: %s -> certs/%s\n", srcKey, certID)
	}
	return base, nil
}

func existingApexSigningKey(directory, stem string) (string, error) {
	base := filepath.Join(directory, stem)
	if err := requireSigningKey(directory, stem); err != nil {
		return "", err
	}
	info, err := os.Stat(base + ".pem")
	if err != nil || info.Size() == 0 {
		return "", fmt.Errorf("missing APEX payload signing key %s.pem", base)
	}
	return base, nil
}

func findExistingApexSigningKey(keysDir, name string) (string, bool, error) {
	// 1. Standard uni layout: <keysDir>/apex/<name>/key.{pk8,x509.pem,pem}
	uniDir := filepath.Join(keysDir, "apex", name)
	if info, err := os.Lstat(uniDir); err == nil {
		if !info.IsDir() {
			return "", false, fmt.Errorf("invalid APEX signing key directory: %s", uniDir)
		}
		base, err := existingApexSigningKey(uniDir, "key")
		return base, err == nil, err
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}

	// 2. Flat layout with full APEX filename or stem (e.g. com.android.art.{pk8,x509.pem,pem}).
	stem := strings.TrimSuffix(strings.TrimSuffix(name, ".capex"), ".apex")
	for _, candidate := range []string{name, stem} {
		if candidate == "" {
			continue
		}
		if base, err := existingApexSigningKey(keysDir, candidate); err == nil {
			return base, true, nil
		}
	}
	return "", false, nil
}

func ensureApexSigningKey(ctx context.Context, keysDir, name string) (string, error) {
	if existing, ok, err := findExistingApexSigningKey(keysDir, name); err != nil {
		return "", err
	} else if ok {
		return existing, nil
	}
	root := filepath.Join(keysDir, "apex")
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("invalid APEX signing key directory: %s", root)
	}
	directory := filepath.Join(root, name)
	staging, err := os.MkdirTemp(root, ".uni-apex-key-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := createSigningKeyPair(staging, "key", 4096, true); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.Mkdir(directory, 0700); err != nil {
		return "", fmt.Errorf("APEX signing key directory already exists or cannot be reserved: %w", err)
	}
	installed := make([]string, 0, 3)
	for _, suffix := range []string{".pk8", ".x509.pem", ".pem"} {
		file := "key" + suffix
		target := filepath.Join(directory, file)
		if err := os.Link(filepath.Join(staging, file), target); err != nil {
			for _, created := range installed {
				_ = os.Remove(created)
			}
			_ = os.Remove(directory)
			return "", fmt.Errorf("install APEX signing key %s: %w", name, err)
		}
		installed = append(installed, target)
	}
	fmt.Printf("uni: initialized APEX signing key: %s\n", name)
	return filepath.Join(directory, "key"), nil
}

func isTestOnlyCertPath(srcKey string) bool {
	parts := strings.Split(filepath.ToSlash(srcKey), "/")
	for _, part := range parts {
		if part == "tests" || part == "testdata" || part == "javatests" {
			return true
		}
	}
	return false
}

func buildTargetFilesSigningPlan(ctx context.Context, top, targetFiles, keysDir string, config signingConfig) (targetFilesSigningPlan, error) {
	if err := ensureCoreSigningKeys(ctx, keysDir); err != nil {
		return targetFilesSigningPlan{}, err
	}

	archive, err := zip.OpenReader(targetFiles)
	if err != nil {
		return targetFilesSigningPlan{}, fmt.Errorf("open target-files package: %w", err)
	}
	defer archive.Close()

	miscData, _, err := readZipMetadataFile(archive, "META/misc_info.txt")
	if err != nil {
		return targetFilesSigningPlan{}, err
	}
	devKeyDir, devCertBase := parseDefaultDevCert(miscData)

	apkCertsData, _, err := readZipMetadataFile(archive, "META/apkcerts.txt")
	if err != nil {
		return targetFilesSigningPlan{}, err
	}
	apkEntries, err := parseApkCertEntries(apkCertsData)
	if err != nil {
		return targetFilesSigningPlan{}, err
	}

	apexKeysData, hasApexKeys, err := readZipMetadataFile(archive, "META/apexkeys.txt")
	if err != nil {
		return targetFilesSigningPlan{}, err
	}
	var apexSpecs []apexKeySpec
	if hasApexKeys {
		apexSpecs, err = parseApexKeySpecs(apexKeysData)
		if err != nil {
			return targetFilesSigningPlan{}, err
		}
	}

	installedFiles := make(map[string]bool, len(archive.File))
	for _, file := range archive.File {
		base := path.Base(file.Name)
		if base != "" && base != "." {
			installedFiles[base] = true
		}
	}

	plan := targetFilesSigningPlan{
		devKeyDir:        devKeyDir,
		autoKeyMappings:  make(map[string]string),
		autoApexAPKs:     make(map[string]string),
		autoApexPayloads: make(map[string]string),
	}

	// Track which destination keys are already bound to a specific X.509 identity,
	// plus fingerprint -> destination key so duplicate AOSP certs (for example
	// packages/modules/Bluetooth/android/app/certs/com.android.bluetooth ==
	// build/make/target/product/security/bluetooth) always map to the same key
	// and keep SELinux mac_permissions.xml consistent.
	certHashToDest := make(map[string]string)
	reservedTargets := make(map[string]bool)
	handledSrcKeys := make(map[string]bool)

	registerCoreMapping := func(dir, srcName, destName string, alreadyInDefaultFlag bool) {
		srcKey := path.Join(dir, srcName)
		destKey := filepath.Join(keysDir, destName)
		reservedTargets[destKey] = true
		handledSrcKeys[srcKey] = true
		if fp, ok := x509CertFingerprint(resolveSourceCertPEM(top, srcKey)); ok {
			if _, exists := certHashToDest[fp]; !exists {
				certHashToDest[fp] = destKey
			}
		}
		if alreadyInDefaultFlag {
			return
		}
		if _, userSet := config.KeyMappings[srcKey]; userSet {
			return
		}
		plan.autoKeyMappings[srcKey] = destKey
	}

	// 1. Register the 8 keys handled by -d plus nfc (which AOSP -d omits),
	// and map custom default_system_dev_certificate basenames (e.g. releasekey).
	coreNames := make([]string, 0, len(defaultKeyNameMapping))
	for name := range defaultKeyNameMapping {
		coreNames = append(coreNames, name)
	}
	sort.Strings(coreNames)
	for _, srcName := range coreNames {
		destName := defaultKeyNameMapping[srcName]
		registerCoreMapping(devKeyDir, srcName, destName, signToolDefaultMappedNames[srcName])
	}
	if _, known := defaultKeyNameMapping[devCertBase]; !known {
		registerCoreMapping(devKeyDir, devCertBase, "releasekey", false)
	}
	plan.coreKeyCount = len(coreNames)

	// If target-files was built with a custom default_system_dev_certificate
	// (e.g. vendor/*-priv/keys/releasekey via keys.mk), also map AOSP's default
	// security directory so modules or sepolicy fallback paths are still re-signed.
	if devKeyDir != defaultAOSPSecurityDir {
		for _, srcName := range coreNames {
			destName := defaultKeyNameMapping[srcName]
			registerCoreMapping(defaultAOSPSecurityDir, srcName, destName, false)
		}
	}

	// Respect user-provided key_mappings in fingerprint index as well.
	userMappingSrcs := make([]string, 0, len(config.KeyMappings))
	for srcKey := range config.KeyMappings {
		userMappingSrcs = append(userMappingSrcs, srcKey)
	}
	sort.Strings(userMappingSrcs)
	for _, srcKey := range userMappingSrcs {
		destKey := config.KeyMappings[srcKey]
		if destKey == "" {
			continue
		}
		handledSrcKeys[srcKey] = true
		reservedTargets[destKey] = true
		if fp, ok := x509CertFingerprint(resolveSourceCertPEM(top, srcKey)); ok {
			certHashToDest[fp] = destKey
		}
	}

	// 2. Map every remaining non-PRESIGNED certificate referenced by APKs
	// (including APKs embedded inside non-presigned APEXes).
	hasUnsignedApex := false
	for _, spec := range apexSpecs {
		if !spec.presigned {
			hasUnsignedApex = true
			break
		}
	}

	extraSrcKeys := make(map[string]bool)
	for _, entry := range apkEntries {
		if specialCertStrings[entry.certBase] {
			continue
		}
		if _, overridden := config.ExtraAPKs[entry.name]; overridden {
			continue
		}
		installed := installedFiles[entry.name]
		if !installed && entry.compressed != "" {
			installed = installedFiles[entry.name+"."+entry.compressed]
		}
		if !installed && (!hasUnsignedApex || isTestOnlyCertPath(entry.certBase)) {
			continue
		}
		extraSrcKeys[entry.certBase] = true
	}

	sortedExtraSrcs := make([]string, 0, len(extraSrcKeys))
	for srcKey := range extraSrcKeys {
		sortedExtraSrcs = append(sortedExtraSrcs, srcKey)
	}
	sort.Strings(sortedExtraSrcs)

	for _, srcKey := range sortedExtraSrcs {
		if handledSrcKeys[srcKey] {
			continue
		}
		// Skip keys already stored inside the target signing keys directory.
		absSrc := resolveSourceCertPEM(top, srcKey)
		if isPathWithinDir(keysDir, absSrc) {
			handledSrcKeys[srcKey] = true
			continue
		}
		fp, hasFP := x509CertFingerprint(absSrc)
		if hasFP {
			if destKey, matched := certHashToDest[fp]; matched {
				plan.autoKeyMappings[srcKey] = destKey
				handledSrcKeys[srcKey] = true
				plan.extraCertCount++
				continue
			}
		}
		destKey, err := ensureExtraCertSigningKey(ctx, keysDir, srcKey, reservedTargets)
		if err != nil {
			return targetFilesSigningPlan{}, fmt.Errorf("prepare APK signing key for %s: %w", srcKey, err)
		}
		plan.autoKeyMappings[srcKey] = destKey
		handledSrcKeys[srcKey] = true
		reservedTargets[destKey] = true
		if hasFP {
			certHashToDest[fp] = destKey
		}
		plan.extraCertCount++
	}

	// 3. Map every non-PRESIGNED APEX (container + payload), respecting user overrides
	// including explicit "" (PRESIGNED) entries in --sign-config.
	for _, spec := range apexSpecs {
		if spec.presigned {
			plan.presignedApexes++
			continue
		}
		userContainer, hasUserContainer := config.ExtraAPKs[spec.name]
		userPayload, hasUserPayload := config.ExtraApexPayloadKey[spec.name]

		// Explicit PRESIGNED override in --sign-config.
		if (hasUserContainer && userContainer == "") || (hasUserPayload && userPayload == "") {
			if !hasUserContainer {
				plan.autoApexAPKs[spec.name] = ""
			}
			if !hasUserPayload {
				plan.autoApexPayloads[spec.name] = ""
			}
			plan.presignedApexes++
			continue
		}
		if hasUserContainer && hasUserPayload {
			plan.apexCount++
			continue
		}
		if err := ctx.Err(); err != nil {
			return targetFilesSigningPlan{}, err
		}

		// If the APEX was already signed with keys inside keysDir, reuse them directly.
		var base string
		if !hasUserContainer && !hasUserPayload && spec.containerKeyBase != "" && spec.payloadPrivateKey != "" {
			absCont := resolveSourceCertPEM(top, spec.containerKeyBase)
			absPayload := spec.payloadPrivateKey
			if !filepath.IsAbs(absPayload) && top != "" {
				absPayload = filepath.Join(top, filepath.FromSlash(absPayload))
			}
			if isPathWithinDir(keysDir, absCont) && isPathWithinDir(keysDir, absPayload) {
				plan.autoApexAPKs[spec.name] = strings.TrimSuffix(absCont, ".x509.pem")
				plan.autoApexPayloads[spec.name] = absPayload
				plan.apexCount++
				continue
			}
		}

		base, err = ensureApexSigningKey(ctx, keysDir, spec.name)
		if err != nil {
			return targetFilesSigningPlan{}, fmt.Errorf("prepare APEX signing key for %s: %w", spec.name, err)
		}
		if !hasUserContainer {
			plan.autoApexAPKs[spec.name] = base
		}
		if !hasUserPayload {
			plan.autoApexPayloads[spec.name] = base + ".pem"
		}
		plan.apexCount++
	}

	return plan, nil
}
