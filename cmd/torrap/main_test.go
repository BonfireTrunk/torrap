// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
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
