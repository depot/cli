package buildkitregistryproxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func TestReadImageEnv(t *testing.T) {
	t.Setenv("CONFIG", base64.StdEncoding.EncodeToString([]byte("from env")))
	if got, err := readImageEnv("CONFIG"); err != nil || string(got) != "from env" {
		t.Errorf("readImageEnv() = %q, %v", got, err)
	}

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("from file"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	if got, err := readImageEnv("CONFIG"); err != nil || string(got) != "from file" {
		t.Errorf("readImageEnv() = %q, %v", got, err)
	}
}

func TestNewContentClientRetriesAFailedConnection(t *testing.T) {
	certPEM, keyPEM := testCertificate(t)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{pair}})))
	defer srv.Stop()
	go func() {
		// Drop the first connection before the TLS handshake.
		if conn, err := ln.Accept(); err == nil {
			_ = conn.Close()
		}
		_ = srv.Serve(ln)
	}()

	if _, err := NewContentClient(context.Background(), certPEM, certPEM, keyPEM, "builder", "tcp://"+ln.Addr().String()); err != nil {
		t.Fatalf("NewContentClient() error = %v", err)
	}
}

func testCertificate(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		DNSNames:              []string{"builder"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}
