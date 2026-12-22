package deviceca

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newKey(t *testing.T, c elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(c, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func toPEM(kind string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
}

// testRoot is a root CA like the one on the PC (wiki Device-CA).
type testRoot struct {
	t    *testing.T
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
	file string
}

func newRoot(t *testing.T) *testRoot {
	key := newKey(t, elliptic.P256())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(20, 0, 0),
		IsCA: true, BasicConstraintsValid: true, MaxPathLen: 1, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	r := &testRoot{t, key, cert, filepath.Join(t.TempDir(), "root.pem")}
	if err := os.WriteFile(r.file, toPEM("CERTIFICATE", der), 0o600); err != nil {
		t.Fatal(err)
	}
	return r
}

// sign answers a request as the PC tool does; change edits the certificate first.
func (r *testRoot) sign(request []byte, change func(*x509.Certificate)) []byte {
	r.t.Helper()
	block, _ := pem.Decode(request)
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		r.t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: req.Subject,
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().AddDate(15, 0, 0),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		SubjectKeyId: []byte{1, 2, 3, 4},
		PublicKey:    req.PublicKey,
	}
	if change != nil {
		change(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, r.cert, tmpl.PublicKey, r.key)
	if err != nil {
		r.t.Fatal(err)
	}
	return toPEM("CERTIFICATE", der)
}

func open(t *testing.T, dir string, r *testRoot) *CA {
	t.Helper()
	c, err := Open(dir, r.file)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func request(t *testing.T, c *CA) []byte {
	t.Helper()
	text, err := c.Request()
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// ready is a CA that can sign.
func ready(t *testing.T) (*CA, *testRoot) {
	t.Helper()
	r := newRoot(t)
	c := open(t, t.TempDir(), r)
	if _, err := c.SetCertificate(r.sign(request(t, c), nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteList(nil); err != nil {
		t.Fatal(err)
	}
	return c, r
}

func readCRL(t *testing.T, c *CA) *x509.RevocationList {
	t.Helper()
	list, ours, err := c.readList()
	if err != nil || list == nil || !ours {
		t.Fatal("no list of our own", err)
	}
	return list
}

func TestKeyAndRequest(t *testing.T) {
	r, dir := newRoot(t), t.TempDir()
	c := open(t, dir, r)
	block, rest := pem.Decode(request(t, c))
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || len(rest) != 0 || req.CheckSignature() != nil {
		t.Fatal(err)
	}
	if req.Subject.String() != "CN=RMX Server Issuing CA" || req.SignatureAlgorithm != x509.ECDSAWithSHA256 || len(req.Extensions) != 0 {
		t.Fatalf("%s %s %v", req.Subject, req.SignatureAlgorithm, req.Extensions)
	}
	// The key stays over a restart, and only its owner can read it.
	if !open(t, dir, r).key.Equal(c.key) {
		t.Fatal("another key after a restart")
	}
	info, err := os.Stat(filepath.Join(dir, keyFile))
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatal(info.Mode(), err)
	}
	// A key file that is not usable is never replaced, and is in no error.
	if err := os.WriteFile(filepath.Join(dir, keyFile), []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, r.file); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, keyFile)); string(b) != "SECRET" {
		t.Fatal("the key file was replaced")
	}
}

func TestSetCertificateRefuses(t *testing.T) {
	r := newRoot(t)
	c := open(t, t.TempDir(), r)
	req := request(t, c)
	stranger := newRoot(t)
	for name, text := range map[string][]byte{
		"not PEM":          []byte("hello"),
		"a request":        req,
		"two certificates": append(r.sign(req, nil), r.sign(req, nil)...),
		"another root":     stranger.sign(req, nil),
		"another key": r.sign(req, func(c *x509.Certificate) {
			c.PublicKey = &newKey(t, elliptic.P256()).PublicKey
		}),
		"name of the PC CA": r.sign(req, func(c *x509.Certificate) { c.Subject.CommonName = "RMX Device Issuing CA" }),
		"an extra name":     r.sign(req, func(c *x509.Certificate) { c.Subject.Organization = []string{"x"} }),
		"not a CA": r.sign(req, func(c *x509.Certificate) {
			c.IsCA, c.MaxPathLenZero, c.KeyUsage = false, false, x509.KeyUsageDigitalSignature
		}),
		"no path length":    r.sign(req, func(c *x509.Certificate) { c.MaxPathLenZero, c.MaxPathLen = false, -1 }),
		"no cRLSign":        r.sign(req, func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageCertSign }),
		"ended":             r.sign(req, func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Second) }),
		"starts in a month": r.sign(req, func(c *x509.Certificate) { c.NotBefore = time.Now().AddDate(0, 1, 0) }),
	} {
		var rejected Rejected
		if _, err := c.SetCertificate(text); !errors.As(err, &rejected) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Stat(c.path(certFile)); err == nil {
		t.Fatal("a refused certificate was stored")
	}
	if err := c.Ready(); !errors.Is(err, ErrNoCertificate) {
		t.Fatal(err)
	}
}

func TestSign(t *testing.T) {
	c, r := ready(t)
	key := newKey(t, elliptic.P256())
	s, err := c.Sign("mower-01", &key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	block, rest := pem.Decode([]byte(s.PEM))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	second, rest := pem.Decode(rest)
	if !bytes.Equal(second.Bytes, c.cert.Raw) || len(rest) != 0 || len(s.PEM) > 4096 {
		t.Fatal("the text is not the certificate and then the signing certificate")
	}
	if cert.Subject.String() != "CN=mower-01" || cert.IsCA || !cert.BasicConstraintsValid ||
		cert.KeyUsage != x509.KeyUsageDigitalSignature || len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth ||
		len(cert.DNSNames) != 0 || !key.PublicKey.Equal(cert.PublicKey) || cert.SerialNumber.Text(16) != s.Serial ||
		!cert.NotBefore.Equal(s.NotBefore) || !cert.NotAfter.Equal(s.NotAfter) {
		t.Fatalf("%+v", cert)
	}
	roots, middle := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(r.cert)
	middle.AddCert(c.cert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, Intermediates: middle, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, Intermediates: middle, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
		t.Fatal("the certificate is good for a server")
	}
	// It ends before a signing certificate that ends soon.
	if _, err := c.SetCertificate(r.sign(request(t, c), func(c *x509.Certificate) { c.NotAfter = time.Now().AddDate(1, 0, 0) })); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Sign("mower-01", &key.PublicKey); err == nil {
		t.Fatal("signed before the list was written")
	}
	if err := c.WriteList(nil); err != nil {
		t.Fatal(err)
	}
	if s, err = c.Sign("mower-01", &key.PublicKey); err != nil || !s.NotAfter.Before(c.cert.NotAfter) {
		t.Fatal(err, s.NotAfter)
	}
	c.now = func() time.Time { return time.Now().AddDate(2, 0, 0) }
	if _, err := c.Sign("mower-01", &key.PublicKey); !errors.Is(err, ErrNoCertificate) {
		t.Fatal(err)
	}
}

func TestAnotherKeyIdentifierIsRefused(t *testing.T) {
	c, r := ready(t)
	if _, err := c.SetCertificate(r.sign(request(t, c), func(c *x509.Certificate) { c.SubjectKeyId = []byte{9} })); err == nil {
		t.Fatal("accepted")
	}
}

func TestRevocationList(t *testing.T) {
	c, r := ready(t)
	now := time.Now()
	first := readCRL(t, c)
	if first.Number.Int64() != 1 || len(first.RevokedCertificateEntries) != 0 || !bytes.Equal(first.AuthorityKeyId, c.cert.SubjectKeyId) ||
		first.ThisUpdate.After(now) || first.NextUpdate.Sub(first.ThisUpdate) != 90*24*time.Hour || first.SignatureAlgorithm != x509.ECDSAWithSHA256 {
		t.Fatalf("%+v", first)
	}
	number := func(want int64, revoked int) {
		t.Helper()
		l := readCRL(t, c)
		if l.Number.Int64() != want || len(l.RevokedCertificateEntries) != revoked {
			t.Fatalf("list %s with %d, want %d with %d", l.Number, len(l.RevokedCertificateEntries), want, revoked)
		}
	}
	write := func(list ...Revoked) {
		t.Helper()
		if err := c.WriteList(list); err != nil {
			t.Fatal(err)
		}
	}
	a := Revoked{"4a01", now, now.AddDate(0, 6, 0)}
	b := Revoked{"4a02", now, now.AddDate(5, 0, 0)}
	write()
	number(1, 0) // nothing changed
	write(a)
	number(2, 1)
	write(a, b)
	number(3, 2)
	write()
	number(3, 2) // a lost database brings nothing back

	// The same after a restart.
	c = open(t, c.dir, r)
	if err := c.Ready(); err == nil {
		t.Fatal("ready before the list was looked at")
	}
	write(a, b)
	number(3, 2)
	if err := c.Ready(); err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return now.Add(29 * 24 * time.Hour) }
	write(a, b)
	number(3, 2)
	c.now = func() time.Time { return now.Add(31 * 24 * time.Hour) }
	write(a, b)
	number(4, 2) // fewer than 60 days were left
	c.now = func() time.Time { return now.AddDate(0, 6, 1) }
	write(a, b)
	number(5, 1) // a ended

	// A damaged list and one of another CA are replaced.
	if err := os.WriteFile(c.path(listFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	write(a, b)
	number(1, 1)
	other, _ := ready(t)
	text, _ := os.ReadFile(other.path(listFile))
	if err := os.WriteFile(c.path(listFile), text, 0o600); err != nil {
		t.Fatal(err)
	}
	write(a, b)
	number(2, 1)
	if left, _ := filepath.Glob(c.path(".new-*")); len(left) != 0 {
		t.Fatal("temporary files stay", left)
	}
}

func csr(t *testing.T, key crypto.Signer, tmpl x509.CertificateRequest) string {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &tmpl, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(toPEM("CERTIFICATE REQUEST", der))
}

func TestParseRequest(t *testing.T) {
	key := newKey(t, elliptic.P256())
	good := csr(t, key, x509.CertificateRequest{Subject: pkix.Name{CommonName: "app", Organization: []string{"x"}}, DNSNames: []string{"app.rmx.lt"}})
	// Names in the request are allowed and mean nothing.
	if pub, err := ParseRequest(good); err != nil || !pub.Equal(&key.PublicKey) {
		t.Fatal(err)
	}
	weak, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(good))
	block.Bytes[len(block.Bytes)-1] ^= 1
	badSignature := string(toPEM(block.Type, block.Bytes))
	for name, text := range map[string]string{
		"empty":         "",
		"not PEM":       "hello",
		"RSA":           csr(t, weak, x509.CertificateRequest{}),
		"P-384":         csr(t, newKey(t, elliptic.P384()), x509.CertificateRequest{SignatureAlgorithm: x509.ECDSAWithSHA256}),
		"SHA-512":       csr(t, key, x509.CertificateRequest{SignatureAlgorithm: x509.ECDSAWithSHA512}),
		"bad signature": badSignature,
		"two requests":  good + good,
		"too long":      good + strings.Repeat("\n", 2048),
		"garbage":       string(toPEM("CERTIFICATE REQUEST", []byte("x"))),
		"another type":  strings.ReplaceAll(good, "CERTIFICATE REQUEST", "CERTIFICATE"),
	} {
		var rejected Rejected
		if _, err := ParseRequest(text); !errors.As(err, &rejected) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
