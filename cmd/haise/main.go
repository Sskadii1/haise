package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Sskadii1/haise/internal/api"
	"github.com/Sskadii1/haise/internal/controlplane"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/policy"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
	"github.com/Sskadii1/haise/internal/transport"
)

const version = "0.4.0-p4a"

func defaultDataDir() string {
	if v := os.Getenv("HAISE_DATA_DIR"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".haise"
	}
	return filepath.Join(home, ".haise")
}

func defaultAPIURL() string {
	if v := os.Getenv("HAISE_API"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://127.0.0.1:8372"
}

func defaultToken() string {
	return os.Getenv("HAISE_AUTH_TOKEN")
}

// ensureOrLoadAuthToken resolves an explicit token or reads/generates <dataDir>/auth.token (0600)
// without ever printing token bytes to stdout or stderr.
func ensureOrLoadAuthToken(dataDir, explicit string, createIfMissing bool) (token string, tokenFile string, generated bool, err error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed, "", false, nil
	}
	tokPath := filepath.Join(dataDir, "auth.token")
	raw, readErr := os.ReadFile(tokPath)
	if readErr == nil {
		if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
			return trimmed, tokPath, false, nil
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return "", tokPath, false, readErr
	}
	if !createIfMissing {
		return "", tokPath, false, nil
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", tokPath, false, err
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", tokPath, false, err
	}
	tok := hex.EncodeToString(buf[:])
	if err := os.WriteFile(tokPath, []byte(tok+"\n"), 0o600); err != nil {
		return "", tokPath, false, err
	}
	return tok, tokPath, true, nil
}

