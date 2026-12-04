package policy

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strings"

	"github.com/Sskadii1/haise/internal/domain"
)

var (
	ErrPolicyDenied          = errors.New("policy denied")
	ErrApprovalGateMandatory = errors.New("mandatory approval gate cannot be bypassed")
)

var tailscalePrefix = netip.MustParsePrefix("100.64.0.0/10")

// GateDecision captures the deterministic policy verdict at task completion/review.
type GateDecision struct {
	AllowComplete   bool   `json:"allow_complete"`
	RequireApproval bool   `json:"require_approval"`
	RequestRework   bool   `json:"request_rework"`
	Escalate        bool   `json:"escalate"`
	Reason          string `json:"reason"`
}

// ValidateServerBind enforces Section 3 (Node A non-persistent) and Section 13 (least-privilege bind).
func ValidateServerBind(listenAddr, authToken, nodeRole string) error {
	switch domain.NodeRole(nodeRole) {
	case domain.NodeRoleClientOnly:
		return fmt.Errorf("%w: client_only node cannot host persistent HAISE control plane", ErrPolicyDenied)
	case domain.NodeRoleEphemeralColab:
		return fmt.Errorf("%w: ephemeral_colab node cannot host persistent HAISE services", ErrPolicyDenied)
	}

	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return fmt.Errorf("%w: invalid listen address %q: %v", ErrPolicyDenied, listenAddr, err)
	}
	if host == "" {
		return fmt.Errorf("%w: unspecified wildcard bind %q is forbidden", ErrPolicyDenied, listenAddr)
	}
	if strings.TrimSpace(authToken) == "" {
		return fmt.Errorf("%w: non-empty --auth-token is required for all bind addresses (loopback and Tailscale are not substitutes for application authentication)", ErrPolicyDenied)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}

	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: listen host %q must be localhost, loopback, or Tailscale IP (100.64.0.0/10)", ErrPolicyDenied, host)
	}
	if addr.IsUnspecified() {
		return fmt.Errorf("%w: unspecified address %q cannot be bound", ErrPolicyDenied, host)
	}
	if addr.IsLoopback() {
		return nil
	}
	if tailscalePrefix.Contains(addr) {
		return nil
	}
	return fmt.Errorf("%w: refusing non-loopback non-Tailscale bind address %s", ErrPolicyDenied, host)
}

// ValidateProviderAccounts enforces Section 4 separation of accounts and prohibits quota circumvention.
func ValidateProviderAccounts(configs []domain.ProviderConfig) error {
	for _, cfg := range configs {
		if cfg.AutoAccountRotation {
			return fmt.Errorf("%w: provider %q enables auto_account_rotation, which violates quota/ToS policy", ErrPolicyDenied, cfg.ID)
		}
		if len(cfg.BackupAccounts) > 0 {
			return fmt.Errorf("%w: provider %q configures backup_accounts for rotation, which is prohibited", ErrPolicyDenied, cfg.ID)
		}
		if cfg.ConcurrencyLimit < 0 {
			return fmt.Errorf("%w: provider %q has negative concurrency limit", ErrPolicyDenied, cfg.ID)
		}
	}
	return nil
}

// AuthorizeTaskExecution enforces node role boundaries, scope manifests, and path containment.
func AuthorizeTaskExecution(project domain.Project, task domain.Task, node domain.NodeInfo) error {
	if node.Role == domain.NodeRoleClientOnly {
		return fmt.Errorf("%w: node %q has role client_only and cannot execute worker tasks", ErrPolicyDenied, node.Name)
	}
	if project.RepoPath == "" || !filepath.IsAbs(project.RepoPath) {
		return fmt.Errorf("%w: project repo_path %q must be an absolute path", ErrPolicyDenied, project.RepoPath)
	}
	cleanRepo := filepath.Clean(project.RepoPath)
	if cleanRepo == "/" {
		return fmt.Errorf("%w: project repo_path cannot be filesystem root", ErrPolicyDenied)
	}
	if task.WorkspacePath != "" {
		cleanWS := filepath.Clean(task.WorkspacePath)
		if !filepath.IsAbs(cleanWS) || strings.Contains(task.WorkspacePath, "..") {
			return fmt.Errorf("%w: invalid workspace path %q", ErrPolicyDenied, task.WorkspacePath)
		}
	}

	if task.ToolCategory == "security_research" {
		if node.Role == domain.NodeRoleEphemeralColab {
			return fmt.Errorf("%w: offensive or security research workloads are prohibited on Google Colab", ErrPolicyDenied)
		}
		if !project.SecurityLabScope || strings.TrimSpace(project.ScopeManifestPath) == "" {
			return fmt.Errorf("%w: security_research task requires project security_lab_scope=true and scope_manifest_path", ErrPolicyDenied)
		}
	}

	if task.ToolCategory == "external_publish" && !task.RequireApproval && !project.RequireApproval {
		return fmt.Errorf("%w: external_publish task requires explicit human approval gate", ErrPolicyDenied)
	}

	if task.BudgetSeconds <= 0 {
		return fmt.Errorf("%w: task budget_seconds must be positive", ErrPolicyDenied)
	}
	return nil
}

// EvaluateCompletionGate ensures Supervisor advice never bypasses verification or mandatory human gates.
func EvaluateCompletionGate(project domain.Project, task domain.Task, evidence []domain.EvidenceRecord, supervisorRec string) (GateDecision, error) {
	verifyCmd := strings.TrimSpace(task.VerifyCommand)
	if verifyCmd == "" {
		verifyCmd = strings.TrimSpace(project.VerifyCommand)
	}

	if verifyCmd != "" {
		hasVerifiedPass := false
		for _, ev := range evidence {
			if ev.Verified && ev.ExitCode == 0 {
				hasVerifiedPass = true
				break
			}
		}
		if !hasVerifiedPass {
			return GateDecision{
				AllowComplete: false,
				RequestRework: true,
				Reason:        "verification command configured but no passing evidence recorded",
			}, fmt.Errorf("%w: missing passing verification evidence", ErrPolicyDenied)
		}
	}

	rec := strings.ToLower(strings.TrimSpace(supervisorRec))
	if rec == "escalate" {
		return GateDecision{
			AllowComplete: false,
			Escalate:      true,
			Reason:        "supervisor recommended escalation",
		}, nil
	}
	if rec == "rework" {
		return GateDecision{
			AllowComplete: false,
			RequestRework: true,
			Reason:        "supervisor requested rework",
		}, nil
	}

	needsHuman := task.RequireApproval || project.RequireApproval || task.ToolCategory == "external_publish" || task.ToolCategory == "security_research"
	if needsHuman {
		return GateDecision{
			AllowComplete:   false,
			RequireApproval: true,
			Reason:          "mandatory human approval gate required before completion",
		}, nil
	}

	return GateDecision{
		AllowComplete:   true,
		RequireApproval: false,
		Reason:          "verification passed and no mandatory human gate applies",
	}, nil
}
