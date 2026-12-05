package controlplane

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/store"
	"github.com/google/uuid"
)

// SystemSnapshot captures point-in-time host, cgroup v2, sampled process-tree, and workspace disk stats.
type SystemSnapshot struct {
	CapturedAt          time.Time            `json:"captured_at"`
	CPUCores            int                  `json:"cpu_cores"`
	TotalRAMBytes       uint64               `json:"total_ram_bytes"`
	AvailRAMBytes       uint64               `json:"avail_ram_bytes"`
	Cgroup              *domain.CgroupLimits `json:"cgroup,omitempty"`
	SampledTreeRSSBytes uint64               `json:"sampled_tree_rss_bytes"`
	SampleNote          string               `json:"sample_note"`
	WorkspaceDiskBytes  int64                `json:"workspace_disk_bytes"`
	HostSpecUnknown     bool                 `json:"host_spec_unknown"`
}

// SystemResourcesProvider abstracts hardware/cgroup telemetry for deterministic governor tests.
type SystemResourcesProvider interface {
	Sample() SystemSnapshot
}

// LinuxSystemResourcesProvider reads live /proc and cgroup v2 hierarchy metrics without external daemons.
type LinuxSystemResourcesProvider struct {
	diskRoots []string
}

// NewLinuxSystemResourcesProvider builds a live Linux resource sampler monitoring diskRoots.
func NewLinuxSystemResourcesProvider(diskRoots ...string) *LinuxSystemResourcesProvider {
	return &LinuxSystemResourcesProvider{diskRoots: diskRoots}
}

func (l *LinuxSystemResourcesProvider) Sample() SystemSnapshot {
	snap := SystemSnapshot{
		CapturedAt:          time.Now().UTC(),
		CPUCores:            runtime.NumCPU(),
		SampledTreeRSSBytes: SampleProcessTreeRSSBytes(os.Getpid()),
		SampleNote:          "periodic /proc walk; short-lived child subprocesses may exit between samples",
		WorkspaceDiskBytes:  measureDirBytes(l.diskRoots...),
		Cgroup:              ReadCurrentCgroupLimits(),
	}
	if f, err := os.Open("/proc/meminfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 2 {
				continue
			}
			valKB, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				continue
			}
			switch fields[0] {
			case "MemTotal:":
				snap.TotalRAMBytes = valKB * 1024
			case "MemAvailable:":
				snap.AvailRAMBytes = valKB * 1024
			}
		}
		_ = f.Close()
	}
	if snap.TotalRAMBytes == 0 || snap.CPUCores <= 0 {
		snap.HostSpecUnknown = true
	}
	return snap
}

// ReadCurrentCgroupLimits traverses the cgroup v2 hierarchy for the current process and computes tightest effective caps.
func ReadCurrentCgroupLimits() *domain.CgroupLimits {
	rawCG, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil
	}
	relPath := ""
	for _, line := range strings.Split(string(rawCG), "\n") {
		if strings.HasPrefix(line, "0::") {
			relPath = strings.TrimSpace(strings.TrimPrefix(line, "0::"))
			break
		}
	}
	if relPath == "" {
		return nil
	}
	baseCG := "/sys/fs/cgroup"
	fullCG := filepath.Clean(filepath.Join(baseCG, strings.TrimPrefix(relPath, "/")))
	if _, err := os.Stat(fullCG); err != nil {
		return nil
	}

	out := &domain.CgroupLimits{Path: relPath}
	if v, ok := readUintCGFile(filepath.Join(fullCG, "memory.current")); ok {
		out.MemoryCurrentBytes = v
	}
	if v, ok := readUintCGFile(filepath.Join(fullCG, "memory.peak")); ok {
		out.MemoryPeakBytes = v
		out.HasMemoryPeak = true
	}
	if v, ok := readIntCGFile(filepath.Join(fullCG, "pids.current")); ok {
		out.PIDsCurrent = v
	}

	// Walk from leaf up to /sys/fs/cgroup picking the minimum finite limit across ancestors.
	cur := fullCG
	for {
		if v, ok := readUintCGFile(filepath.Join(cur, "memory.max")); ok {
			if !out.HasMemoryMax || v < out.MemoryMaxBytes {
				out.MemoryMaxBytes = v
				out.HasMemoryMax = true
			}
		}
		if v, ok := readUintCGFile(filepath.Join(cur, "memory.high")); ok {
			if !out.HasMemoryHigh || v < out.MemoryHighBytes {
				out.MemoryHighBytes = v
				out.HasMemoryHigh = true
			}
		}
		if q, p, ok := readCPUMaxCGFile(filepath.Join(cur, "cpu.max")); ok {
			if out.CPUPeriodUS == 0 || (q*out.CPUPeriodUS < out.CPUQuotaUS*p) {
				out.CPUQuotaUS = q
				out.CPUPeriodUS = p
			}
		}
		if v, ok := readIntCGFile(filepath.Join(cur, "pids.max")); ok {
			if !out.HasPIDsMax || v < out.PIDsMax {
				out.PIDsMax = v
				out.HasPIDsMax = true
			}
		}
		if cur == baseCG || cur == "/" {
			break
		}
		next := filepath.Dir(cur)
		if next == cur || !strings.HasPrefix(next, baseCG) {
			break
		}
		cur = next
	}
	return out
}

