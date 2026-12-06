package transport

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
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

func TestGeneratePKIRefusesSilentOverwriteAndDeduplicatesSANs(t *testing.T) {
	pkiDir := t.TempDir()
	pki, err := GeneratePKI(PKIOptions{
		Dir:      pkiDir,
		Hosts:    []string{"127.0.0.1", "localhost", "LOCALHOST", "127.0.0.1", "legion.tail.ts.net"},
		ValidFor: 7 * 24 * time.Hour,
		Force:    false,
	})
	if err != nil {
		t.Fatalf("initial GeneratePKI failed: %v", err)
	}

	caRaw, err := os.ReadFile(pki.CACertPath)
	if err != nil {
		t.Fatal(err)
	}
	caBlock, _ := pem.Decode(caRaw)
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !caCert.IsCA || !caCert.BasicConstraintsValid || !caCert.MaxPathLenZero || len(caCert.SubjectKeyId) == 0 {
		t.Fatalf("CA cert missing RFC 5280 constraints: IsCA=%v Basic=%v MaxPathZero=%v SKI=%d",
			caCert.IsCA, caCert.BasicConstraintsValid, caCert.MaxPathLenZero, len(caCert.SubjectKeyId))
	}

	srvRaw, err := os.ReadFile(pki.ServerCertPath)
	if err != nil {
		t.Fatal(err)
	}
	srvBlock, _ := pem.Decode(srvRaw)
	srvCert, err := x509.ParseCertificate(srvBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if srvCert.IsCA || !srvCert.BasicConstraintsValid {
		t.Fatalf("leaf cert must have BasicConstraintsValid=true and IsCA=false")
	}
	if !bytes.Equal(srvCert.AuthorityKeyId, caCert.SubjectKeyId) {
		t.Fatalf("leaf AKI must match CA SKI")
	}
	if len(srvCert.IPAddresses) != 2 {
		t.Fatalf("expected deduplicated [127.0.0.1, ::1], got %v", srvCert.IPAddresses)
	}
	if len(srvCert.DNSNames) != 2 {
		t.Fatalf("expected deduplicated [localhost, legion.tail.ts.net], got %v", srvCert.DNSNames)
	}

	// Second call with Force=false MUST fail without modifying existing private keys or certs.
	origKey, err := os.ReadFile(pki.ServerKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = GeneratePKI(PKIOptions{
		Dir:   pkiDir,
		Hosts: []string{"127.0.0.1"},
		Force: false,
	})
	if !errors.Is(err, ErrPKIAlreadyExists) {
		t.Fatalf("expected ErrPKIAlreadyExists on silent overwrite attempt, got %v", err)
	}
	afterKey, err := os.ReadFile(pki.ServerKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(origKey, afterKey) {
		t.Fatalf("existing server key was unexpectedly modified")
	}

	// Explicit Force=true succeeds and rotates key.
	if _, err := GeneratePKI(PKIOptions{Dir: pkiDir, Hosts: []string{"127.0.0.1"}, Force: true}); err != nil {
		t.Fatalf("explicit Force=true regeneration failed: %v", err)
	}
}
