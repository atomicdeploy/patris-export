package server

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"os"
	"path/filepath"
	"time"
)

const coordinatorCredentialLimit = 64 << 10

func loadCoordinatorClientIdentity(path string) (tls.Certificate, error) {
	var empty tls.Certificate
	if !filepath.IsAbs(path) {
		return empty, errCoordinatorProducer
	}
	f, err := os.Open(path)
	if err != nil {
		return empty, errCoordinatorProducer
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() < 1 || stat.Size() > coordinatorCredentialLimit {
		return empty, errCoordinatorProducer
	}
	encrypted, err := io.ReadAll(io.LimitReader(f, coordinatorCredentialLimit+1))
	if err != nil || len(encrypted) < 1 || len(encrypted) > coordinatorCredentialLimit {
		return empty, errCoordinatorProducer
	}
	pem, err := unsealCoordinatorClientIdentity(encrypted)
	if err != nil {
		return empty, errCoordinatorProducer
	}
	defer clear(pem)
	return parseCoordinatorClientIdentity(pem, time.Now())
}

func parseCoordinatorClientIdentity(pem []byte, now time.Time) (tls.Certificate, error) {
	var empty tls.Certificate
	cert, err := tls.X509KeyPair(pem, pem)
	if err != nil || len(cert.Certificate) == 0 {
		return empty, errCoordinatorProducer
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil || leaf.IsCA || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) || leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return empty, errCoordinatorProducer
	}
	for _, usage := range leaf.ExtKeyUsage {
		if usage == x509.ExtKeyUsageClientAuth {
			cert.Leaf = leaf
			return cert, nil
		}
	}
	return empty, errCoordinatorProducer
}
