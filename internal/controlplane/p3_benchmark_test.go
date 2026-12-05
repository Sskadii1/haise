package controlplane

import (
	"context"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/debate"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/provider"
)

type benchSample struct {
	TotalWallMs      int64
	QueueWaitMs      int64
	ExecutionMs      int64
	IntegrationMs    int64
	VerificationMs   int64
	EffectiveCap     int
	PeakConcurrent   int
	PeakCPMRSSBytes  uint64
	SampledTreeBytes uint64
	CgroupPeakBytes  uint64
}

func medianInt64(vals []int64) (med, minV, maxV int64) {
	c := append([]int64{}, vals...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	return c[len(c)/2], c[0], c[len(c)-1]
}

// TestP3ControlledBenchmarkSuite measures 1 vs 2 vs 4 worker scaling on both I/O-bound and CPU-bound
// multi-child graphs on real devbox Linux host telemetry (1 cold warmup + 3 warm runs per config).
// Guarded by HAISE_RUN_BENCHMARKS=1 so routine go test runs remain fast.
func TestP3ControlledBenchmarkSuite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping benchmark in -short mode")
	}
	if getenv := tGetenv("HAISE_RUN_BENCHMARKS"); getenv != "1" {
		t.Skip("set HAISE_RUN_BENCHMARKS=1 to run P3 controlled benchmarks")
	}

	planTasks := []debate.ProposedPlanTask{
		{ID: "B1", Title: "Worker 1", OwnedFiles: []string{"b1.txt"}, VerificationCmd: "go test ./...", AcceptanceTests: []string{"1"}},
		{ID: "B2", Title: "Worker 2", OwnedFiles: []string{"b2.txt"}, VerificationCmd: "go test ./...", AcceptanceTests: []string{"2"}},
		{ID: "B3", Title: "Worker 3", OwnedFiles: []string{"b3.txt"}, VerificationCmd: "go test ./...", AcceptanceTests: []string{"3"}},
		{ID: "B4", Title: "Worker 4", OwnedFiles: []string{"b4.txt"}, VerificationCmd: "go test ./...", AcceptanceTests: []string{"4"}},
	}

	workloads := []struct {
		name      string
		class     string
		verifyCmd string
		delayMs   int
	}{
		{name: "WorkloadA_IO_Bound_4Children", class: "io", verifyCmd: "", delayMs: 300},
		{name: "WorkloadB_CPU_Bound_LinuxNS_GoTest", class: "cpu", verifyCmd: "go test ./...", delayMs: 0},
	}

	t.Log("workload | req_workers | runs | wall_med_ms (min-max) | wait_ms (min-max) | exec_ms (min-max) | int_ms (min-max) | ver_ms (min-max) | eff_cap | peak_workers | peak_cp_rss_mib | sampled_tree_mib")
	for _, wl := range workloads {
		for _, reqW := range []int{1, 2, 4} {
			var warmSamples []benchSample
			for runIdx := 0; runIdx < 4; runIdx++ { // run 0 = cold, runs 1..3 = measured warm runs
				var sample benchSample
				t.Run(fmt.Sprintf("%s_w%d_r%d", wl.name, reqW, runIdx), func(t *testing.T) {
					ptCopy := make([]debate.ProposedPlanTask, len(planTasks))
					copy(ptCopy, planTasks)
					for i := range ptCopy {
						ptCopy[i].VerificationCmd = wl.verifyCmd
					}
					prov := newP3PlanMockProvider("mock", ptCopy)
					st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
						c.RequestedWorkers = reqW
						c.MaxWorkers = reqW
						// Explicitly use live LinuxSystemResourcesProvider on devbox without mocking host CPUs!
						c.SystemResources = nil
					}, prov)

					spec := map[string]any{
						"summary": fmt.Sprintf("Benchmark %s workers=%d run=%d", wl.name, reqW, runIdx),
						"p3_default_resources": map[string]any{
							"workload_class": wl.class,
							"memory_mb":      256,
						},
						"child_specs": map[string]any{
							"B1": provider.MockChildSpec{DelayMs: wl.delayMs},
							"B2": provider.MockChildSpec{DelayMs: wl.delayMs},
							"B3": provider.MockChildSpec{DelayMs: wl.delayMs},
							"B4": provider.MockChildSpec{DelayMs: wl.delayMs},
						},
					}

					start := time.Now()
					ctx := context.Background()
					task, _, err := st.SubmitTask(ctx, domain.Task{
						ProjectID:          proj.ID,
						Title:              fmt.Sprintf("%s w=%d r=%d", wl.name, reqW, runIdx),
						Complexity:         domain.ComplexityComplex,
						ProviderID:         "mock",
						SubleadAProviderID: "mock",
						SubleadBProviderID: "mock",
						VerifyCommand:      wl.verifyCmd,
						RequireApproval:    false,
						SpecPayload:        mustSpecJSON(t, spec),
					}, nil)
					if err != nil {
						t.Fatal(err)
					}
					eng.Wake()
					_ = waitForStates(t, st, task.ID, 60*time.Second, domain.StateAwaitingApproval, domain.StateCompleted)
					wallMs := time.Since(start).Milliseconds()

					tel, tErr := st.GetLatestP3Telemetry(ctx, task.ID)
					if tErr != nil {
						t.Fatal(tErr)
					}
					sample = benchSample{
						TotalWallMs:      wallMs,
						QueueWaitMs:      tel.QueueWaitTotalMs,
						ExecutionMs:      tel.ExecutionTotalMs,
						IntegrationMs:    tel.IntegrationTotalMs,
						VerificationMs:   tel.VerificationTotalMs,
						EffectiveCap:     tel.EffectiveConcurrency,
						PeakConcurrent:   tel.PeakConcurrentWorkers,
						PeakCPMRSSBytes:  tel.PeakControlPlaneRSS,
						SampledTreeBytes: tel.SampledPeakTreeRSS,
						CgroupPeakBytes:  tel.CgroupPeakMemoryBytes,
					}
				})
				if runIdx > 0 { // exclude cold run 0 from warm statistics
					warmSamples = append(warmSamples, sample)
				}
			}

			var walls, waits, execs, ints, vers []int64
			var maxPeak int
			var effCap int
			var maxCPRSS, maxTreeRSS uint64
			for _, s := range warmSamples {
				walls = append(walls, s.TotalWallMs)
				waits = append(waits, s.QueueWaitMs)
				execs = append(execs, s.ExecutionMs)
				ints = append(ints, s.IntegrationMs)
				vers = append(vers, s.VerificationMs)
				effCap = s.EffectiveCap
				if s.PeakConcurrent > maxPeak {
					maxPeak = s.PeakConcurrent
				}
				if s.PeakCPMRSSBytes > maxCPRSS {
					maxCPRSS = s.PeakCPMRSSBytes
				}
				if s.SampledTreeBytes > maxTreeRSS {
					maxTreeRSS = s.SampledTreeBytes
				}
			}
			wMed, wMin, wMax := medianInt64(walls)
			qMed, qMin, qMax := medianInt64(waits)
			eMed, eMin, eMax := medianInt64(execs)
			iMed, iMin, iMax := medianInt64(ints)
			vMed, vMin, vMax := medianInt64(vers)
			t.Logf("%s | %d | 1cold+3warm | %d (%d-%d) | %d (%d-%d) | %d (%d-%d) | %d (%d-%d) | %d (%d-%d) | %d | %d | %.2f | %.2f",
				wl.name, reqW, wMed, wMin, wMax, qMed, qMin, qMax, eMed, eMin, eMax, iMed, iMin, iMax, vMed, vMin, vMax,
				effCap, maxPeak, float64(maxCPRSS)/(1024*1024), float64(maxTreeRSS)/(1024*1024))
		}
	}
}

func tGetenv(key string) string {
	return os.Getenv(key)
}
