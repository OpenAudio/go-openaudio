package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/shirou/gopsutil/v4/disk"
)

func TestCoreDiskHealthStatus(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, path      string
		threshold, want int
		header          string
	}{
		{"disabled", dir + "/missing", 0, 200, ""},
		{"available", dir, 100, 200, "ok"},
		{"unavailable", dir + "/missing", 85, 503, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/health_check", nil), w)
			if got := coreDiskHealthStatus(c, tc.path, tc.threshold); got != tc.want || w.Header().Get("X-OpenAudio-Core-Disk-Status") != tc.header {
				t.Errorf("got status %d, headers %v", got, w.Header())
			}
		})
	}
}

func TestCoreDiskThreshold(t *testing.T) {
	for _, tc := range []struct {
		used uint64
		want int
	}{{84, 200}, {85, 503}, {100, 503}} {
		header := http.Header{}
		usage := &disk.UsageStat{Used: tc.used, Free: 100 - tc.used, UsedPercent: float64(tc.used)}
		if got := reportCoreDiskUsage(header, usage, 85); got != tc.want {
			t.Errorf("%d%% used: got HTTP %d, want %d", tc.used, got, tc.want)
		}
	}
}
