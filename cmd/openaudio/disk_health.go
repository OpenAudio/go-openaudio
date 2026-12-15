package main

import (
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"
	"github.com/shirou/gopsutil/v4/disk"
)

// coreDiskHealthStatus checks the filesystem holding the core database even
// when PostgreSQL or the core status poller is unavailable.
func coreDiskHealthStatus(c echo.Context, rootDir string, maxUsedPercent int) int {
	if maxUsedPercent == 0 {
		return http.StatusOK
	}
	header := c.Response().Header()
	header.Set("Cache-Control", "no-store")
	usage, err := disk.UsageWithContext(c.Request().Context(), rootDir)
	if err != nil {
		usage = nil
	}
	return reportCoreDiskUsage(header, usage, maxUsedPercent)
}

func reportCoreDiskUsage(header http.Header, usage *disk.UsageStat, maxUsedPercent int) int {
	if usage == nil || usage.Used+usage.Free == 0 || maxUsedPercent < 0 || maxUsedPercent > 100 {
		header.Set("X-OpenAudio-Core-Disk-Status", "unknown")
		return http.StatusServiceUnavailable
	}
	header.Set("X-OpenAudio-Core-Disk-Used-Percent", strconv.FormatFloat(usage.UsedPercent, 'f', 2, 64))
	if usage.UsedPercent >= float64(maxUsedPercent) {
		header.Set("X-OpenAudio-Core-Disk-Status", "low-space")
		return http.StatusServiceUnavailable
	}
	header.Set("X-OpenAudio-Core-Disk-Status", "ok")
	return http.StatusOK
}
