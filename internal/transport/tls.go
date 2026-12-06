package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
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
	"strings"
	"time"
)

// ErrPKIAlreadyExists is returned when PKI generation would overwrite an existing key or certificate without Force.
var ErrPKIAlreadyExists = errors.New("pki files already exist (use --force to regenerate explicitly)")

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

// TestPKIPaths records certificate/key files emitted by GeneratePKI / GenerateTestPKI for local TLS/mTLS tests and deployments.
type TestPKIPaths struct {
	CACertPath     string            `json:"ca_cert"`
	CAKeyPath      string            `json:"ca_key"`
	ServerCertPath string            `json:"server_cert"`
	ServerKeyPath  string            `json:"server_key"`
	ClientCerts    map[string]string `json:"client_certs"`
	ClientKeys     map[string]string `json:"client_keys"`
	NotBefore      time.Time         `json:"not_before,omitempty"`
	NotAfter       time.Time         `json:"not_after,omitempty"`
	SANIPs         []string          `json:"san_ips,omitempty"`
	SANDNS         []string          `json:"san_dns,omitempty"`
}

// PKIOptions controls local development PKI generation.
type PKIOptions struct {
	Dir         string
	Hosts       []string
	ClientNames []string
	ValidFor    time.Duration // Defaults to 24h if <= 0; bounded to [1h, 365*24h].
	Force       bool          // When false, refuses to overwrite existing CA/server/client files.
}

// GenerateTestPKI generates an ephemeral 24-hour ECDSA P-256 CA, server cert, and optional client mTLS certs inside dir.
func GenerateTestPKI(dir string, hosts []string, clientNames []string) (*TestPKIPaths, error) {
	return GeneratePKI(PKIOptions{
		Dir:         dir,
		Hosts:       hosts,
		ClientNames: clientNames,
		ValidFor:    24 * time.Hour,
		Force:       true,
	})
}

