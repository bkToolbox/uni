// Copyright (C) 2026 The bkToolbox Project
// SPDX-License-Identifier: Apache-2.0

package uni

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestResolveModuleAPKsFiltersAndDeduplicates(t *testing.T) {
	root := t.TempDir()
	productOut := filepath.Join(root, "out", "target", "product", "demo")
	apkA := filepath.Join(productOut, "system_ext", "priv-app", "SystemUI", "SystemUI.apk")
	if err := os.MkdirAll(filepath.Dir(apkA), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(apkA, []byte("apk-bytes"), 0644); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(map[string]moduleInfoEntry{
		"SystemUI": {
			Class: []string{"APPS"},
			Installed: []string{
				"out/target/product/demo/system_ext/priv-app/SystemUI/SystemUI.apk",
				"out/target/product/demo/system_ext/priv-app/SystemUI/SystemUI.apk",
				"out/target/product/demo/system_ext/priv-app/SystemUI/oat/arm64/SystemUI.odex",
			},
		},
		"LibOnly":  {Class: []string{"JAVA_LIBRARIES"}},
		"EmptyApp": {Class: []string{"APPS"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(productOut, "module-info.json"), raw, 0644); err != nil {
		t.Fatal(err)
	}

	got, err := resolveModuleAPKs(root, productOut, "SystemUI")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{apkA}; !reflect.DeepEqual(got, want) {
		t.Fatalf("resolveModuleAPKs = %v, want %v", got, want)
	}

	for _, bad := range []string{"LibOnly", "EmptyApp", "DoesNotExist"} {
		if _, err := resolveModuleAPKs(root, productOut, bad); err == nil {
			t.Fatalf("expected error for module %q", bad)
		}
	}
}

func TestParseAndPickADBDevice(t *testing.T) {
	sample := "* daemon not running; starting now at tcp:5037\n" +
		"* daemon started successfully\n" +
		"List of devices attached\n" +
		"dev-off\toffline\n" +
		"dev-ok\tdevice\n" +
		"dev-unauth\tunauthorized\n"

	parsed := parseADBDeviceList(sample)
	want := []adbDeviceEntry{
		{serial: "dev-off", state: "offline"},
		{serial: "dev-ok", state: "device"},
		{serial: "dev-unauth", state: "unauthorized"},
	}
	if !reflect.DeepEqual(parsed, want) {
		t.Fatalf("parseADBDeviceList = %+v, want %+v", parsed, want)
	}

	if got, err := pickADBSerial(parsed, ""); err != nil || got != "dev-ok" {
		t.Fatalf("auto pick = (%q, %v), want dev-ok", got, err)
	}
	if got, err := pickADBSerial(parsed, "dev-ok"); err != nil || got != "dev-ok" {
		t.Fatalf("explicit pick = (%q, %v), want dev-ok", got, err)
	}
	if _, err := pickADBSerial(parsed, "dev-off"); err == nil {
		t.Fatal("offline serial should be rejected")
	}
	if _, err := pickADBSerial(append(parsed, adbDeviceEntry{serial: "dev-2", state: "device"}), ""); err == nil {
		t.Fatal("multiple online devices without explicit serial should be rejected")
	}
	if _, err := pickADBSerial(nil, ""); err == nil {
		t.Fatal("empty device list should be rejected")
	}
}

func TestBuildADBInstallArgs(t *testing.T) {
	single := buildADBInstallArgs("ser1", []string{"/a.apk"})
	if !reflect.DeepEqual(single, []string{"-s", "ser1", "install", "-r", "/a.apk"}) {
		t.Fatalf("single install args = %v", single)
	}
	multi := buildADBInstallArgs("ser1", []string{"/a.apk", "/b.apk"})
	if !reflect.DeepEqual(multi, []string{"-s", "ser1", "install-multiple", "-r", "/a.apk", "/b.apk"}) {
		t.Fatalf("multi install args = %v", multi)
	}
}
