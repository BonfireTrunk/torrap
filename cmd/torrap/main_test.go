// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	tests := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"1024", 1024, false}, {"1KiB", 1024, false}, {"2kb", 2048, false}, {"1MiB", 1 << 20, false},
		{" 3 MB ", 3 << 20, false}, {"1g", 1 << 30, false}, {"10B", 10, false},
		{"", 0, true}, {"abc", 0, true}, {"9999999999g", 0, true}, {"-1", 0, true}, {"0", 0, true},
	}
	for _, tt := range tests {
		got, err := parseSize(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("parseSize(%q)=%d,%v want %d err=%v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestEnvBool(t *testing.T) {
	tests := []struct {
		val     string
		want    bool
		wantErr bool
	}{
		{"", false, false}, {"true", true, false}, {"1", true, false}, {"false", false, false},
		{"yes", false, true}, {"on", false, true},
	}
	for _, tt := range tests {
		t.Setenv("TORRAP_TEST_BOOL", tt.val)
		got, err := envBool("TORRAP_TEST_BOOL")
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("envBool(%q)=%v,%v want %v err=%v", tt.val, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestEnvStrictBool(t *testing.T) {
	const key = "TORRAP_TEST_STRICT_BOOL"
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	got, err := envStrictBool(key, true)
	if err != nil || !got {
		t.Fatalf("unset envStrictBool()=%v,%v want true,nil", got, err)
	}

	tests := []struct {
		val     string
		want    bool
		wantErr bool
	}{
		{"true", true, false},
		{"false", false, false},
		{"", false, true},
		{"1", false, true},
		{"TRUE", false, true},
	}
	for _, tt := range tests {
		t.Setenv(key, tt.val)
		got, err := envStrictBool(key, true)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("envStrictBool(%q)=%v,%v want %v err=%v", tt.val, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestLoadTransformSettings(t *testing.T) {
	t.Setenv("TORRAP_TRANSFORMS_ENABLED", "")
	if _, err := loadTransformSettings(); err == nil {
		t.Fatal("loadTransformSettings accepted an empty enabled setting")
	}

	t.Setenv("TORRAP_TRANSFORMS_ENABLED", "false")
	t.Setenv("TORRAP_TRANSFORMS_EDITABLE", "true")
	t.Setenv("TORRAP_HOSTED_DIR", "")
	if _, err := loadTransformSettings(); err == nil {
		t.Fatal("loadTransformSettings accepted an empty hosted directory")
	}

	t.Setenv("TORRAP_HOSTED_DIR", "/srv/torrap")
	if _, err := loadTransformSettings(); err == nil {
		t.Fatal("loadTransformSettings accepted editable hosted mode")
	}

	t.Setenv("TORRAP_TRANSFORMS_EDITABLE", "false")
	got, err := loadTransformSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !got.hosted || got.editable || got.enabled || got.dir != "/srv/torrap" {
		t.Fatalf("hosted settings=%+v", got)
	}
}

func TestLoadTransformSettingsLocalDefaults(t *testing.T) {
	for _, key := range []string{"TORRAP_TRANSFORMS_ENABLED", "TORRAP_TRANSFORMS_EDITABLE", "TORRAP_TRANSFORMS_DIR", "TORRAP_HOSTED_DIR"} {
		value, set := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if set {
				_ = os.Setenv(key, value)
				return
			}
			_ = os.Unsetenv(key)
		})
	}
	got, err := loadTransformSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !got.enabled || !got.editable || got.hosted || got.dir != "./transforms" {
		t.Fatalf("default settings=%+v", got)
	}
}

func TestLoadTransformSettingsHostedDefaults(t *testing.T) {
	for _, key := range []string{"TORRAP_TRANSFORMS_ENABLED", "TORRAP_TRANSFORMS_EDITABLE"} {
		value, set := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if set {
				_ = os.Setenv(key, value)
				return
			}
			_ = os.Unsetenv(key)
		})
	}
	t.Setenv("TORRAP_HOSTED_DIR", "/srv/torrap")
	got, err := loadTransformSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !got.hosted || got.enabled || got.editable || got.dir != "/srv/torrap" {
		t.Fatalf("hosted defaults=%+v", got)
	}
}

func TestPrintStartupSuppressesManagementCapabilities(t *testing.T) {
	const (
		address = "localhost:8080"
		token   = "local-management-token"
		key     = "hosted-management-key"
	)
	t.Run("local default", func(t *testing.T) {
		var output bytes.Buffer
		printStartup(&output, "0.1.0", address, transformSettings{}, false, "/_torrap", token, nil, false)
		if got := output.String(); strings.Contains(got, token) || strings.Contains(got, "Manage:") {
			t.Fatalf("startup output leaked local management capability: %q", got)
		}
	})
	t.Run("local opt-in", func(t *testing.T) {
		var output bytes.Buffer
		printStartup(&output, "0.1.0", address, transformSettings{}, false, "/_torrap", token, nil, true)
		if got := output.String(); !strings.Contains(got, "Manage: http://localhost:8080/_torrap/#manage="+token) {
			t.Fatalf("startup output omitted requested local management URL: %q", got)
		}
	})
	t.Run("hosted", func(t *testing.T) {
		var output bytes.Buffer
		printStartup(&output, "0.1.0", address, transformSettings{hosted: true}, false, "", key, []string{"/b/orders/"}, true)
		if got := output.String(); strings.Contains(got, key) || strings.Contains(got, "Manage:") || !strings.Contains(got, "Capture: http://localhost:8080/b/orders/") {
			t.Fatalf("hosted startup output included a management capability or omitted capture path: %q", got)
		}
	})
}

func TestEnvInt(t *testing.T) {
	tests := []struct {
		val     string
		want    int
		wantErr bool
	}{
		{"", 500, false}, {"10", 10, false}, {"-1", -1, false}, {"abc", 0, true}, {"1.5", 0, true},
	}
	for _, tt := range tests {
		t.Setenv("TORRAP_TEST_INT", tt.val)
		got, err := envInt("TORRAP_TEST_INT", 500)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("envInt(%q)=%d,%v want %d err=%v", tt.val, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestRunRejectsInvalidEnv(t *testing.T) {
	t.Setenv("TORRAP_NO_UI", "yes")
	if err := run([]string{"-version"}); err == nil {
		t.Fatal("run accepted TORRAP_NO_UI=yes; want an error")
	}
}

func TestRunRejectsHostedManagementURL(t *testing.T) {
	t.Setenv("TORRAP_HOSTED_DIR", t.TempDir())
	t.Setenv("TORRAP_TRANSFORMS_ENABLED", "false")
	t.Setenv("TORRAP_TRANSFORMS_EDITABLE", "false")
	if err := run([]string{"-show-management-url", "-version"}); err == nil {
		t.Fatal("run accepted a management URL request in hosted mode")
	}
}

type stubAddr string

func (a stubAddr) Network() string { return "tcp" }
func (a stubAddr) String() string  { return string(a) }

func TestDisplayAddr(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"127.0.0.1:8080", "127.0.0.1:8080"},
		{"0.0.0.0:8080", "localhost:8080"},
		{"[::]:8080", "localhost:8080"},
		{"not-an-addr", "not-an-addr"},
	}
	for _, tt := range tests {
		if got := displayAddr(stubAddr(tt.in)); got != tt.want {
			t.Errorf("displayAddr(%q)=%q want %q", tt.in, got, tt.want)
		}
	}
}

func TestBuildVersion(t *testing.T) {
	orig := version
	t.Cleanup(func() { version = orig })

	version = "dev"
	if got := buildVersion(); got != "dev" {
		t.Errorf("default buildVersion()=%q want %q", got, "dev")
	}

	version = "1.2.3"
	if got := buildVersion(); got != "1.2.3" {
		t.Errorf("override buildVersion()=%q want %q", got, "1.2.3")
	}
}

func TestRunRejectsUnexpectedArgs(t *testing.T) {
	if err := run([]string{"serve", "-no-ui"}); err == nil {
		t.Fatal("run accepted unexpected positional argument; want an error")
	}
}
