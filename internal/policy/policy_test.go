package policy

import (
	"errors"
	"testing"

	"github.com/Sskadii1/haise/internal/domain"
)

func TestValidateServerBind(t *testing.T) {
	if err := ValidateServerBind("127.0.0.1:8372", "loopback-secret", "control_plane"); err != nil {
		t.Fatalf("expected loopback bind with token allowed, got: %v", err)
	}
	if err := ValidateServerBind("127.0.0.1:8372", "", "control_plane"); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected loopback bind without token denied, got: %v", err)
	}
	if err := ValidateServerBind("100.92.14.5:8372", "secret-token", "control_plane"); err != nil {
		t.Fatalf("expected Tailscale bind with token allowed, got: %v", err)
	}
	if err := ValidateServerBind("100.92.14.5:8372", "", "control_plane"); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected Tailscale bind without token denied, got: %v", err)
	}
	if err := ValidateServerBind("0.0.0.0:8372", "secret", "control_plane"); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected 0.0.0.0 bind denied, got: %v", err)
	}
	if err := ValidateServerBind("192.168.1.50:8372", "secret", "control_plane"); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected non-Tailscale LAN bind denied, got: %v", err)
	}
	if err := ValidateServerBind("127.0.0.1:8372", "", "client_only"); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected client_only persistent server denied, got: %v", err)
	}
	if err := ValidateServerBind("127.0.0.1:8372", "", "ephemeral_colab"); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected ephemeral_colab persistent server denied, got: %v", err)
	}
}

func TestValidateProviderAccountsBlocksRotation(t *testing.T) {
	okCfg := []domain.ProviderConfig{
		{ID: "codex-main", Type: "cli-codex", AccountID: "acct-1", ConcurrencyLimit: 1},
	}
	if err := ValidateProviderAccounts(okCfg); err != nil {
		t.Fatalf("expected valid config, got: %v", err)
	}

	rotCfg := []domain.ProviderConfig{
		{ID: "codex-rot", Type: "cli-codex", AccountID: "acct-1", AutoAccountRotation: true},
	}
	if err := ValidateProviderAccounts(rotCfg); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected auto_account_rotation denied, got: %v", err)
	}

	backupCfg := []domain.ProviderConfig{
		{ID: "codex-bkp", Type: "cli-codex", AccountID: "acct-1", BackupAccounts: []string{"acct-2"}},
	}
	if err := ValidateProviderAccounts(backupCfg); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected backup_accounts rotation denied, got: %v", err)
	}
}

func TestAuthorizeTaskExecution(t *testing.T) {
	proj := domain.Project{ID: "p1", RepoPath: "/tmp/repo"}
	task := domain.Task{ID: "t1", ProjectID: "p1", BudgetSeconds: 60}
	worker := domain.NodeInfo{ID: "n1", Name: "desktop", Role: domain.NodeRoleWorker}
	client := domain.NodeInfo{ID: "n2", Name: "thinkbook", Role: domain.NodeRoleClientOnly}
	colab := domain.NodeInfo{ID: "n3", Name: "colab", Role: domain.NodeRoleEphemeralColab}

	if err := AuthorizeTaskExecution(proj, task, worker); err != nil {
		t.Fatalf("expected worker execution allowed, got: %v", err)
	}
	if err := AuthorizeTaskExecution(proj, task, client); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected client_only worker execution denied, got: %v", err)
	}

	secTask := domain.Task{ID: "t2", ProjectID: "p1", ToolCategory: "security_research", BudgetSeconds: 60}
	if err := AuthorizeTaskExecution(proj, secTask, worker); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected security_research without lab scope denied, got: %v", err)
	}
	if err := AuthorizeTaskExecution(domain.Project{ID: "p2", RepoPath: "/tmp/lab", SecurityLabScope: true, ScopeManifestPath: "/tmp/scope.yaml"}, secTask, colab); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected security_research on colab denied, got: %v", err)
	}
}

func TestEvaluateCompletionGateCannotOverrideMandatoryApproval(t *testing.T) {
	proj := domain.Project{ID: "p1", VerifyCommand: "go test ./...", RequireApproval: true}
	task := domain.Task{ID: "t1", ProjectID: "p1", RequireApproval: true}
	passing := []domain.EvidenceRecord{{TaskID: "t1", ExitCode: 0, Verified: true}}

	// Even when supervisor recommends "approve", mandatory human gate cannot be bypassed.
	decision, err := EvaluateCompletionGate(proj, task, passing, "approve")
	if err != nil {
		t.Fatalf("unexpected error with passing evidence: %v", err)
	}
	if decision.AllowComplete || !decision.RequireApproval {
		t.Fatalf("expected AllowComplete=false, RequireApproval=true; got %+v", decision)
	}

	// Missing passing evidence must deny completion even if supervisor says "approve".
	failing := []domain.EvidenceRecord{{TaskID: "t1", ExitCode: 1, Verified: false}}
	if _, err := EvaluateCompletionGate(proj, task, failing, "approve"); !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected ErrPolicyDenied when verification failed, got: %v", err)
	}
}
