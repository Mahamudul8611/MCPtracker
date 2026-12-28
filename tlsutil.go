package main

// G1 (token bootstrap) and G3 (TLS) live here, plus the client-side TLS
// settings the stdio bridge uses to authenticate the server (ECMA-434 7.1.2).

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// dataDir is the folder that holds the database; generated secrets go next to it.
func dataDir(cfg Config) string {
	d := filepath.Dir(cfg.DBPath)
	if d == "" {
		return "."
	}
	return d
}

func isLoopbackHost(h string) bool {
	h = strings.Trim(strings.TrimSpace(h), "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// minTokenLength is the shortest operator token accepted. Generated ones have 48
// characters.
const minTokenLength = 16

// ensureToken implements G1. The server always has a token, also when only
// this computer can reach it: MCPTRACKER_TOKEN if set, otherwise one generated
// once and kept in mcptracker.token next to the database (mode 0600). Only
// MCPTRACKER_INSECURE_NO_AUTH=1 runs without one.
func ensureToken(cfg *Config) error {
	if cfg.Token != "" {
		if n := len(cfg.Token); n < minTokenLength {
			return fmt.Errorf("MCPTRACKER_TOKEN is too short to be safe (%d characters, at least %d are needed). Set a longer one, for example from `openssl rand -hex 24`, or remove it and one is generated for you", n, minTokenLength)
		}
		cfg.TokenSource = "env"
		return nil
	}
	if cfg.InsecureNoAuth {
		cfg.TokenSource = "none (MCPTRACKER_INSECURE_NO_AUTH)"
		return nil
	}
	path := filepath.Join(dataDir(*cfg), "mcptracker.token")
	if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
		cfg.Token = strings.TrimSpace(string(b))
		if n := len(cfg.Token); n < minTokenLength {
			return fmt.Errorf("the token in %s is too short to be safe (%d characters, at least %d are needed). Delete that file and a new one is generated", path, n, minTokenLength)
		}
		cfg.TokenSource = "file " + path
		return nil
	}
	tok, err := randomHex(24)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return fmt.Errorf("no MCPTRACKER_TOKEN is set and the generated token could not be saved to %s: %w (set MCPTRACKER_TOKEN)", path, err)
	}
	cfg.Token = tok
	cfg.TokenSource = "generated " + path
	log.Printf("[mcptracker] No MCPTRACKER_TOKEN was set, so an access token was generated and saved to %s", path)
	log.Printf("[mcptracker] Open that file and paste its content into the dashboard when it asks for the access token.")
	return nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// setupTLS implements G3. It returns nil (plain HTTP) when no certificate is
// configured, which keeps old installs working; a warning is logged then.
func setupTLS(cfg *Config) (*tls.Config, error) {
	var cert tls.Certificate
	var err error
	switch {
	case cfg.TLSCertFile != "" || cfg.TLSKeyFile != "":
		if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
			return nil, errors.New("set both TLS_CERT_FILE and TLS_KEY_FILE")
		}
		cert, err = tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
	case cfg.TLSSelfSigned:
		cert, err = loadOrCreateSelfSigned(dataDir(*cfg), cfg.NodeName, cfg.TLSHostnames)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(cert.Certificate) == 0 {
		return nil, errors.New("certificate file holds no certificate")
	}
	cfg.TLSEnabled = true
	cfg.TLSLeaf, _ = x509.ParseCertificate(cert.Certificate[0])
	cfg.TLSFingerprint = certFingerprint(cert.Certificate[0])
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, nil
}

func certFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// loadOrCreateSelfSigned keeps mcptracker-tls.crt / .key next to the database
// so the fingerprint stays stable across restarts (clients can pin it).
func loadOrCreateSelfSigned(dir, node string, extra []string) (tls.Certificate, error) {
	certPath, keyPath := filepath.Join(dir, "mcptracker-tls.crt"), filepath.Join(dir, "mcptracker-tls.key")
	if c, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
		return c, nil
	}
	certPEM, keyPEM, err := generateSelfSigned(node, extra)
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return tls.Certificate{}, err
	}
	log.Printf("[mcptracker] Generated a self-signed TLS certificate: %s", certPath)
	return tls.X509KeyPair(certPEM, keyPEM)
}

func generateSelfSigned(node string, extra []string) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: firstNonEmpty(node, "mcptracker"), Organization: []string{"MCPTRACKER self-signed"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(5, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	names := append([]string{"localhost", "127.0.0.1", "::1"}, extra...)
	if node != "" {
		names = append(names, node)
	}
	if h, _ := os.Hostname(); h != "" {
		names = append(names, h)
	}
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), nil
}

// normalizeFingerprint accepts a SHA-256 fingerprint with or without colons or
// spaces, in either case.
func normalizeFingerprint(s string) (string, error) {
	fp := strings.ToLower(strings.NewReplacer(":", "", " ", "").Replace(strings.TrimSpace(s)))
	if b, err := hex.DecodeString(fp); err != nil || len(b) != sha256.Size {
		return "", errors.New("TLS fingerprint must be a SHA-256 hex string (64 hex characters)")
	}
	return fp, nil
}

// clientTLSConfig lets a client authenticate an MCPTRACKER server (ECMA-434
// 7.1.2): pin the server's certificate fingerprint, or trust a CA file.
// With neither, the system roots are used.
func clientTLSConfig(fingerprint, caFile string) (*tls.Config, error) {
	if strings.TrimSpace(fingerprint) != "" {
		fp, err := normalizeFingerprint(fingerprint)
		if err != nil {
			return nil, err
		}
		return &tls.Config{
			MinVersion: tls.VersionTLS12,
			// Chain checks are replaced by the pin below, which is stricter.
			InsecureSkipVerify: true,
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				if len(raw) == 0 {
					return &certPinError{}
				}
				if got := certFingerprint(raw[0]); got != fp {
					return &certPinError{Presented: got}
				}
				return nil
			},
		}, nil
	}
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("no certificates found in %s", caFile)
		}
		return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}, nil
	}
	return nil, nil
}
