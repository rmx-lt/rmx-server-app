package mower

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
)

// writeCert puts a new self-signed pair into dir/name, as the infra stack does.
func writeCert(t *testing.T, dir, name string, until time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name + ".direct.rmx.lt"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: until,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	// The older format of an EC key, which some ACME clients write.
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, name+"/fullchain.pem", "a comment\n"+string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	write(t, dir, name+"/privkey.pem", string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})))
}

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func getCert(s *Service, path string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/devices/{name}/direct-cert", s.handleDirectCert)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/devices/"+path, nil))
	return w
}

func TestDirectCert(t *testing.T) {
	top := t.TempDir()
	dir := filepath.Join(top, "certs")
	s := New(nil, nil)
	status := func(path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := getCert(s, path)
		if w.Code != want {
			t.Fatalf("%s: status %d, want %d (%s)", path, w.Code, want, w.Body)
		}
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s: Cache-Control %q", path, got)
		}
		return w
	}

	status("mower-01/direct-cert", 404) // DIRECT_CERT_DIR is not set
	s.SetDirectCertDir(dir)
	status("mower-01/direct-cert", 404) // not there yet

	until := time.Now().Add(60 * 24 * time.Hour).Truncate(time.Second)
	writeCert(t, dir, "mower-01", until)
	writeCert(t, top, "outside", until)
	for _, name := range []string{"mower-02", "..%2Foutside", "..", "%2e%2e", "mower-01%2F..%2Fmower-01", "status", "mower-01%00", strings.Repeat("a", 65)} {
		if w := getCert(s, name+"/direct-cert"); w.Code == 200 {
			t.Errorf("%s: got a certificate", name)
		}
	}

	var got api.DirectCert
	if err := json.Unmarshal(status("mower-01/direct-cert", 200).Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.CertUntil != until.Unix() || !strings.HasPrefix(got.PEM, "-----BEGIN PRIVATE KEY-----\n") || strings.Contains(got.PEM, "comment") {
		t.Fatalf("until %d, want %d; or not the key first", got.CertUntil, until.Unix())
	}
	if _, err := tls.X509KeyPair([]byte(got.PEM), []byte(got.PEM)); err != nil {
		t.Fatal(err)
	}
	if text := fmt.Sprintf("%v %+v %#v", got, got, got); strings.Contains(text, "KEY") {
		t.Fatal("the key is printed")
	}

	// Only a newer one than the mower has.
	status(fmt.Sprintf("mower-01/direct-cert?after=%d", until.Unix()), 204)
	status(fmt.Sprintf("mower-01/direct-cert?after=%d", until.Unix()-1), 200)
	status("mower-01/direct-cert?after=soon", 400)

	// Replaced while the server runs.
	later := until.Add(24 * time.Hour)
	writeCert(t, dir, "mower-01", later)
	if err := json.Unmarshal(status(fmt.Sprintf("mower-01/direct-cert?after=%d", until.Unix()), 200).Body.Bytes(), &got); err != nil || got.CertUntil != later.Unix() {
		t.Fatal(err, got.CertUntil)
	}

	// A key of another certificate: no answer with it, and no key in the message.
	writeCert(t, dir, "mower-03", later)
	other, err := os.ReadFile(filepath.Join(dir, "mower-03", "privkey.pem"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "mower-01/privkey.pem", string(other))
	if body := status("mower-01/direct-cert", 500).Body.String(); strings.Contains(body, "BEGIN") {
		t.Fatal(body)
	}
}
