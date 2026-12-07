// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import "testing"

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
