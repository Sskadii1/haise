package runner_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/transport"
)

type p4BenchRun struct {
	WallMs        int64
	CPVmRSSKB     int64
	RunnerVmRSSKB int64
}

func readProcVmRSSKB(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	var val int64
	for _, line := range splitLines(string(raw)) {
		var kb int64
		if _, err := fmt.Sscanf(line, "VmRSS: %d kB", &kb); err == nil {
			val = kb
			break
		}
	}
	return val
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func startBenchControlPlane(t *testing.T, logPath, dataDir string, port int, pki *transport.TestPKIPaths, workers, localWorkers int) (*managedProc, string, string) {
	t.Helper()
	bin := buildTestHaiseBinary(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	apiURL := "https://" + addr
	args := []string{
		"serve",
		"--listen", addr,
		"--data-dir", dataDir,
		"--workers", strconv.Itoa(workers),
		"--local-workers", strconv.Itoa(localWorkers),
		"--heartbeat-timeout", "5s",
		"--lease-ttl", "6s",
		"--tls-cert", pki.ServerCertPath,
		"--tls-key", pki.ServerKeyPath,
	}
	mp := startManagedProc(t, bin, logPath, nil, args...)
	tok := waitForTokenFile(t, filepath.Join(dataDir, "auth.token"))
	cli := newTLSHTTPClient(t, pki.CACertPath)
	waitForCPHealth(t, cli, apiURL, tok)
	return mp, apiURL, tok
}

func benchMedianMinMax(vals []int64) (med, minV, maxV int64) {
	c := append([]int64{}, vals...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	return c[len(c)/2], c[0], c[len(c)-1]
}

// TestP4ControlledBenchmarkSuite benchmarks P4A multi-process TLS 1.3 execution on devbox loopback:
// LocalOnly (2w) vs Remote 1 Runner (2 slots) vs Remote 2 Runners (4 slots) across I/O-bound and CPU-bound
// 4-child parallel DAGs, plus a SIGKILL failover latency sample. Guarded by HAISE_RUN_BENCHMARKS=1.
func TestP4ControlledBenchmarkSuite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping benchmark in -short mode")
	}
	if os.Getenv("HAISE_RUN_BENCHMARKS") != "1" {
		t.Skip("set HAISE_RUN_BENCHMARKS=1 to run P4 controlled benchmarks")
	}

	configs := []struct {
		name         string
		workers      int
		localWorkers int
		runnerCount  int
		slotsEach    int
	}{
		{name: "LocalOnly_2Workers", workers: 2, localWorkers: 2, runnerCount: 0, slotsEach: 0},
		{name: "Remote_1Runner_2Slots", workers: 4, localWorkers: 0, runnerCount: 1, slotsEach: 2},
		{name: "Remote_2Runners_4Slots", workers: 4, localWorkers: 0, runnerCount: 2, slotsEach: 2},
	}

	workloads := []struct {
		name      string
		verifyCmd string
		delayMS   int
	}{
		{name: "WorkloadA_IO_4Children_300ms", verifyCmd: "", delayMS: 300},
		{name: "WorkloadB_CPU_4Children_LinuxNS_GoTest", verifyCmd: "go test ./...", delayMS: 0},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			pki, err := transport.GenerateTestPKI(t.TempDir(), []string{"127.0.0.1", "localhost"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			cpData := t.TempDir()
			port := getFreePort(t)
			cpProc, apiURL, opToken := startBenchControlPlane(t, filepath.Join(cpData, "cp.log"), cpData, port, pki, cfg.workers, cfg.localWorkers)
			cli := newTLSHTTPClient(t, pki.CACertPath)

			idleCPKB := readProcVmRSSKB(cpProc.cmd.Process.Pid)
			var rProcs []*managedProc
			var idleRunnerSumKB int64
			for r := 0; r < cfg.runnerCount; r++ {
				info := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, fmt.Sprintf("bench-r%d", r+1), cfg.slotsEach)
				rp := startRealRunner(t, info, cfg.slotsEach)
				rProcs = append(rProcs, rp)
			}
			if cfg.runnerCount > 0 {
				waitForOnlineNodes(t, cli, apiURL, opToken, cfg.runnerCount)
				for _, rp := range rProcs {
					idleRunnerSumKB += readProcVmRSSKB(rp.cmd.Process.Pid)
				}
			}

			for _, wl := range workloads {
				t.Run(wl.name, func(t *testing.T) {
					repoPath, baselineSHA, goModSHA := createSampleGoRepo(t)
					addArgs := []string{
						"project", "add",
						"--api", apiURL,
						"--data-dir", cpData,
						"--name", fmt.Sprintf("bench-%s-%s", cfg.name, wl.name),
						"--repo", repoPath,
					}
					if wl.verifyCmd != "" {
						addArgs = append(addArgs, "--verify-cmd", wl.verifyCmd)
					}
					projJSON := runHaiseCLI(t, pki.CACertPath, addArgs...)
					var proj struct{ ID string }
					_ = json.Unmarshal([]byte(projJSON), &proj)

					planTasks := []map[string]any{
						{"id": "b1", "title": "Child 1", "owned_files": []string{"pkg/b1.go", "pkg/b1_test.go"}, "acceptance_tests": []string{"TestB1"}},
						{"id": "b2", "title": "Child 2", "owned_files": []string{"pkg/b2.go", "pkg/b2_test.go"}, "acceptance_tests": []string{"TestB2"}},
						{"id": "b3", "title": "Child 3", "owned_files": []string{"pkg/b3.go", "pkg/b3_test.go"}, "acceptance_tests": []string{"TestB3"}},
						{"id": "b4", "title": "Child 4", "owned_files": []string{"pkg/b4.go", "pkg/b4_test.go"}, "acceptance_tests": []string{"TestB4"}},
					}
					childSpecs := map[string]any{}
					for i := 1; i <= 4; i++ {
						childSpecs[fmt.Sprintf("b%d", i)] = map[string]any{
							"delay_ms": wl.delayMS,
							"files": []map[string]string{
								{"path": fmt.Sprintf("pkg/b%d.go", i), "content": fmt.Sprintf("package pkg\n\nfunc B%d() int { return %d }\n", i, i)},
								{"path": fmt.Sprintf("pkg/b%d_test.go", i), "content": fmt.Sprintf("package pkg\n\nimport \"testing\"\n\nfunc TestB%d(t *testing.T) {\n\tif B%d() != %d { t.Fatal(\"fail\") }\n}\n", i, i, i)},
							},
						}
					}
					spec := map[string]any{
						"summary":         wl.name,
						"sublead_scripts": makeSubleadAgreementScripts(baselineSHA, goModSHA, planTasks, wl.name),
						"child_specs":     childSpecs,
					}
					specStr := mustMarshalJSON(t, spec)

					snapBefore := fetchClusterSnapshot(t, cli, apiURL, opToken)
					var runs []p4BenchRun
					for iter := 0; iter < 4; iter++ { // 1 cold warmup + 3 warm runs
						t0 := time.Now()
						tJSON := runHaiseCLI(t, pki.CACertPath,
							"task", "submit", "--api", apiURL, "--data-dir", cpData,
							"--project", proj.ID, "--title", fmt.Sprintf("Run-%d", iter),
							"--complexity", "complex", "--provider", "mock",
							"--sublead-a-provider", "mock", "--sublead-b-provider", "mock",
							"--spec", specStr,
						)
						var td struct{ ID string }
						_ = json.Unmarshal([]byte(tJSON), &td)
						waitForTaskStateHTTP(t, cli, apiURL, opToken, td.ID, 60*time.Second, domain.StateCompleted)
						wallMs := time.Since(t0).Milliseconds()
						if iter > 0 {
							var activeRK int64
							for _, rp := range rProcs {
								activeRK += readProcVmRSSKB(rp.cmd.Process.Pid)
							}
							runs = append(runs, p4BenchRun{
								WallMs:        wallMs,
								CPVmRSSKB:     readProcVmRSSKB(cpProc.cmd.Process.Pid),
								RunnerVmRSSKB: activeRK,
							})
						}
					}
					snapAfter := fetchClusterSnapshot(t, cli, apiURL, opToken)

					var walls []int64
					var maxCPKB, maxRKB int64
					for _, r := range runs {
						walls = append(walls, r.WallMs)
						if r.CPVmRSSKB > maxCPKB {
							maxCPKB = r.CPVmRSSKB
						}
						if r.RunnerVmRSSKB > maxRKB {
							maxRKB = r.RunnerVmRSSKB
						}
					}
					med, minW, maxW := benchMedianMinMax(walls)
					srcDelta := snapAfter.Metrics.SourceBytesTransferred - snapBefore.Metrics.SourceBytesTransferred
					artDelta := snapAfter.Metrics.ArtifactBytesTransferred - snapBefore.Metrics.ArtifactBytesTransferred
					t.Logf("BENCH config=%s workload=%s warm_wall_ms median=%d min=%d max=%d idle_cp_rss_kib=%d active_cp_rss_kib=%d idle_runners_rss_kib=%d active_runners_rss_kib=%d source_bytes=%d artifact_bytes=%d sched_ms=%.2f assign_ms=%.2f xfer_ms=%.2f",
						cfg.name, wl.name, med, minW, maxW, idleCPKB, maxCPKB, idleRunnerSumKB, maxRKB,
						srcDelta, artDelta, snapAfter.Metrics.SchedulingLatencyMsLast,
						snapAfter.Metrics.AssignmentLatencyMsLast, snapAfter.Metrics.ArtifactTransferMsLast,
					)
				})
			}
		})
	}

	t.Run("Failover_SIGKILL_RecoveryLatency", func(t *testing.T) {
		pki, err := transport.GenerateTestPKI(t.TempDir(), []string{"127.0.0.1", "localhost"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		cpData := t.TempDir()
		port := getFreePort(t)
		_, apiURL, opToken := startBenchControlPlane(t, filepath.Join(cpData, "cp.log"), cpData, port, pki, 4, 0)
		cli := newTLSHTTPClient(t, pki.CACertPath)

		rA := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, "bench-kill-a", 1)
		rB := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, "bench-kill-b", 1)
		pA := startRealRunner(t, rA, 1)
		pB := startRealRunner(t, rB, 1)
		waitForOnlineNodes(t, cli, apiURL, opToken, 2)

		repoPath, baselineSHA, goModSHA := createSampleGoRepo(t)
		projJSON := runHaiseCLI(t, pki.CACertPath, "project", "add", "--api", apiURL, "--data-dir", cpData, "--name", "bench-failover", "--repo", repoPath, "--verify-cmd", "go test ./...")
		var proj struct{ ID string }
		_ = json.Unmarshal([]byte(projJSON), &proj)

		planTasks := []map[string]any{
			{"id": "fk1", "title": "Failover latency sample", "owned_files": []string{"pkg/fk.go", "pkg/fk_test.go"}, "acceptance_tests": []string{"TestFK"}},
		}
		spec := map[string]any{
			"summary":         "SIGKILL failover timing benchmark",
			"sublead_scripts": makeSubleadAgreementScripts(baselineSHA, goModSHA, planTasks, "Failover latency"),
			"child_specs": map[string]any{
				"fk1": map[string]any{
					"delay_ms": 1500,
					"files": []map[string]string{
						{"path": "pkg/fk.go", "content": "package pkg\n\nfunc FK() int { return 1 }\n"},
						{"path": "pkg/fk_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestFK(t *testing.T) { if FK() != 1 { t.Fatal() } }\n"},
					},
				},
			},
		}
		tJSON := runHaiseCLI(t, pki.CACertPath, "task", "submit", "--api", apiURL, "--data-dir", cpData,
			"--project", proj.ID, "--title", "Failover Bench", "--complexity", "complex",
			"--provider", "mock", "--sublead-a-provider", "mock", "--sublead-b-provider", "mock", "--spec", mustMarshalJSON(t, spec))
		var td struct{ ID string }
		_ = json.Unmarshal([]byte(tJSON), &td)

		var assignedNode string
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			for _, a := range fetchClusterAssignments(t, cli, apiURL, opToken) {
				if a.ParentTaskID == td.ID && a.AttemptNumber == 1 {
					assignedNode = a.NodeID
					break
				}
			}
			if assignedNode != "" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if assignedNode == "" {
			t.Fatal("timed out waiting for attempt 1 assignment")
		}
		killTime := time.Now()
		if assignedNode == rB.NodeID {
			pB.sigkill()
		} else {
			pA.sigkill()
		}
		waitForTaskStateHTTP(t, cli, apiURL, opToken, td.ID, 30*time.Second, domain.StateCompleted)
		recoveryWallMs := time.Since(killTime).Milliseconds()
		snap := fetchClusterSnapshot(t, cli, apiURL, opToken)
		if snap.OnlineNodes < 1 {
			t.Fatalf("unexpected snapshot: %+v", snap)
		}
		// Ensure http package used cleanly (e.g., for status checks if expanded).
		_ = http.StatusOK
		t.Logf("BENCH failover_sigkill_to_completed_ms=%d store_recovery_duration_ms=%.2f assignments_expired=%d assignments_reassigned=%d",
			recoveryWallMs, snap.Metrics.RecoveryDurationMsLast, snap.Metrics.AssignmentsExpired, snap.Metrics.AssignmentsReassigned)
	})
}
