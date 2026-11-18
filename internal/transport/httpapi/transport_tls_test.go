package httpapi

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTestCertificate(t *testing.T, dnsNames []string, notBefore, notAfter time.Time) (string, string, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "hub.test"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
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

func TestValidateTransportConfig(t *testing.T) {
	now := time.Now()
	cert, key, _ := writeTestCertificate(t, []string{"hub.example.test"}, now.Add(-time.Hour), now.Add(time.Hour))
	expiredCert, expiredKey, _ := writeTestCertificate(t, []string{"hub.example.test"}, now.Add(-2*time.Hour), now.Add(-time.Hour))
	wrongCert, wrongKey, _ := writeTestCertificate(t, []string{"other.example.test"}, now.Add(-time.Hour), now.Add(time.Hour))

	for _, test := range []struct {
		name    string
		host    string
		cert    string
		key     string
		trust   bool
		origins []string
		wantOK  bool
	}{
		{"loopback default", "127.0.0.1", "", "", false, nil, true},
		{"loopback external needs trust", "127.0.0.1", "", "", false, []string{"https://hub.example.test"}, false},
		{"loopback trusted proxy", "127.0.0.1", "", "", true, []string{"https://hub.example.test"}, true},
		{"nonloopback needs TLS", "0.0.0.0", "", "", false, []string{"https://hub.example.test"}, false},
		{"nonloopback native TLS", "0.0.0.0", cert, key, false, []string{"https://hub.example.test"}, true},
		{"nonloopback TLS needs origin", "0.0.0.0", cert, key, false, nil, false},
		{"native TLS rejects HTTP origin", "0.0.0.0", cert, key, false, []string{"http://hub.example.test"}, false},
		{"public bind rejects loopback origin", "0.0.0.0", cert, key, false, []string{"https://127.0.0.1"}, false},
		{"native TLS cannot trust proxy", "0.0.0.0", cert, key, true, []string{"https://hub.example.test"}, false},
		{"proxy trust cannot bind public", "0.0.0.0", "", "", true, []string{"https://hub.example.test"}, false},
		{"expired cert", "0.0.0.0", expiredCert, expiredKey, false, []string{"https://hub.example.test"}, false},
		{"hostname mismatch", "0.0.0.0", wrongCert, wrongKey, false, []string{"https://hub.example.test"}, false},
		{"cert without key", "0.0.0.0", cert, "", false, []string{"https://hub.example.test"}, false},
		{"loopback TLS", "127.0.0.1", cert, key, false, nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateTransportConfig(test.host, test.cert, test.key, test.trust, test.origins)
			if (err == nil) != test.wantOK {
				t.Fatalf("err = %v, wantOK=%v", err, test.wantOK)
			}
		})
	}
}
