package controlplane

import (
	"runtime"
	"time"

	"github.com/Sskadii1/haise/internal/provider"
)

// ResourceSnapshot captures live process and host memory usage for acceptance verification.
type ResourceSnapshot struct {
	CapturedAt      time.Time `json:"captured_at"`
	ProcessRSSBytes uint64    `json:"process_rss_bytes"`
	ProcessRSSMB    float64   `json:"process_rss_mb"`
	HeapAllocBytes  uint64    `json:"heap_alloc_bytes"`
	HeapInuseBytes  uint64    `json:"heap_inuse_bytes"`
	GoSysBytes      uint64    `json:"go_sys_bytes"`
	NumGoroutine    int       `json:"num_goroutine"`
	NumGC           uint32    `json:"num_gc"`
}

// CaptureResourceSnapshot reads exact process VmRSS and Go runtime heap stats.
func CaptureResourceSnapshot() ResourceSnapshot {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	rss := provider.ReadSelfRSSBytes()
	return ResourceSnapshot{
		CapturedAt:      time.Now().UTC(),
		ProcessRSSBytes: rss,
		ProcessRSSMB:    float64(rss) / (1024.0 * 1024.0),
		HeapAllocBytes:  ms.HeapAlloc,
		HeapInuseBytes:  ms.HeapInuse,
		GoSysBytes:      ms.Sys,
		NumGoroutine:    runtime.NumGoroutine(),
		NumGC:           ms.NumGC,
	}
}
