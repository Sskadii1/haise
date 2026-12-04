package main

import (
	"bytes"
	"context"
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
)

const version = "0.1.0-p1"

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
	case "project":
		err = cmdProject(os.Args[2:])
	case "task":
		err = cmdTask(os.Args[2:])
	case "node":
		err = cmdNode(os.Args[2:])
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
  haise serve [--listen 127.0.0.1:8372] [--data-dir DIR] [--workers 2] [--node-role control_plane] [--auth-token TOKEN]
  haise status [--api URL] [--token TOKEN]
  haise project <add|list> [flags]
  haise task <submit|list|show|diff|evidence|approve|reject|rework|pause|resume|cancel> [flags]
  haise node list [--api URL] [--token TOKEN]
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

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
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
	listenAddr := fs.String("listen", "127.0.0.1:8372", "HTTP listen address (loopback or Tailscale 100.64.0.0/10)")
	dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
	workers := fs.Int("workers", 2, "maximum concurrent task workers")
	nodeRole := fs.String("node-role", string(domain.NodeRoleControlPlane), "node role (control_plane | worker)")
	nodeName := fs.String("node-name", "", "logical node name")
	authToken := fs.String("auth-token", defaultToken(), "bearer token for API/SSE requests")
	leaseTTL := fs.Duration("lease-ttl", 30*time.Second, "task lease TTL")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if err := policy.ValidateServerBind(*listenAddr, *authToken, *nodeRole); err != nil {
		return err
	}

	dbPath := filepath.Join(*dataDir, "haise.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	nodeID := "node-" + *nodeRole
	compute := provider.NewLocalComputeProvider(nodeID, *dataDir)
	eng, err := controlplane.NewEngine(controlplane.Config{
		DataDir:      *dataDir,
		NodeID:       nodeID,
		NodeName:     *nodeName,
		NodeRole:     domain.NodeRole(*nodeRole),
		MaxWorkers:   *workers,
		LeaseTTL:     *leaseTTL,
		PollInterval: 250 * time.Millisecond,
	}, st, compute, buildProviders(compute))
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := eng.Start(ctx); err != nil {
		return err
	}

	srv := api.NewServer(eng, *authToken)
	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		fmt.Printf("HAISE control plane listening on http://%s (data: %s, workers: %d, role: %s)\n",
			*listenAddr, *dataDir, *workers, *nodeRole)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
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
	client := &http.Client{Timeout: 15 * time.Second}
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
	token := fs.String("token", defaultToken(), "bearer auth token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var res map[string]any
	if err := apiDo("GET", *apiURL, *token, "/api/v1/health", nil, &res); err != nil {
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
		absRepo, err := filepath.Abs(*repo)
		if err != nil {
			return err
		}
		var created domain.Project
		err = apiDo("POST", *apiURL, *token, "/api/v1/projects", domain.Project{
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
		token := fs.String("token", defaultToken(), "bearer auth token")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		var list []domain.Project
		if err := apiDo("GET", *apiURL, *token, "/api/v1/projects", nil, &list); err != nil {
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
		return errors.New("usage: haise task <submit|list|show|diff|evidence|approve|reject|rework|pause|resume|cancel>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "submit":
		fs := flag.NewFlagSet("task submit", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		token := fs.String("token", defaultToken(), "bearer auth token")
		project := fs.String("project", "", "project ID or name")
		title := fs.String("title", "", "task title")
		desc := fs.String("description", "", "task description")
		complexity := fs.String("complexity", "trivial", "trivial | complex")
		providerID := fs.String("provider", "mock", "provider ID (mock | cli-codex | cli-antigravity | cli-copilot)")
		verifyCmd := fs.String("verify-cmd", "", "verification command override")
		requireApproval := fs.Bool("require-approval", false, "require human approval gate")
		specJSON := fs.String("spec", "", "optional JSON spec_payload")
		specFile := fs.String("spec-file", "", "path to JSON spec_payload file")
		idempKey := fs.String("idempotency-key", "", "idempotency key")
		dependsOn := fs.String("depends-on", "", "comma-separated dependency task IDs")
		maxRetries := fs.Int("max-retries", 2, "maximum retries")
		maxRework := fs.Int("max-rework", 2, "maximum rework cycles")
		budget := fs.Int("budget", 300, "budget in seconds")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *project == "" || *title == "" {
			return errors.New("--project and --title are required")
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
		if strings.HasPrefix(*project, "proj-") {
			req["project_id"] = *project
			delete(req, "project_name")
		}
		var created domain.Task
		if err := apiDo("POST", *apiURL, *token, "/api/v1/tasks", req, &created); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(created)

	case "list":
		fs := flag.NewFlagSet("task list", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		token := fs.String("token", defaultToken(), "bearer auth token")
		state := fs.String("state", "", "filter by state")
		projectID := fs.String("project-id", "", "filter by project ID")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		var tasks []domain.Task
		path := fmt.Sprintf("/api/v1/tasks?state=%s&project_id=%s", *state, *projectID)
		if err := apiDo("GET", *apiURL, *token, path, nil, &tasks); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(tasks)

	case "show", "diff", "evidence":
		fs := flag.NewFlagSet("task "+sub, flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		token := fs.String("token", defaultToken(), "bearer auth token")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: haise task %s <task-id>", sub)
		}
		id := fs.Arg(0)
		path := "/api/v1/tasks/" + id
		if sub != "show" {
			path += "/" + sub
		}
		var out any
		if err := apiDo("GET", *apiURL, *token, path, nil, &out); err != nil {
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
		token := fs.String("token", defaultToken(), "bearer auth token")
		reason := fs.String("reason", "", "operator reason")
		actor := fs.String("actor", "cli_operator", "actor identifier")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: haise task %s <task-id> [--reason ...]", sub)
		}
		id := fs.Arg(0)
		var updated domain.Task
		if err := apiDo("POST", *apiURL, *token, fmt.Sprintf("/api/v1/tasks/%s/%s", id, sub), map[string]string{
			"actor":  *actor,
			"reason": *reason,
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

func cmdNode(args []string) error {
	if len(args) < 1 || args[0] != "list" {
		return errors.New("usage: haise node list [--api URL]")
	}
	fs := flag.NewFlagSet("node list", flag.ContinueOnError)
	apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
	token := fs.String("token", defaultToken(), "bearer auth token")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	var nodes []domain.NodeInfo
	if err := apiDo("GET", *apiURL, *token, "/api/v1/nodes", nil, &nodes); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(nodes)
}