func readUintCGFile(p string) (uint64, bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readIntCGFile(p string) (int64, bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readCPUMaxCGFile(p string) (int64, int64, bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, 0, false
	}
	fields := strings.Fields(string(b))
	if len(fields) < 2 || fields[0] == "max" {
		return 0, 0, false
	}
	q, err1 := strconv.ParseInt(fields[0], 10, 64)
	per, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil || per <= 0 || q <= 0 {
		return 0, 0, false
	}
	return q, per, true
}

// SampleProcessTreeRSSBytes performs a point-in-time BFS over /proc/*/status rooted at rootPID, summing VmRSS.
func SampleProcessTreeRSSBytes(rootPID int) uint64 {
	if rootPID <= 0 {
		return 0
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	children := make(map[int][]int)
	rssKB := make(map[int]uint64)
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", ent.Name(), "status"))
		if err != nil {
			continue
		}
		var ppid int
		var rss uint64
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "PPid:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					ppid, _ = strconv.Atoi(fields[1])
				}
			} else if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					rss, _ = strconv.ParseUint(fields[1], 10, 64)
				}
			}
		}
		rssKB[pid] = rss
		if ppid > 0 {
			children[ppid] = append(children[ppid], pid)
		}
	}

	var totalKB uint64
	seen := map[int]bool{rootPID: true}
	queue := []int{rootPID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		totalKB += rssKB[cur]
		for _, ch := range children[cur] {
			if !seen[ch] {
				seen[ch] = true
				queue = append(queue, ch)
			}
		}
	}
	return totalKB * 1024
}

func measureDirBytes(roots ...string) int64 {
	var total int64
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if info, iErr := d.Info(); iErr == nil {
				total += info.Size()
			}
			return nil
		})
	}
	return total
}

// GovernorConfig configures deterministic admission control and backpressure (0..4 workers).
type GovernorConfig struct {
	RequestedConcurrency    int
	Sys                     SystemResourcesProvider
	Store                   *store.SQLiteStore
	DefaultQuota            int
	ProviderConcurrencyCaps map[string]int
	UnknownQuotaProviders   map[string]bool
	AccountConcurrencyCap   int
}

// AdmissionRequest supplies child resource requirements and worker/provider identity to TryAdmit.
type AdmissionRequest struct {
	Child            domain.ChildTask
	WorkerID         domain.AgentRole
	HighestStarvedID string // Non-empty when an older runnable child has waited beyond fairness threshold
}

// ResourceGovernor enforces atomic resource reservation, headroom protection, and zero-oversubscription admission.
type ResourceGovernor struct {
	mu           sync.Mutex
	cfg          GovernorConfig
	reservations map[string]domain.ResourceReservation
	providerUsed map[string]int
	accountUsed  map[string]int
	histMemMB    map[string]int64
	decisions    []domain.AdmissionDecision
	peakWorkers  int
	peakTreeRSS  uint64
	peakCGMem    uint64
	lastSnap     SystemSnapshot
}