func buildProviders(compute provider.ComputeProvider) []provider.IntelligenceProvider {
	provs := []provider.IntelligenceProvider{
		provider.NewMockIntelligenceProvider(),
	}
	for _, id := range []string{"cli-codex", "cli-antigravity", "cli-copilot"} {
		if prof, ok := provider.KnownCLIProfiles[id]; ok {
			provs = append(provs, provider.NewCLIIntelligenceProvider(prof, compute))
		}
	}
	return provs
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	var err error
	switch os.Args[1] {
	case "version":
		fmt.Printf("haise %s\n", version)
	case "doctor":
		err = cmdDoctor(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	case "status":
		err = cmdStatus(os.Args[2:])
	case "pool":
		err = cmdPool(os.Args[2:])
	case "project":
		err = cmdProject(os.Args[2:])
	case "task":
		err = cmdTask(os.Args[2:])
	case "node":
		err = cmdNode(os.Args[2:])
	case "pki":
		err = cmdPKI(os.Args[2:])
	case "help", "-h", "--help":
		printUsage()
	default:
		printUsage()
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`HAISE V9 — Hybrid Adaptive Intelligence & Software Engineering Control Plane

Usage:
  haise version
  haise doctor [--json] [--data-dir DIR]
  haise serve [--listen 127.0.0.1:8372] [--data-dir DIR] [--workers 2] [--local-workers -1] [--heartbeat-timeout 20s] [--tls-cert CRT --tls-key KEY]
  haise status [--api URL] [--data-dir DIR] [--token TOKEN]
  haise pool [--api URL] [--data-dir DIR] [--token TOKEN]
  haise project <add|list> [flags]
  haise task <submit|list|show|diff|evidence|debate|graph|approve|reject|rework|pause|resume|cancel> [flags]
  haise node <enroll-token|enroll|run|list|inspect|drain|resume|quarantine|revoke|rotate-token|policy> [flags]
  haise pki generate --dir DIR [--hosts 127.0.0.1,localhost] [--clients worker-1]
`)
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	dataDir := fs.String("data-dir", defaultDataDir(), "data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}

	compute := provider.NewLocalComputeProvider("doctor-probe", *dataDir)
	report, err := provider.RunDoctor(context.Background(), compute, buildProviders(compute))
	if err != nil {
		return err
	}

	sysSampler := controlplane.NewLinuxSystemResourcesProvider(
		filepath.Join(*dataDir, "workspaces"),
		filepath.Join(*dataDir, "candidates"),
		filepath.Join(*dataDir, "artifacts"),
	)
	sysSnap := sysSampler.Sample()
	gov := controlplane.NewResourceGovernor(controlplane.GovernorConfig{
		RequestedConcurrency: 4,
		Sys:                  sysSampler,
	})
	cpuCap := gov.EffectiveMaxConcurrency(sysSnap, "cpu")
	ioCap := gov.EffectiveMaxConcurrency(sysSnap, "io")

	if *jsonOut {
		out := map[string]any{
			"checked_at":     report.CheckedAt,
			"hardware":       report.Hardware,
			"sandboxes":      report.Sandboxes,
			"toolchains":     report.Toolchains,
			"upstream_tools": report.UpstreamTools,
			"providers":      report.Providers,
			"cgroup":         sysSnap.Cgroup,
			"pool_capacity": map[string]any{
				"requested_max":          4,
				"effective_cpu_cap":      cpuCap,
				"effective_io_cap":       ioCap,
				"avail_ram_mb":           sysSnap.AvailRAMBytes / (1024 * 1024),
				"total_ram_mb":           sysSnap.TotalRAMBytes / (1024 * 1024),
				"sampled_tree_rss_bytes": sysSnap.SampledTreeRSSBytes,
				"sample_note":            sysSnap.SampleNote,
			},
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	hw := report.Hardware
	fmt.Printf("Hardware: %s (%s/%s) | %d CPUs (%s) | RAM: %d MB avail / %d MB total\n",
		hw.Hostname, hw.OS, hw.Arch, hw.CPUCores, hw.CPUModel,
		hw.AvailRAMBytes/(1024*1024), hw.TotalRAMBytes/(1024*1024),
	)
	if hw.GPUName != "" {
		fmt.Printf("GPU: %s (%d MB VRAM)\n", hw.GPUName, hw.GPUVRAMMB)
	} else {
		fmt.Println("GPU: none detected")
	}

	if sysSnap.Cgroup != nil {
		memStr := "max"
		if sysSnap.Cgroup.HasMemoryMax {
			memStr = fmt.Sprintf("%d MiB (cur=%d MiB, peak=%d MiB)",
				sysSnap.Cgroup.MemoryMaxBytes/(1024*1024),
				sysSnap.Cgroup.MemoryCurrentBytes/(1024*1024),
				sysSnap.Cgroup.MemoryPeakBytes/(1024*1024),
			)
		}
		cpuStr := "max"
		if sysSnap.Cgroup.CPUQuotaUS > 0 && sysSnap.Cgroup.CPUPeriodUS > 0 {
			cpuStr = fmt.Sprintf("%d/%d us", sysSnap.Cgroup.CPUQuotaUS, sysSnap.Cgroup.CPUPeriodUS)
		}
		pidsStr := "max"
		if sysSnap.Cgroup.HasPIDsMax {
			pidsStr = fmt.Sprintf("%d (cur=%d)", sysSnap.Cgroup.PIDsMax, sysSnap.Cgroup.PIDsCurrent)
		}
		fmt.Printf("Cgroup v2 (%s): mem=%s | cpu=%s | pids=%s\n", sysSnap.Cgroup.Path, memStr, cpuStr, pidsStr)
	}
	fmt.Printf("Worker Pool Effective Capacity (requested up to 4): cpu-bound=%d | io-bound=%d\n", cpuCap, ioCap)

	fmt.Println("\nSandbox Isolation Backends:")
	for _, s := range report.Sandboxes {
		detail := s.IsolationDetail
		if !s.Available && s.BlockerReason != "" {
			detail = s.BlockerReason
		}
		fmt.Printf("  %-12s %-15s %s (aggregate_limits_enforced=%t)\n", s.Kind, s.Readiness, detail, s.AggregateLimitsEnforced)
		if s.LimitScopeNote != "" {
			fmt.Printf("    limit_scope: %s\n", s.LimitScopeNote)
		}
	}
	fmt.Println("\nLocal Toolchains:")
	for _, t := range report.Toolchains {
		fmt.Printf("  %-12s %-15s %s\n", t.ID, t.Readiness, t.Detail)
	}
	fmt.Println("\nUpstream & External CLIs:")
	for _, u := range report.UpstreamTools {
		fmt.Printf("  %-12s %-15s %s\n", u.ID, u.Readiness, u.Detail)
	}
	fmt.Println("\nIntelligence Providers:")
	for _, p := range report.Providers {
		fmt.Printf("  %-16s %-15s %s\n", p.ID, p.Readiness, p.Detail)
	}
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listenAddr := fs.String("listen", "127.0.0.1:8372", "HTTP/HTTPS listen address (loopback or Tailscale 100.64.0.0/10)")
	dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
	workers := fs.Int("workers", 2, "maximum cluster-wide concurrent coding workers (1..4)")
	localWorkers := fs.Int("local-workers", -1, "local control-plane worker slots (-1=use --workers, 0=remote-only)")
	nodeRole := fs.String("node-role", string(domain.NodeRoleControlPlane), "node role (control_plane | worker)")
	nodeName := fs.String("node-name", "", "logical node name")
	authToken := fs.String("auth-token", defaultToken(), "bearer token for operator API/SSE requests")
	leaseTTL := fs.Duration("lease-ttl", 30*time.Second, "task lease TTL")
	hbTimeout := fs.Duration("heartbeat-timeout", 20*time.Second, "remote node heartbeat timeout before offline/reclaim")
	reqAgg := fs.Bool("require-aggregate-limits", false, "require cgroup v2 or container aggregate limits on all workers")
	tlsCert := fs.String("tls-cert", "", "path to TLS 1.3 server certificate PEM")
	tlsKey := fs.String("tls-key", "", "path to TLS 1.3 server private key PEM")
	tlsClientCA := fs.String("tls-client-ca", "", "optional client CA PEM for mutual TLS")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *workers < 1 || *workers > 4 {
		return fmt.Errorf("--workers must be between 1 and 4, got %d", *workers)
	}
	if *localWorkers > *workers {
		return fmt.Errorf("--local-workers (%d) cannot exceed --workers (%d)", *localWorkers, *workers)
	}

	resolvedToken, tokenFile, generated, err := ensureOrLoadAuthToken(*dataDir, *authToken, true)
	if err != nil {
		return err
	}
	if err := policy.ValidateServerBind(*listenAddr, resolvedToken, *nodeRole); err != nil {
		return err
	}

	var tlsCfgErr error
	var srvTLS *http.Server
	_ = srvTLS
	useTLS := *tlsCert != "" || *tlsKey != ""
	var tlsConfigReady bool
	if useTLS {
		if _, tlsCfgErr = transport.BuildServerTLSConfig(*tlsCert, *tlsKey, *tlsClientCA); tlsCfgErr != nil {
			return tlsCfgErr
		}
		tlsConfigReady = true
	}

	dbPath := filepath.Join(*dataDir, "haise.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	reqLocal := *workers
	disableLocal := false
	explicitZero := false
	if *localWorkers == 0 {
		reqLocal = 0
		disableLocal = true
		explicitZero = true
	} else if *localWorkers > 0 {
		reqLocal = *localWorkers
	}

	nodeID := "node-" + *nodeRole
	compute := provider.NewLocalComputeProvider(nodeID, *dataDir)
	eng, err := controlplane.NewEngine(controlplane.Config{
		DataDir:                *dataDir,
		NodeID:                 nodeID,
		NodeName:               *nodeName,
		NodeRole:               domain.NodeRole(*nodeRole),
		MaxWorkers:             *workers,
		RequestedWorkers:       reqLocal,
		GovernorExplicitZero:   explicitZero,
		DisableLocalWorkers:    disableLocal,
		HeartbeatTimeout:       *hbTimeout,
		RequireAggregateLimits: *reqAgg,
		LeaseTTL:               *leaseTTL,
		PollInterval:           250 * time.Millisecond,
	}, st, compute, buildProviders(compute))
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := eng.Start(ctx); err != nil {
		return err
	}

	srv := api.NewServer(eng, resolvedToken)
	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}
	scheme := "http"
	if tlsConfigReady {
		tlsCfg, err := transport.BuildServerTLSConfig(*tlsCert, *tlsKey, *tlsClientCA)
		if err != nil {
			return err
		}
		httpSrv.TLSConfig = tlsCfg
		scheme = "https"
	}

	tokNote := "explicit/env"
	if tokenFile != "" {
		if generated {
			tokNote = "generated " + tokenFile + " (0600)"
		} else {
			tokNote = "loaded " + tokenFile
		}
	}

	errCh := make(chan error, 1)
	go func() {
		fmt.Printf("HAISE control plane listening on %s://%s (data: %s, workers: %d, local_workers: %d, role: %s, auth: %s)\n",
			scheme, *listenAddr, *dataDir, *workers, reqLocal, *nodeRole, tokNote)
		var serveErr error
		if tlsConfigReady {
			serveErr = httpSrv.ListenAndServeTLS("", "")
		} else {
			serveErr = httpSrv.ListenAndServe()
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		eng.Stop()
		return nil
	case err := <-errCh:
		eng.Stop()
		return err
	}
}

func apiDo(method, apiURL, token, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(apiURL, "/")+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	tlsCfg, err := transport.BuildClientTLSConfig(os.Getenv("HAISE_CA_CERT"), os.Getenv("HAISE_CLIENT_CERT"), os.Getenv("HAISE_CLIENT_KEY"), "")
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errBody) == nil && errBody.Error != "" {
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, errBody.Error)
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
	dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
	token := fs.String("token", defaultToken(), "bearer auth token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
	if err != nil {
		return err
	}
	var res map[string]any
	if err := apiDo("GET", *apiURL, resolvedTok, "/api/v1/health", nil, &res); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

func cmdPool(args []string) error {
	fs := flag.NewFlagSet("pool", flag.ContinueOnError)
	apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
	dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
	token := fs.String("token", defaultToken(), "bearer auth token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
	if err != nil {
		return err
	}
	var res map[string]any
	if err := apiDo("GET", *apiURL, resolvedTok, "/api/v1/pool", nil, &res); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

func cmdProject(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: haise project <add|list> [flags]")
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("project add", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "bearer auth token")
		name := fs.String("name", "", "project name")
		repo := fs.String("repo", "", "absolute repository path")
		branch := fs.String("branch", "main", "default branch")
		verifyCmd := fs.String("verify-cmd", "", "default verification command")
		requireApproval := fs.Bool("require-approval", false, "require human approval before completion")
		secLab := fs.Bool("security-lab-scope", false, "authorized isolated security lab project")
		scopeManifest := fs.String("scope-manifest", "", "scope manifest path for security research")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *name == "" || *repo == "" {
			return errors.New("--name and --repo are required")
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		absRepo, err := filepath.Abs(*repo)
		if err != nil {
			return err
		}
		var created domain.Project
		err = apiDo("POST", *apiURL, resolvedTok, "/api/v1/projects", domain.Project{
			Name:              *name,
			RepoPath:          absRepo,
			DefaultBranch:     *branch,
			VerifyCommand:     *verifyCmd,
			RequireApproval:   *requireApproval,
			SecurityLabScope:  *secLab,
			ScopeManifestPath: *scopeManifest,
		}, &created)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(created)

	case "list":
		fs := flag.NewFlagSet("project list", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "bearer auth token")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		var list []domain.Project
		if err := apiDo("GET", *apiURL, resolvedTok, "/api/v1/projects", nil, &list); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(list)
	default:
		return fmt.Errorf("unknown project subcommand %q", args[0])
	}
}

func cmdTask(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: haise task <submit|list|show|diff|evidence|debate|approve|reject|rework|pause|resume|cancel>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "submit":
		fs := flag.NewFlagSet("task submit", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "bearer auth token")
		project := fs.String("project", "", "project ID or name")
		title := fs.String("title", "", "task title")
		desc := fs.String("description", "", "task description")
		complexity := fs.String("complexity", "trivial", "trivial | standard | complex | high_uncertainty")
		providerID := fs.String("provider", "mock", "provider ID (mock | cli-codex | cli-antigravity | cli-copilot)")
		subleadA := fs.String("sublead-a-provider", "", "Sublead A provider ID override")
		subleadB := fs.String("sublead-b-provider", "", "Sublead B provider ID override")
		subleadAAcct := fs.String("sublead-a-account", "", "Sublead A account ID")
		subleadBAcct := fs.String("sublead-b-account", "", "Sublead B account ID")
		verifyCmd := fs.String("verify-cmd", "", "verification command override")
		requireApproval := fs.Bool("require-approval", false, "require human approval gate")
		specJSON := fs.String("spec", "", "optional JSON spec_payload")
		specFile := fs.String("spec-file", "", "path to JSON spec_payload file")
		idempKey := fs.String("idempotency-key", "", "idempotency key")
		dependsOn := fs.String("depends-on", "", "comma-separated dependency task IDs")
		maxRetries := fs.Int("max-retries", 2, "maximum retries")
		maxRework := fs.Int("max-rework", 2, "maximum rework cycles")
		maxDebate := fs.Int("max-debate-rounds", 0, "optional maximum debate rounds override")
		maxCalls := fs.Int("max-provider-calls", 0, "optional maximum debate provider calls override")
		debateBudget := fs.Int("debate-budget", 0, "optional debate budget in seconds override")
		budget := fs.Int("budget", 300, "budget in seconds")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *project == "" || *title == "" {
			return errors.New("--project and --title are required")
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		payloadSpec := *specJSON
		if *specFile != "" {
			b, err := os.ReadFile(*specFile)
			if err != nil {
				return err
			}
			payloadSpec = string(b)
		}
		var deps []string
		for _, item := range strings.Split(*dependsOn, ",") {
			if s := strings.TrimSpace(item); s != "" {
				deps = append(deps, s)
			}
		}
		req := map[string]any{
			"idempotency_key":   *idempKey,
			"project_name":      *project,
			"title":             *title,
			"description":       *desc,
			"complexity":        *complexity,
			"provider_id":       *providerID,
			"verify_command":    *verifyCmd,
			"require_approval":  *requireApproval,
			"spec_payload":      payloadSpec,
			"max_retries":       *maxRetries,
			"max_rework_cycles": *maxRework,
			"budget_seconds":    *budget,
			"depends_on":        deps,
		}
		if *subleadA != "" {
			req["sublead_a_provider_id"] = *subleadA
		}
		if *subleadB != "" {
			req["sublead_b_provider_id"] = *subleadB
		}
		if *subleadAAcct != "" {
			req["sublead_a_account_id"] = *subleadAAcct
		}
		if *subleadBAcct != "" {
			req["sublead_b_account_id"] = *subleadBAcct
		}
		if *maxDebate > 0 {
			req["max_debate_rounds"] = *maxDebate
		}
		if *maxCalls > 0 {
			req["max_provider_calls"] = *maxCalls
		}
		if *debateBudget > 0 {
			req["debate_budget_seconds"] = *debateBudget
		}
		if strings.HasPrefix(*project, "proj-") {
			req["project_id"] = *project
			delete(req, "project_name")
		}
		var created domain.Task
		if err := apiDo("POST", *apiURL, resolvedTok, "/api/v1/tasks", req, &created); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(created)

	case "list":
		fs := flag.NewFlagSet("task list", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "bearer auth token")
		state := fs.String("state", "", "filter by state")
		projectID := fs.String("project-id", "", "filter by project ID")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		var tasks []domain.Task
		path := fmt.Sprintf("/api/v1/tasks?state=%s&project_id=%s", *state, *projectID)
		if err := apiDo("GET", *apiURL, resolvedTok, path, nil, &tasks); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(tasks)

	case "graph":
		fs := flag.NewFlagSet("task graph", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "bearer auth token")
		id, err := parseTaskIDAndFlags(fs, rest)
		if err != nil {
			return err
		}
		if id == "" {
			return errors.New("usage: haise task graph <task-id>")
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		var childrenRes, intRes map[string]any
		if err := apiDo("GET", *apiURL, resolvedTok, "/api/v1/tasks/"+id+"/children", nil, &childrenRes); err != nil {
			return err
		}
		if err := apiDo("GET", *apiURL, resolvedTok, "/api/v1/tasks/"+id+"/integration", nil, &intRes); err != nil {
			return err
		}
		out := map[string]any{
			"task_id":     id,
			"children":    childrenRes["children"],
			"attempts":    childrenRes["attempts"],
			"telemetry":   childrenRes["telemetry"],
			"checkpoint":  intRes["checkpoint"],
			"integration": intRes["queue"],
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)

	case "show", "diff", "evidence", "debate":
		fs := flag.NewFlagSet("task "+sub, flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "bearer auth token")
		id, err := parseTaskIDAndFlags(fs, rest)
		if err != nil {
			return err
		}
		if id == "" {
			return fmt.Errorf("usage: haise task %s <task-id>", sub)
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		path := "/api/v1/tasks/" + id
		if sub != "show" {
			path += "/" + sub
		}
		var out any
		if err := apiDo("GET", *apiURL, resolvedTok, path, nil, &out); err != nil {
			return err
		}
		if sub == "diff" {
			if m, ok := out.(map[string]any); ok {
				if d, ok := m["diff"].(string); ok {
					fmt.Print(d)
					return nil
				}
			}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)

	case "approve", "reject", "rework", "pause", "resume", "cancel":
		fs := flag.NewFlagSet("task "+sub, flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "bearer auth token")
		reason := fs.String("reason", "", "operator reason")
		actor := fs.String("actor", "cli_operator", "actor identifier")
		expectedCommit := fs.String("expected-commit", "", "expected baseline commit SHA binding")
		expectedArtifact := fs.String("expected-artifact-hash", "", "expected verification artifact SHA-256 binding")
		id, err := parseTaskIDAndFlags(fs, rest)
		if err != nil {
			return err
		}
		if id == "" {
			return fmt.Errorf("usage: haise task %s <task-id> [--reason ...]", sub)
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		var updated domain.Task
		if err := apiDo("POST", *apiURL, resolvedTok, fmt.Sprintf("/api/v1/tasks/%s/%s", id, sub), map[string]string{
			"actor":                  *actor,
			"reason":                 *reason,
			"expected_commit_sha":    *expectedCommit,
			"expected_artifact_hash": *expectedArtifact,
		}, &updated); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(updated)

	default:
		return fmt.Errorf("unknown task subcommand %q", sub)
	}
}

func parseTaskIDAndFlags(fs *flag.FlagSet, args []string) (string, error) {
	var pos []string
	rem := args
	for len(rem) > 0 {
		if err := fs.Parse(rem); err != nil {
			return "", err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		if rest[0] == "--" {
			pos = append(pos, rest[1:]...)
			break
		}
		pos = append(pos, rest[0])
		rem = rest[1:]
	}
	if len(pos) == 0 {
		return "", nil
	}
	return pos[0], nil
}
