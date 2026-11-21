package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/testsupport"
)

func writeHubTLSFixture(t *testing.T) (string, string, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"hub.example.test"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath, leaf
}

func TestHubServesNativeTLS(t *testing.T) {
	certPath, keyPath, leaf := writeHubTLSFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	proc := start(t, ctx, Config{
		Kind:    Hub,
		Port:    0,
		DataDir: t.TempDir(),
		Assets:  testAssets(),
		HubConfig: HubConfig{
			AdminPassword: hubPassword,
			ListenHost:    "127.0.0.1",
			TLSCert:       certPath,
			TLSKey:        keyPath,
		},
	})
	defer func() {
		cancel()
		proc.wait(t)
	}()

	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	response, err := client.Get("https://" + proc.info.Addr + "/api/auth/status")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
}

func TestHubServesPublicTLSWithConfiguredOrigin(t *testing.T) {
	certPath, keyPath, leaf := writeHubTLSFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	proc := start(t, ctx, Config{
		Kind:    Hub,
		Port:    0,
		DataDir: t.TempDir(),
		Assets:  testAssets(),
		HubConfig: HubConfig{
			AdminPassword: hubPassword,
			ListenHost:    "0.0.0.0",
			TLSCert:       certPath,
			TLSKey:        keyPath,
			PublicOrigins: []string{"https://hub.example.test"},
		},
	})
	defer func() {
		cancel()
		proc.wait(t)
	}()

	_, port, err := net.SplitHostPort(proc.info.Addr)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs:    pool,
		ServerName: "hub.example.test",
	}}}
	request, err := http.NewRequest(http.MethodGet, "https://127.0.0.1:"+port+"/api/auth/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = "hub.example.test"
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
}

func TestHubRejectsPublicListenWithoutTLSBeforeDatabase(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "must-not-exist")
	err := Run(context.Background(), Config{
		Kind:    Hub,
		Port:    0,
		DataDir: dir,
		Assets:  testAssets(),
		HubConfig: HubConfig{
			ListenHost: "0.0.0.0",
		},
	})
	if err == nil {
		t.Fatal("expected public HTTP listen to be rejected")
	}
	if _, statErr := os.Stat(testsupport.DatabasePath(dir)); !os.IsNotExist(statErr) {
		t.Fatalf("database was touched before transport validation: %v", statErr)
	}
}
