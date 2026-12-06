package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

// BuildServerTLSConfig loads TLS 1.3 server credentials with optional mutual-TLS client CA verification.
func BuildServerTLSConfig(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	if certFile == "" || keyFile == "" {
		return nil, errors.New("tls certFile and keyFile are required")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load server TLS keypair: %w", err)
	}
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}
	if clientCAFile != "" {
		caPEM, err := os.ReadFile(clientCAFile)
		if err != nil {
			return nil, fmt.Errorf("read client CA %s: %w", clientCAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("no valid CA certificates in %s", clientCAFile)
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return cfg, nil
}

// BuildClientTLSConfig builds a strict TLS 1.3 client config that always verifies server identity (never InsecureSkipVerify).
func BuildClientTLSConfig(caFile, clientCertFile, clientKeyFile, serverName string) (*tls.Config, error) {
	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: false, // Mandatory invariant: never disable certificate verification
		ServerName:         serverName,
	}
	if caFile != "" {
		caPEM, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read CA certificate %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("no valid CA certificates in %s", caFile)
		}
		cfg.RootCAs = pool
	}
	if clientCertFile != "" || clientKeyFile != "" {
		if clientCertFile == "" || clientKeyFile == "" {
			return nil, errors.New("both clientCertFile and clientKeyFile are required for mTLS")
		}
		cert, err := tls.LoadX509KeyPair(clientCertFile, clientKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client mTLS keypair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// TestPKIPaths records certificate/key files emitted by GenerateTestPKI for local TLS/mTLS tests and E2E scripts.
type TestPKIPaths struct {
	CACertPath     string            `json:"ca_cert"`
	CAKeyPath      string            `json:"ca_key"`
	ServerCertPath string            `json:"server_cert"`
	ServerKeyPath  string            `json:"server_key"`
	ClientCerts    map[string]string `json:"client_certs"`
	ClientKeys     map[string]string `json:"client_keys"`
}

// GenerateTestPKI generates an ephemeral ECDSA P-256 CA, server cert, and optional client mTLS certs inside dir.
func GenerateTestPKI(dir string, hosts []string, clientNames []string) (*TestPKIPaths, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	now := time.Now().UTC().Add(-1 * time.Minute)
	validUntil := now.Add(24 * time.Hour)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serialCA, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	caTpl := &x509.Certificate{
		SerialNumber:          serialCA,
		Subject:               pkix.Name{CommonName: "HAISE Test Cluster CA"},
		NotBefore:             now,
		NotAfter:              validUntil,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}

	caCertPath := filepath.Join(dir, "ca.crt")
	caKeyPath := filepath.Join(dir, "ca.key")
	if err := writeCertAndKey(caCertPath, caKeyPath, caDER, caKey); err != nil {
		return nil, err
	}

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serialSrv, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	srvTpl := &x509.Certificate{
		SerialNumber: serialSrv,
		Subject:      pkix.Name{CommonName: "haise-control-plane"},
		NotBefore:    now,
		NotAfter:     validUntil,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		DNSNames:     []string{"localhost"},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			srvTpl.IPAddresses = append(srvTpl.IPAddresses, ip)
		} else if h != "" && h != "localhost" {
			srvTpl.DNSNames = append(srvTpl.DNSNames, h)
		}
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	srvCertPath := filepath.Join(dir, "server.crt")
	srvKeyPath := filepath.Join(dir, "server.key")
	if err := writeCertAndKey(srvCertPath, srvKeyPath, srvDER, srvKey); err != nil {
		return nil, err
	}

	paths := &TestPKIPaths{
		CACertPath:     caCertPath,
		CAKeyPath:      caKeyPath,
		ServerCertPath: srvCertPath,
		ServerKeyPath:  srvKeyPath,
		ClientCerts:    make(map[string]string, len(clientNames)),
		ClientKeys:     make(map[string]string, len(clientNames)),
	}
	for _, name := range clientNames {
		if name == "" {
			continue
		}
		ck, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		serialCli, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
		cliTpl := &x509.Certificate{
			SerialNumber: serialCli,
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    now,
			NotAfter:     validUntil,
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			DNSNames:     []string{name},
		}
		cliDER, err := x509.CreateCertificate(rand.Reader, cliTpl, caCert, &ck.PublicKey, caKey)
		if err != nil {
			return nil, err
		}
		cp := filepath.Join(dir, name+".crt")
		kp := filepath.Join(dir, name+".key")
		if err := writeCertAndKey(cp, kp, cliDER, ck); err != nil {
			return nil, err
		}
		paths.ClientCerts[name] = cp
		paths.ClientKeys[name] = kp
	}
	return paths, nil
}

func writeCertAndKey(certPath, keyPath string, derBytes []byte, key *ecdsa.PrivateKey) error {
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return os.WriteFile(keyPath, keyPEM, 0o600)
}
