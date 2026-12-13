package main

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// generateTestCA returns a self-signed test CA certificate and its signer.
func generateTestCA(t *testing.T, commonName string) (*x509.Certificate, crypto.Signer) {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating CA key: %v", err)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatalf("creating CA certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parsing CA certificate: %v", err)
	}
	return cert, key
}

// generateTestLeaf returns a server certificate signed by the given CA.
func generateTestLeaf(t *testing.T, ca *x509.Certificate, caKey crypto.Signer, ips []net.IP) (*x509.Certificate, crypto.Signer, []byte) {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "azath-test-endpoint"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  ips,
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating leaf key: %v", err)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, key.Public(), caKey)
	if err != nil {
		t.Fatalf("creating leaf certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parsing leaf certificate: %v", err)
	}
	return leaf, key, der
}

// writeCABundle writes the certificates as a PEM bundle and returns its path.
func writeCABundle(t *testing.T, certs ...*x509.Certificate) string {
	t.Helper()
	var buf bytes.Buffer
	for _, cert := range certs {
		if err := pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}); err != nil {
			t.Fatalf("encoding certificate: %v", err)
		}
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("writing CA bundle: %v", err)
	}
	return path
}

func TestLoadCAPool_MultiCertificateBundle(t *testing.T) {
	t.Parallel()
	ca1, ca1Key := generateTestCA(t, "azath-lan-root")
	ca2, _ := generateTestCA(t, "azath-vps-root")
	leaf, _, _ := generateTestLeaf(t, ca1, ca1Key, nil)

	pool, err := loadCAPool(writeCABundle(t, ca1, ca2))
	if err != nil {
		t.Fatalf("loadCAPool failed: %v", err)
	}
	// A leaf signed by one of the bundle roots verifies against the pool.
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Errorf("leaf signed by bundled root failed verification: %v", err)
	}
}

func TestLoadCAPool_Rejects(t *testing.T) {
	t.Parallel()
	ca, _ := generateTestCA(t, "azath-root")
	var validPEM bytes.Buffer
	if err := pem.Encode(&validPEM, &pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name      string
		writeFile bool
		content   string
		wantErr   string
	}{
		{name: "nonexistent file", writeFile: false, wantErr: "cannot open input file"},
		{name: "empty file", writeFile: true, content: "", wantErr: "no certificates found"},
		{name: "non-PEM content", writeFile: true, content: "not a pem bundle\n", wantErr: "no certificates found"},
		{
			name:      "PEM without certificate blocks",
			writeFile: true,
			content:   "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg==\n-----END PRIVATE KEY-----\n",
			wantErr:   "no certificates found",
		},
		{
			name:      "oversized bundle",
			writeFile: true,
			content:   strings.Repeat(validPEM.String(), 700) + "\n",
			wantErr:   "input unreadable or exceeds size limit",
		},
	}

	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".pem")
			if tc.writeFile {
				if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
					t.Fatalf("writing test file: %v", err)
				}
			}
			_, err := loadCAPool(path)
			if err == nil {
				t.Fatal("expected loadCAPool to fail")
			}
			if !strings.HasPrefix(err.Error(), "loading CA bundle: ") {
				t.Fatalf("err = %q, want 'loading CA bundle:' prefix", err.Error())
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestLoadCAPool_MalformedCertificate(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ca.pem")
	broken := "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatalf("writing test file: %v", err)
	}
	_, err := loadCAPool(path)
	if err == nil {
		t.Fatal("expected loadCAPool to fail on malformed certificate")
	}
	if !strings.Contains(err.Error(), "loading CA bundle: parsing certificate") {
		t.Fatalf("err = %q, want parsing error", err.Error())
	}
}

func TestCheckInsecureDevTLS(t *testing.T) {
	t.Parallel()
	cfg := &clientConfig{TLS: &tlsClientConfig{CAFile: "/etc/azath/ca.pem"}}
	err := checkInsecureDevTLS(true, cfg)
	if err == nil {
		t.Fatal("expected error combining --insecure-dev with tls.ca_file")
	}
	if !strings.Contains(err.Error(), "--insecure-dev") || !strings.Contains(err.Error(), "tls.ca_file") {
		t.Errorf("err = %q, want it to name both --insecure-dev and tls.ca_file", err.Error())
	}
	if err := checkInsecureDevTLS(false, cfg); err != nil {
		t.Errorf("expected no error without --insecure-dev, got %v", err)
	}
	if err := checkInsecureDevTLS(true, &clientConfig{}); err != nil {
		t.Errorf("expected no error without tls section, got %v", err)
	}
}