// GeneratePKI generates an RFC 5280 compliant ECDSA P-256 CA, SAN-deduplicated server cert, and optional client mTLS certs.
// When opts.Force is false, existing certificate or private key files are never silently overwritten.
func GeneratePKI(opts PKIOptions) (*TestPKIPaths, error) {
	if strings.TrimSpace(opts.Dir) == "" {
		return nil, errors.New("pki output directory is required")
	}
	validFor := opts.ValidFor
	if validFor <= 0 {
		validFor = 24 * time.Hour
	}
	if validFor < time.Hour || validFor > 365*24*time.Hour {
		return nil, fmt.Errorf("pki validity duration %s out of allowed range [1h, 8760h]", validFor)
	}

	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, err
	}

	caCertPath := filepath.Join(opts.Dir, "ca.crt")
	caKeyPath := filepath.Join(opts.Dir, "ca.key")
	srvCertPath := filepath.Join(opts.Dir, "server.crt")
	srvKeyPath := filepath.Join(opts.Dir, "server.key")

	if !opts.Force {
		checkPaths := []string{caCertPath, caKeyPath, srvCertPath, srvKeyPath}
		for _, name := range opts.ClientNames {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			checkPaths = append(checkPaths, filepath.Join(opts.Dir, name+".crt"), filepath.Join(opts.Dir, name+".key"))
		}
		var existing []string
		for _, p := range checkPaths {
			if _, err := os.Stat(p); err == nil {
				existing = append(existing, filepath.Base(p))
			}
		}
		if len(existing) > 0 {
			return nil, fmt.Errorf("%w: %s", ErrPKIAlreadyExists, strings.Join(existing, ", "))
		}
	}

	now := time.Now().UTC().Add(-1 * time.Minute)
	validUntil := now.Add(validFor)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caSKI := computeSubjectKeyID(&caKey.PublicKey)
	serialCA, err := randomSerial()
	if err != nil {
		return nil, err
	}
	caTpl := &x509.Certificate{
		SerialNumber:          serialCA,
		Subject:               pkix.Name{CommonName: "HAISE Local Cluster CA", Organization: []string{"HAISE"}},
		NotBefore:             now,
		NotAfter:              validUntil,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		SubjectKeyId:          caSKI,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}
	if err := writeCertAndKey(caCertPath, caKeyPath, caDER, caKey); err != nil {
		return nil, err
	}

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serialSrv, err := randomSerial()
	if err != nil {
		return nil, err
	}
	sanIPs, sanIPStrings, sanDNS := normalizeSANs(opts.Hosts)
	srvTpl := &x509.Certificate{
		SerialNumber:          serialSrv,
		Subject:               pkix.Name{CommonName: "haise-control-plane", Organization: []string{"HAISE"}},
		NotBefore:             now,
		NotAfter:              validUntil,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		SubjectKeyId:          computeSubjectKeyID(&srvKey.PublicKey),
		AuthorityKeyId:        caSKI,
		IPAddresses:           sanIPs,
		DNSNames:              sanDNS,
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	if err := writeCertAndKey(srvCertPath, srvKeyPath, srvDER, srvKey); err != nil {
		return nil, err
	}

	paths := &TestPKIPaths{
		CACertPath:     caCertPath,
		CAKeyPath:      caKeyPath,
		ServerCertPath: srvCertPath,
		ServerKeyPath:  srvKeyPath,
		ClientCerts:    make(map[string]string, len(opts.ClientNames)),
		ClientKeys:     make(map[string]string, len(opts.ClientNames)),
		NotBefore:      now,
		NotAfter:       validUntil,
		SANIPs:         sanIPStrings,
		SANDNS:         sanDNS,
	}
	for _, rawName := range opts.ClientNames {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		ck, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		serialCli, err := randomSerial()
		if err != nil {
			return nil, err
		}
		cliTpl := &x509.Certificate{
			SerialNumber:          serialCli,
			Subject:               pkix.Name{CommonName: name, Organization: []string{"HAISE"}},
			NotBefore:             now,
			NotAfter:              validUntil,
			KeyUsage:              x509.KeyUsageDigitalSignature,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			BasicConstraintsValid: true,
			IsCA:                  false,
			SubjectKeyId:          computeSubjectKeyID(&ck.PublicKey),
			AuthorityKeyId:        caSKI,
			DNSNames:              []string{name},
		}
		cliDER, err := x509.CreateCertificate(rand.Reader, cliTpl, caCert, &ck.PublicKey, caKey)
		if err != nil {
			return nil, err
		}
		cp := filepath.Join(opts.Dir, name+".crt")
		kp := filepath.Join(opts.Dir, name+".key")
		if err := writeCertAndKey(cp, kp, cliDER, ck); err != nil {
			return nil, err
		}
		paths.ClientCerts[name] = cp
		paths.ClientKeys[name] = kp
	}
	return paths, nil
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 127)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, err
	}
	if n.Sign() <= 0 {
		n = big.NewInt(1)
	}
	return n, nil
}

func computeSubjectKeyID(pub *ecdsa.PublicKey) []byte {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(der)
	return sum[:20]
}

func normalizeSANs(hosts []string) ([]net.IP, []string, []string) {
	seenIP := make(map[string]struct{})
	seenDNS := make(map[string]struct{})
	var ips []net.IP
	var ipStrings []string
	var dns []string

	addIP := func(ip net.IP) {
		if ip == nil {
			return
		}
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		key := ip.String()
		if _, ok := seenIP[key]; ok {
			return
		}
		seenIP[key] = struct{}{}
		ips = append(ips, ip)
		ipStrings = append(ipStrings, key)
	}
	addDNS := func(h string) {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			return
		}
		if _, ok := seenDNS[h]; ok {
			return
		}
		seenDNS[h] = struct{}{}
		dns = append(dns, h)
	}

	addIP(net.ParseIP("127.0.0.1"))
	addIP(net.ParseIP("::1"))
	addDNS("localhost")
	for _, raw := range hosts {
		h := strings.TrimSpace(raw)
		if h == "" {
			continue
		}
		if ip := net.ParseIP(h); ip != nil {
			addIP(ip)
		} else {
			addDNS(h)
		}
	}
	return ips, ipStrings, dns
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
