package transport

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTLS13AndMTLSValidationAndFailClosed(t *testing.T) {
	pkiDir := t.TempDir()
	pki, err := GenerateTestPKI(pkiDir, []string{"127.0.0.1", "localhost"}, []string{"worker-1", "rogue"})
	if err != nil {
		t.Fatalf("GenerateTestPKI: %v", err)
	}

	// Build strict mTLS server requiring client certificates signed by test CA.
	srvCfg, err := BuildServerTLSConfig(pki.ServerCertPath, pki.ServerKeyPath, pki.CACertPath)
	if err != nil {
		t.Fatalf("BuildServerTLSConfig: %v", err)
	}
	if srvCfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 minimum on server config, got %x", srvCfg.MinVersion)
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 {
			http.Error(w, "tls 1.3 required", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte("mtls-ok"))
	}))
	srv.TLS = srvCfg
	srv.StartTLS()
	defer srv.Close()

	// 1. Valid client CA + valid client mTLS cert succeeds.
	cliCfg, err := BuildClientTLSConfig(pki.CACertPath, pki.ClientCerts["worker-1"], pki.ClientKeys["worker-1"], "localhost")
	if err != nil {
		t.Fatalf("BuildClientTLSConfig: %v", err)
	}
	if cliCfg.InsecureSkipVerify {
		t.Fatalf("InsecureSkipVerify must NEVER be enabled")
	}
	if cliCfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 minimum on client config, got %x", cliCfg.MinVersion)
	}

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cliCfg}}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("valid mTLS request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "mtls-ok" {
		t.Fatalf("unexpected mTLS response: %d %q", resp.StatusCode, string(body))
	}

	// 2. Client without client certificate MUST be rejected by mTLS server.
	noCertCfg, err := BuildClientTLSConfig(pki.CACertPath, "", "", "localhost")
	if err != nil {
		t.Fatal(err)
	}
	noCertClient := &http.Client{Transport: &http.Transport{TLSClientConfig: noCertCfg}}
	if _, err := noCertClient.Get(srv.URL); err == nil {
		t.Fatalf("expected missing mTLS client cert to fail TLS handshake")
	}

	// 3. Client trusting wrong CA MUST reject server certificate.
	otherPKI, err := GenerateTestPKI(t.TempDir(), []string{"127.0.0.1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrongCACfg, err := BuildClientTLSConfig(otherPKI.CACertPath, pki.ClientCerts["worker-1"], pki.ClientKeys["worker-1"], "localhost")
	if err != nil {
		t.Fatal(err)
	}
	wrongCAClient := &http.Client{Transport: &http.Transport{TLSClientConfig: wrongCACfg}}
	if _, err := wrongCAClient.Get(srv.URL); err == nil {
		t.Fatalf("expected untrusted server CA to fail TLS verification")
	}
}
