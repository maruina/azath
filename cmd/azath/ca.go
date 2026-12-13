package main

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"

	"github.com/maruina/azath/internal/config"
)

// maxCABundleSize bounds the CA bundle read, matching the client config limit.
const maxCABundleSize = 64 << 10

// loadCAPool reads a PEM CA bundle and returns a certificate pool for pin-only
// TLS verification. The pool replaces, never extends, the system root pool.
func loadCAPool(path string) (*x509.CertPool, error) {
	data, err := readBounded(path, maxCABundleSize)
	if err != nil {
		return nil, fmt.Errorf("loading CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	found := false
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("loading CA bundle: parsing certificate: %w", err)
		}
		pool.AddCert(cert)
		found = true
	}
	if !found {
		return nil, fmt.Errorf("loading CA bundle: %w", errors.New("no certificates found"))
	}
	return pool, nil
}

// resolveCAPool returns nil when the config pins no CA bundle.
func resolveCAPool(cfg *config.ClientConfig) (*x509.CertPool, error) {
	if cfg.TLS == nil {
		return nil, nil
	}
	return loadCAPool(cfg.TLS.CAFile)
}

// checkInsecureDevTLS denies plaintext development mode when the config pins a CA.
func checkInsecureDevTLS(insecureDev bool, cfg *config.ClientConfig) error {
	if insecureDev && cfg.TLS != nil {
		return errors.New("--insecure-dev cannot be combined with tls.ca_file")
	}
	return nil
}