// NewResourceGovernor constructs a ResourceGovernor defaulting RequestedConcurrency within [0..4] (<=2 fallback unset).
func NewResourceGovernor(cfg GovernorConfig) *ResourceGovernor {
	if cfg.Sys == nil {
		cfg.Sys = NewLinuxSystemResourcesProvider()
	}
	if cfg.RequestedConcurrency < 0 {
		cfg.RequestedConcurrency = 0
	}
	if cfg.RequestedConcurrency > 4 {
		cfg.RequestedConcurrency = 4
	}
	return &ResourceGovernor{
		cfg:          cfg,
		reservations: make(map[string]domain.ResourceReservation),
		providerUsed: make(map[string]int),
		accountUsed:  make(map[string]int),
		histMemMB:    make(map[string]int64),
	}
}

func effectiveSystemBudget(snap SystemSnapshot) (totalMB, availMB int64, effectiveCPUs int, cgroupFreePIDs int64, hasPIDsLimit bool) {
	totalMB = int64(snap.TotalRAMBytes / (1024 * 1024))
	availMB = int64(snap.AvailRAMBytes / (1024 * 1024))
	effectiveCPUs = snap.CPUCores
	cgroupFreePIDs = 1 << 20

	if snap.Cgroup != nil {
		if snap.Cgroup.HasMemoryMax && snap.Cgroup.MemoryMaxBytes > 0 {
			cgTotal := int64(snap.Cgroup.MemoryMaxBytes / (1024 * 1024))
			if totalMB == 0 || cgTotal < totalMB {
				totalMB = cgTotal
			}
			cgAvail := cgTotal - int64(snap.Cgroup.MemoryCurrentBytes/(1024*1024))
			if cgAvail < 0 {
				cgAvail = 0
			}
			if cgAvail < availMB {
				availMB = cgAvail
			}
		}
		if snap.Cgroup.CPUQuotaUS > 0 && snap.Cgroup.CPUPeriodUS > 0 {
			cgCPUs := int(snap.Cgroup.CPUQuotaUS / snap.Cgroup.CPUPeriodUS)
			if cgCPUs < 1 {
				cgCPUs = 1
			}
			if cgCPUs < effectiveCPUs {
				effectiveCPUs = cgCPUs
			}
		}
		if snap.Cgroup.HasPIDsMax {
			hasPIDsLimit = true
			cgroupFreePIDs = snap.Cgroup.PIDsMax - snap.Cgroup.PIDsCurrent
		}
	}
	return totalMB, availMB, effectiveCPUs, cgroupFreePIDs, hasPIDsLimit
}

func reservedSystemHeadroomMB(totalMB int64) int64 {
	if totalMB <= 0 {
		return 1536
	}
	if totalMB <= 8192 {
		h := totalMB * 25 / 100
		if h < 1536 {
			h = 1536
		}
		return h
	}
	h := totalMB * 20 / 100
	if h < 2048 {
		h = 2048
	}
	return h
}

func (g *ResourceGovernor) effectiveChildMemRequestMB(child domain.ChildTask) int64 {
	reqMem := child.ResourceRequest.MemoryMB
	if reqMem <= 0 {
		if strings.EqualFold(child.ResourceRequest.WorkloadClass, "io") {
			reqMem = 512
		} else {
			reqMem = 1024
		}
	}
	if h, ok := g.histMemMB[child.PlanTaskID]; ok && h > reqMem {
		reqMem = h
	}
	return reqMem
}

func (g *ResourceGovernor) recordDecisionLocked(d domain.AdmissionDecision) {
	g.decisions = append(g.decisions, d)
	if len(g.decisions) > 50 {
		g.decisions = g.decisions[len(g.decisions)-50:]
	}
}

