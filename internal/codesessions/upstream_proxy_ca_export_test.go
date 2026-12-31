package codesessions

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"path/filepath"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

func TestUpstreamProxyMITMCACertificatePEMRejectsMissingKey(t *testing.T) {
	t.Parallel()
	cfg := config.Config{CodeSession: config.CodeSessionConfig{
		UpstreamProxyMITMEnabled: true,
		UpstreamProxyCAKeyFile:   filepath.Join(t.TempDir(), "missing.pem"),
	}}
	if certificatePEM, err := UpstreamProxyMITMCACertificatePEM(cfg); err == nil || certificatePEM != nil {
		t.Fatalf("UpstreamProxyMITMCACertificatePEM() = %q, %v; want error", certificatePEM, err)
	}
}

func TestUpstreamProxyMITMCACertificatePEMIsEmptyWithoutMITM(t *testing.T) {
	t.Parallel()
	cfg := config.Config{CodeSession: config.CodeSessionConfig{UpstreamProxyCAKeyFile: filepath.Join(t.TempDir(), "missing.pem")}}
	certificatePEM, err := UpstreamProxyMITMCACertificatePEM(cfg)
	if err != nil || certificatePEM != nil {
		t.Fatalf("UpstreamProxyMITMCACertificatePEM() = %q, %v; want nil, nil", certificatePEM, err)
	}
}

func TestUpstreamProxyMITMCACertificatePEMMatchesHandlerRoot(t *testing.T) {
	t.Parallel()
	cfg := writeTestUpstreamProxyCA(t, "export").config()
	certificatePEM, err := UpstreamProxyMITMCACertificatePEM(cfg)
	if err != nil {
		t.Fatalf("UpstreamProxyMITMCACertificatePEM() error = %v", err)
	}
	if bytes.Contains(certificatePEM, []byte("PRIVATE KEY")) {
		t.Fatal("exported CA PEM contains private key material")
	}
	block, rest := pem.Decode(certificatePEM)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		t.Fatalf("exported CA PEM is not a single certificate: %q", certificatePEM)
	}
	exported, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse exported CA: %v", err)
	}
	handlerAuthority, err := loadOrGenerateUpstreamProxyCA(cfg)
	if err != nil {
		t.Fatalf("load handler CA: %v", err)
	}
	handlerRoot := handlerAuthority.certificate
	if !exported.IsCA ||
		!bytes.Equal(exported.RawSubject, handlerRoot.RawSubject) ||
		!bytes.Equal(exported.SubjectKeyId, handlerRoot.SubjectKeyId) ||
		!bytes.Equal(exported.RawSubjectPublicKeyInfo, handlerRoot.RawSubjectPublicKeyInfo) {
		t.Fatal("exported CA is not equivalent to the handler root")
	}
	leaf, err := handlerAuthority.certificateForHost("deb.example.test", handlerRoot.NotBefore.Add(10*time.Minute))
	if err != nil {
		t.Fatalf("issue handler leaf: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(exported)
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "deb.example.test", CurrentTime: handlerRoot.NotBefore.Add(10 * time.Minute)}); err != nil {
		t.Fatalf("handler leaf does not chain to exported CA: %v", err)
	}
}
