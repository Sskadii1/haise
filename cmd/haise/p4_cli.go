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

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/runner"
	"github.com/Sskadii1/haise/internal/transport"
)

func defaultCACert() string {
	return os.Getenv("HAISE_CA_CERT")
}

func apiDoTLS(method, apiURL, token, pathStr, caCert, cliCert, cliKey, tlsHost string, body any, out any) error {
	if caCert == "" {
		caCert = defaultCACert()
	}
	if cliCert == "" {
		cliCert = os.Getenv("HAISE_CLIENT_CERT")
	}
	if cliKey == "" {
		cliKey = os.Getenv("HAISE_CLIENT_KEY")
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(apiURL, "/")+pathStr, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	tlsCfg, err := transport.BuildClientTLSConfig(caCert, cliCert, cliKey, tlsHost)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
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

func cmdPKI(args []string) error {
	if len(args) < 1 || args[0] != "generate" {
		return errors.New("usage: haise pki generate --dir DIR [--hosts h1,h2] [--clients c1,c2] [--valid-days 1] [--force]")
	}
	fs := flag.NewFlagSet("pki generate", flag.ContinueOnError)
	dir := fs.String("dir", filepath.Join(defaultDataDir(), "pki"), "PKI output directory")
	hosts := fs.String("hosts", "127.0.0.1,localhost", "comma-separated SAN IPs/DNS names for server cert")
	clients := fs.String("clients", "", "comma-separated client certificate common names for optional mTLS")
	validDays := fs.Int("valid-days", 1, "certificate validity in days (1..365)")
	force := fs.Bool("force", false, "explicitly overwrite existing PKI keys and certificates")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *validDays < 1 || *validDays > 365 {
		return fmt.Errorf("--valid-days must be between 1 and 365, got %d", *validDays)
	}
	var hostList, cliList []string
	for _, h := range strings.Split(*hosts, ",") {
		if t := strings.TrimSpace(h); t != "" {
			hostList = append(hostList, t)
		}
	}
	for _, c := range strings.Split(*clients, ",") {
		if t := strings.TrimSpace(c); t != "" {
			cliList = append(cliList, t)
		}
	}
	paths, err := transport.GeneratePKI(transport.PKIOptions{
		Dir:         *dir,
		Hosts:       hostList,
		ClientNames: cliList,
		ValidFor:    time.Duration(*validDays) * 24 * time.Hour,
		Force:       *force,
	})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(paths)
}

func cmdNode(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: haise node <enroll-token|enroll|run|list|inspect|drain|resume|quarantine|revoke|rotate-token|policy> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "enroll-token":
		fs := flag.NewFlagSet("node enroll-token", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "operator bearer token")
		caCert := fs.String("ca-cert", "", "CA certificate path for TLS verification")
		nodeName := fs.String("name", "", "target node name")
		role := fs.String("role", string(domain.NodeRoleWorker), "allowed role (worker | control_plane)")
		maxWorkers := fs.Int("max-workers", 2, "authorized worker limit (0..4)")
		maxMemMB := fs.Int64("max-memory-mb", 0, "authorized node memory ceiling MB (0=auto)")
		providersCSV := fs.String("providers", "", "comma-separated allowed providers")
		workloadsCSV := fs.String("workloads", "", "comma-separated allowed workload classes")
		reqAgg := fs.Bool("require-aggregate-limits", false, "require cgroup v2 / container aggregate limits on node")
		ttlSec := fs.Int("ttl-seconds", 900, "enrollment token TTL seconds")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *nodeName == "" {
			return errors.New("--name is required")
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		pol := &domain.NodeOperatorPolicy{
			Enabled:                true,
			MaxWorkers:             *maxWorkers,
			MaxMemoryMB:            *maxMemMB,
			RequireAggregateLimits: *reqAgg,
		}
		for _, p := range strings.Split(*providersCSV, ",") {
			if t := strings.TrimSpace(p); t != "" {
				pol.AllowedProviders = append(pol.AllowedProviders, t)
			}
		}
		for _, w := range strings.Split(*workloadsCSV, ",") {
			if t := strings.TrimSpace(w); t != "" {
				pol.AllowedWorkloadClasses = append(pol.AllowedWorkloadClasses, t)
			}
		}
		var out map[string]any
		if err := apiDoTLS("POST", *apiURL, resolvedTok, "/api/v1/cluster/enrollment-tokens", *caCert, "", "", "", map[string]any{
			"node_name":         *nodeName,
			"allowed_role":      *role,
			"ttl_seconds":       *ttlSec,
			"authorized_policy": pol,
		}, &out); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)

	case "enroll":
		fs := flag.NewFlagSet("node enroll", flag.ContinueOnError)
		cpURL := fs.String("control-plane", defaultAPIURL(), "control plane https URL")
		enrTok := fs.String("enrollment-token", "", "single-use operator enrollment token")
		nodeName := fs.String("name", "", "node name")
		role := fs.String("role", string(domain.NodeRoleWorker), "node role (worker)")
		dataDir := fs.String("data-dir", filepath.Join(defaultDataDir(), "runner"), "runner data dir")
		credsFile := fs.String("credentials", "", "credentials output JSON file (0600)")
		caCert := fs.String("ca-cert", defaultCACert(), "CA cert path for TLS verification")
		cliCert := fs.String("client-cert", os.Getenv("HAISE_CLIENT_CERT"), "optional mTLS client cert path")
		cliKey := fs.String("client-key", os.Getenv("HAISE_CLIENT_KEY"), "optional mTLS client key path")
		tlsHost := fs.String("tls-server-name", "", "optional expected TLS ServerName")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *enrTok == "" {
			return errors.New("--enrollment-token is required")
		}
		credsPath := *credsFile
		if credsPath == "" {
			credsPath = filepath.Join(*dataDir, "credentials.json")
		}
		creds, err := runner.Enroll(context.Background(), runner.EnrollOptions{
			ControlPlaneURL: *cpURL,
			EnrollmentToken: *enrTok,
			NodeName:        *nodeName,
			Role:            domain.NodeRole(*role),
			DataDir:         *dataDir,
			CredsPath:       credsPath,
			CACertPath:      *caCert,
			ClientCertPath:  *cliCert,
			ClientKeyPath:   *cliKey,
			TLSServerName:   *tlsHost,
		})
		if err != nil {
			return err
		}
		out := map[string]any{
			"node_id":           creds.NodeID,
			"node_name":         creds.NodeName,
			"role":              creds.Role,
			"control_plane_url": creds.ControlPlaneURL,
			"credentials_file":  credsPath,
			"token_expires_at":  creds.TokenExpiresAt,
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)

	case "run":
		fs := flag.NewFlagSet("node run", flag.ContinueOnError)
		dataDir := fs.String("data-dir", filepath.Join(defaultDataDir(), "runner"), "runner data dir")
		credsFile := fs.String("credentials", "", "runner credentials JSON path")
		workers := fs.Int("workers", 2, "local worker concurrency ceiling (1..4)")
		hbInt := fs.Duration("heartbeat-interval", 5*time.Second, "heartbeat cadence")
		pollInt := fs.Duration("poll-interval", 150*time.Millisecond, "work pull poll interval")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		credsPath := *credsFile
		if credsPath == "" {
			credsPath = filepath.Join(*dataDir, "credentials.json")
		}
		creds, err := runner.LoadCredentials(credsPath)
		if err != nil {
			return err
		}
		r, err := runner.New(runner.Config{
			Creds:             creds,
			CredsPath:         credsPath,
			DataDir:           *dataDir,
			MaxWorkers:        *workers,
			HeartbeatInterval: *hbInt,
			PollInterval:      *pollInt,
		})
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		fmt.Printf("HAISE node runner %s (%s) connecting to %s (workers=%d)\n", creds.NodeName, creds.NodeID, creds.ControlPlaneURL, *workers)
		return r.Run(ctx)

	case "list":
		fs := flag.NewFlagSet("node list", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "operator bearer token")
		caCert := fs.String("ca-cert", "", "CA certificate path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		var snap domain.ClusterSnapshot
		if err := apiDoTLS("GET", *apiURL, resolvedTok, "/api/v1/cluster", *caCert, "", "", "", nil, &snap); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(snap)

	case "inspect":
		fs := flag.NewFlagSet("node inspect", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "operator bearer token")
		caCert := fs.String("ca-cert", "", "CA certificate path")
		id, err := parseTaskIDAndFlags(fs, rest)
		if err != nil || id == "" {
			return errors.New("usage: haise node inspect <node-id> [--api URL] [--ca-cert CERT]")
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		var out map[string]any
		if err := apiDoTLS("GET", *apiURL, resolvedTok, "/api/v1/cluster/nodes/"+id, *caCert, "", "", "", nil, &out); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)

	case "drain", "resume", "quarantine", "revoke", "rotate-token":
		fs := flag.NewFlagSet("node "+sub, flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "operator bearer token")
		caCert := fs.String("ca-cert", "", "CA certificate path")
		reason := fs.String("reason", "", "operator reason")
		actor := fs.String("actor", "cli_operator", "actor name")
		id, err := parseTaskIDAndFlags(fs, rest)
		if err != nil || id == "" {
			return fmt.Errorf("usage: haise node %s <node-id> [--reason ...]", sub)
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		var out map[string]any
		if err := apiDoTLS("POST", *apiURL, resolvedTok, fmt.Sprintf("/api/v1/cluster/nodes/%s/%s", id, sub), *caCert, "", "", "", map[string]string{
			"actor":  *actor,
			"reason": *reason,
		}, &out); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)

	case "policy":
		fs := flag.NewFlagSet("node policy", flag.ContinueOnError)
		apiURL := fs.String("api", defaultAPIURL(), "control plane URL")
		dataDir := fs.String("data-dir", defaultDataDir(), "persistent data directory")
		token := fs.String("token", defaultToken(), "operator bearer token")
		caCert := fs.String("ca-cert", "", "CA certificate path")
		enabled := fs.Bool("enabled", true, "enable scheduling on node")
		maxWorkers := fs.Int("max-workers", 2, "max workers (0..4)")
		maxMemMB := fs.Int64("max-memory-mb", 0, "max memory MB")
		reqAgg := fs.Bool("require-aggregate-limits", false, "require cgroup/container aggregate limits")
		id, err := parseTaskIDAndFlags(fs, rest)
		if err != nil || id == "" {
			return errors.New("usage: haise node policy <node-id> [--enabled true|false] [--max-workers N]")
		}
		resolvedTok, _, _, err := ensureOrLoadAuthToken(*dataDir, *token, false)
		if err != nil {
			return err
		}
		var out domain.NodeInfo
		if err := apiDoTLS("PUT", *apiURL, resolvedTok, "/api/v1/cluster/nodes/"+id+"/policy", *caCert, "", "", "", domain.NodeOperatorPolicy{
			Enabled:                *enabled,
			MaxWorkers:             *maxWorkers,
			MaxMemoryMB:            *maxMemMB,
			RequireAggregateLimits: *reqAgg,
		}, &out); err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)

	default:
		return fmt.Errorf("unknown node subcommand %q", sub)
	}
}