func (g *ResourceGovernor) EffectiveMaxConcurrency(snap SystemSnapshot, workloadClass string) int {
	if snap.HostSpecUnknown || snap.TotalRAMBytes == 0 || snap.CPUCores <= 0 {
		return 0
	}
	if g.cfg.RequestedConcurrency <= 0 {
		return 0
	}
	_, _, effectiveCPUs, _, _ := effectiveSystemBudget(snap)
	capN := g.cfg.RequestedConcurrency
	if capN > 4 {
		capN = 4
	}
	if strings.EqualFold(workloadClass, "io") {
		ioMax := effectiveCPUs * 2
		if ioMax < 1 {
			ioMax = 1
		}
		if capN > ioMax {
			capN = ioMax
		}
		return capN
	}
	if capN > effectiveCPUs {
		capN = effectiveCPUs
	}
	return capN
}

// TryAdmit atomically evaluates hardware/cgroup headroom, provider limits, and fairness before reserving capacity.
func (g *ResourceGovernor) TryAdmit(ctx context.Context, req AdmissionRequest) (domain.ResourceReservation, domain.AdmissionDecision) {
	snap := g.cfg.Sys.Sample()
	now := time.Now().UTC()

	g.mu.Lock()
	g.lastSnap = snap
	if snap.SampledTreeRSSBytes > g.peakTreeRSS {
		g.peakTreeRSS = snap.SampledTreeRSSBytes
	}
	if snap.Cgroup != nil && snap.Cgroup.HasMemoryPeak && snap.Cgroup.MemoryPeakBytes > g.peakCGMem {
		g.peakCGMem = snap.Cgroup.MemoryPeakBytes
	}

	reqMem := g.effectiveChildMemRequestMB(req.Child)
	reqCPU := req.Child.ResourceRequest.CPUMilli
	if reqCPU <= 0 {
		reqCPU = 1000
	}
	reqDisk := req.Child.ResourceRequest.DiskMB
	if reqDisk <= 0 {
		reqDisk = 64
	}
	workload := req.Child.ResourceRequest.WorkloadClass
	if workload == "" {
		workload = "cpu"
	}

	var usedMemMB int64
	for _, r := range g.reservations {
		usedMemMB += r.MemoryMB
	}
	activeCount := len(g.reservations)
	totalMB, availMB, effectiveCPUs, freePIDs, hasPIDLimit := effectiveSystemBudget(snap)
	effCap := g.EffectiveMaxConcurrency(snap, workload)

	recordDeny := func(code, detail string) (domain.ResourceReservation, domain.AdmissionDecision) {
		dec := domain.AdmissionDecision{
			ChildTaskID:    req.Child.ID,
			ParentTaskID:   req.Child.ParentTaskID,
			Admitted:       false,
			ReasonCode:     code,
			ReasonDetail:   detail,
			EffectiveCap:   effCap,
			ActiveWorkers:  activeCount,
			RequestedMemMB: reqMem,
			AvailableMemMB: availMB - usedMemMB,
			DecidedAt:      now,
		}
		g.recordDecisionLocked(dec)
		g.mu.Unlock()
		return domain.ResourceReservation{}, dec
	}

	if snap.HostSpecUnknown || snap.TotalRAMBytes == 0 || snap.CPUCores <= 0 {
		return recordDeny("ADMISSION_DENIED_UNKNOWN_HARDWARE", "unknown host memory or CPU count; failing safe with zero concurrency")
	}

	if g.cfg.RequestedConcurrency == 0 || effCap == 0 {
		return recordDeny("ADMISSION_PAUSED_ZERO_CAP", fmt.Sprintf("effective concurrency cap is 0 (requested=%d cpus=%d)", g.cfg.RequestedConcurrency, effectiveCPUs))
	}
	if activeCount >= effCap {
		return recordDeny("ADMISSION_DEFERRED_CONCURRENCY_CAP", fmt.Sprintf("active workers %d >= effective cap %d (workload=%s cpus=%d)", activeCount, effCap, workload, effectiveCPUs))
	}
	if req.HighestStarvedID != "" && req.HighestStarvedID != req.Child.ID {
		return recordDeny("ADMISSION_DEFERRED_FAIRNESS", fmt.Sprintf("deferring %s to prevent starvation of older ready child %s", req.Child.PlanTaskID, req.HighestStarvedID))
	}

	headroomMB := reservedSystemHeadroomMB(totalMB)
	allocatableMB := availMB - usedMemMB - headroomMB
	if allocatableMB < reqMem {
		return recordDeny("ADMISSION_DEFERRED_MEMORY", fmt.Sprintf("allocatable RAM %d MiB (avail=%d reserved=%d headroom=%d) < requested %d MiB", allocatableMB, availMB, usedMemMB, headroomMB, reqMem))
	}

	if hasPIDLimit && freePIDs-int64(activeCount*8) < 24 {
		return recordDeny("ADMISSION_DEFERRED_CGROUP_PIDS", fmt.Sprintf("remaining cgroup PID headroom %d too small", freePIDs))
	}

	provID := req.Child.ProviderID
	if provCap, hasExplicit := g.cfg.ProviderConcurrencyCaps[provID]; hasExplicit {
		if provCap <= 0 {
			return recordDeny("ADMISSION_DENIED_PROVIDER_DISABLED", fmt.Sprintf("provider %q concurrency cap=%d", provID, provCap))
		}
		if g.providerUsed[provID] >= provCap {
			return recordDeny("ADMISSION_DEFERRED_PROVIDER_CAP", fmt.Sprintf("provider %q at concurrency cap %d", provID, provCap))
		}
	} else if g.cfg.UnknownQuotaProviders[provID] {
		// Never treat UNKNOWN provider quota/limits as unlimited; restrict conservatively to 1 concurrent call.
		if g.providerUsed[provID] >= 1 {
			return recordDeny("ADMISSION_DEFERRED_UNKNOWN_QUOTA_CAP", fmt.Sprintf("provider %q has UNKNOWN quota; conservative cap=1", provID))
		}
	}

	acctKey := provID + ":" + req.Child.AccountID
	if g.cfg.AccountConcurrencyCap > 0 && req.Child.AccountID != "" && g.accountUsed[acctKey] >= g.cfg.AccountConcurrencyCap {
		return recordDeny("ADMISSION_DEFERRED_ACCOUNT_CAP", fmt.Sprintf("account %q at cap %d", acctKey, g.cfg.AccountConcurrencyCap))
	}

	res := domain.ResourceReservation{
		ID:            "res-" + uuid.NewString()[:8],
		ChildTaskID:   req.Child.ID,
		ParentTaskID:  req.Child.ParentTaskID,
		ProviderID:    provID,
		AccountID:     req.Child.AccountID,
		WorkerID:      req.WorkerID,
		WorkloadClass: workload,
		MemoryMB:      reqMem,
		CPUMilli:      reqCPU,
		DiskMB:        reqDisk,
		ReservedAt:    now,
	}
	g.reservations[res.ID] = res
	g.providerUsed[provID]++
	if req.Child.AccountID != "" {
		g.accountUsed[acctKey]++
	}
	if len(g.reservations) > g.peakWorkers {
		g.peakWorkers = len(g.reservations)
	}
	dec := domain.AdmissionDecision{
		ChildTaskID:    req.Child.ID,
		ParentTaskID:   req.Child.ParentTaskID,
		Admitted:       true,
		ReasonCode:     "ADMITTED",
		ReasonDetail:   fmt.Sprintf("reserved %d MiB (%d/%d active, headroom %d MiB)", reqMem, len(g.reservations), effCap, headroomMB),
		EffectiveCap:   effCap,
		ActiveWorkers:  len(g.reservations),
		RequestedMemMB: reqMem,
		AvailableMemMB: availMB - usedMemMB - reqMem,
		DecidedAt:      now,
	}
	g.recordDecisionLocked(dec)
	g.mu.Unlock()

	// Check persistent provider quota budget outside lock and refund atomic reservation on exhaustion.
	if g.cfg.DefaultQuota > 0 && g.cfg.Store != nil {
		acct := req.Child.AccountID
		if acct == "" {
			acct = "default"
		}
		window := time.Now().UTC().Format("2006-01-02")
		if qErr := g.cfg.Store.CheckAndReserveQuota(ctx, provID, acct, window, 1, g.cfg.DefaultQuota); qErr != nil {
			g.Release(res.ID, "", 0)
			g.mu.Lock()
			qDec := domain.AdmissionDecision{
				ChildTaskID:    req.Child.ID,
				ParentTaskID:   req.Child.ParentTaskID,
				Admitted:       false,
				ReasonCode:     "ADMISSION_DENIED_QUOTA_EXHAUSTED",
				ReasonDetail:   qErr.Error(),
				EffectiveCap:   effCap,
				ActiveWorkers:  len(g.reservations),
				RequestedMemMB: reqMem,
				AvailableMemMB: availMB - usedMemMB,
				DecidedAt:      time.Now().UTC(),
			}
			g.recordDecisionLocked(qDec)
			g.mu.Unlock()
			return domain.ResourceReservation{}, qDec
		}
	}

	return res, dec
}

// Release frees an atomic resource reservation and records historical memory usage for future estimates.
func (g *ResourceGovernor) Release(resID, planTaskID string, observedMemBytes uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.reservations[resID]
	if !ok {
		return
	}
	delete(g.reservations, resID)
	if g.providerUsed[r.ProviderID] > 0 {
		g.providerUsed[r.ProviderID]--
	}
	if r.AccountID != "" {
		k := r.ProviderID + ":" + r.AccountID
		if g.accountUsed[k] > 0 {
			g.accountUsed[k]--
		}
	}
	if planTaskID != "" && observedMemBytes > 0 {
		obsMB := int64(observedMemBytes / (1024 * 1024))
		if obsMB > g.histMemMB[planTaskID] {
			g.histMemMB[planTaskID] = obsMB
		}
	}
}

// PeakMetrics returns observed peak concurrent workers, sampled process-tree RSS, and peak cgroup memory.
func (g *ResourceGovernor) PeakMetrics() (peakWorkers int, sampledTreePeak uint64, cgroupPeak uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.peakWorkers, g.peakTreeRSS, g.peakCGMem
}

// PopulateSnapshot fills live system/cgroup, active reservations, and recent admission decisions into PoolSnapshot.
func (g *ResourceGovernor) PopulateSnapshot(ps *domain.PoolSnapshot) {
	snap := g.cfg.Sys.Sample()
	g.mu.Lock()
	defer g.mu.Unlock()

	totalMB, availMB, _, _, _ := effectiveSystemBudget(snap)
	var reservedMem, reservedCPU int64
	resList := make([]domain.ResourceReservation, 0, len(g.reservations))
	for _, r := range g.reservations {
		reservedMem += r.MemoryMB
		reservedCPU += r.CPUMilli
		resList = append(resList, r)
	}
	decs := append([]domain.AdmissionDecision{}, g.decisions...)

	ps.RequestedConcurrency = g.cfg.RequestedConcurrency
	ps.EffectiveMaxAdmitted = g.EffectiveMaxConcurrency(snap, "cpu")
	ps.ActiveWorkers = len(resList)
	ps.ReservedMemoryMB = reservedMem
	ps.ReservedCPUMilli = reservedCPU
	ps.TotalHostRAMMB = totalMB
	ps.AvailableHostRAMMB = availMB - reservedMem
	if ps.AvailableHostRAMMB < 0 {
		ps.AvailableHostRAMMB = 0
	}
	ps.CPUCores = snap.CPUCores
	ps.SampledTreeRSSBytes = snap.SampledTreeRSSBytes
	ps.SampleNote = snap.SampleNote
	ps.WorkspaceDiskBytes = snap.WorkspaceDiskBytes
	ps.Cgroup = snap.Cgroup
	ps.Reservations = resList
	ps.RecentDecisions = decs
	ps.CapturedAt = snap.CapturedAt
}
