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
	"log/slog"
	"os"
	"os/exec"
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

func open(t *testing.T, dir string) *CA {
	t.Helper()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// ready is a CA that can sign.
func ready(t *testing.T) *CA {
	t.Helper()
	c := open(t, t.TempDir())
	if err := c.WriteList(nil); err != nil {
		t.Fatal(err)
	}
	return c
}

func readFile(t *testing.T, c *CA, name string) string {
	t.Helper()
	b, err := os.ReadFile(c.path(name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeFile(t *testing.T, c *CA, name, text string) {
	t.Helper()
	if err := os.WriteFile(c.path(name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readCRL(t *testing.T, c *CA) *x509.RevocationList {
	t.Helper()
	list, ours, err := c.readList()
	if err != nil || list == nil || !ours {
		t.Fatal("no list of our own", err)
	}
	return list
}

func TestFirstStartMakesTheCA(t *testing.T) {
	c := ready(t)
	text := readFile(t, c, certFile)
	block, rest := pem.Decode([]byte(text))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || len(rest) != 0 {
		t.Fatal(err)
	}
	if cert.Subject.String() != "CN=RMX Server Issuing CA" || cert.Issuer.String() != cert.Subject.String() || cert.CheckSignatureFrom(cert) != nil ||
		!cert.IsCA || cert.MaxPathLen != 0 || !cert.MaxPathLenZero || cert.KeyUsage != x509.KeyUsageCertSign|x509.KeyUsageCRLSign ||
		len(cert.SubjectKeyId) != 20 || cert.SignatureAlgorithm != x509.ECDSAWithSHA256 || !c.key.PublicKey.Equal(cert.PublicKey) ||
		cert.NotBefore.After(time.Now()) || cert.NotAfter.Before(time.Now().AddDate(19, 11, 0)) || cert.NotAfter.After(time.Now().AddDate(20, 0, 1)) {
		t.Fatalf("%+v", cert)
	}
	info, err := os.Stat(c.path(keyFile))
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatal(info.Mode(), err)
	}

	// A second start changes nothing.
	key, list := readFile(t, c, keyFile), readFile(t, c, listFile)
	again := open(t, c.dir)
	if err := again.WriteList(nil); err != nil {
		t.Fatal(err)
	}
	if readFile(t, c, keyFile) != key || readFile(t, c, certFile) != text || readFile(t, c, listFile) != list {
		t.Fatal("the second start changed a file")
	}

	// Without the files, a start makes a new CA (wiki Device-CA).
	for _, name := range []string{keyFile, certFile, listFile} {
		if err := os.Remove(c.path(name)); err != nil {
			t.Fatal(err)
		}
	}
	fresh := open(t, c.dir)
	if err := fresh.WriteList(nil); err != nil {
		t.Fatal(err)
	}
	if fresh.key.Equal(c.key) || readFile(t, c, certFile) == text || readCRL(t, fresh).CheckSignatureFrom(cert) == nil {
		t.Fatal("the old CA is still there")
	}
}

// The live server has a key and no certificate.
func TestStartWithOnlyAKey(t *testing.T) {
	old := ready(t)
	key := readFile(t, old, keyFile)
	for _, name := range []string{certFile, listFile} {
		if err := os.Remove(old.path(name)); err != nil {
			t.Fatal(err)
		}
	}
	c := open(t, old.dir)
	if readFile(t, c, keyFile) != key || !c.key.PublicKey.Equal(c.cert.PublicKey) || !bytes.Equal(c.cert.SubjectKeyId, old.cert.SubjectKeyId) {
		t.Fatal("the certificate is not for the key that was there")
	}
}

func TestAKeyThatIsNotReadableStays(t *testing.T) {
	c := ready(t)
	cert := readFile(t, c, certFile)
	writeFile(t, c, keyFile, "SECRET")
	if _, err := Open(c.dir); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatal(err)
	}
	if readFile(t, c, keyFile) != "SECRET" || readFile(t, c, certFile) != cert {
		t.Fatal("a file was replaced")
	}
}

func TestACertificateThatIsNotUsableIsReplaced(t *testing.T) {
	c := ready(t)
	mower := newKey(t, elliptic.P256())
	login, err := c.Sign("mower-01", &mower.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.WriteList([]Revoked{{"4a01", time.Now(), time.Now().AddDate(5, 0, 0)}}); err != nil {
		t.Fatal(err)
	}
	// made is a certificate of parent with one thing changed.
	made := func(parent *x509.Certificate, signer *ecdsa.PrivateKey, change func(*x509.Certificate)) string {
		tmpl := *c.cert
		tmpl.PublicKey = nil
		change(&tmpl)
		pub := any(&c.key.PublicKey)
		if tmpl.PublicKey != nil {
			pub = tmpl.PublicKey
		}
		if parent == nil {
			parent = &tmpl
		}
		der, err := x509.CreateCertificate(rand.Reader, &tmpl, parent, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		return string(toPEM("CERTIFICATE", der))
	}
	same := func(*x509.Certificate) {}
	other := ready(t)
	oldRoot := *other.cert
	oldRoot.Subject, oldRoot.RawSubject = pkix.Name{CommonName: "RMX Device Root CA"}, nil
	for name, text := range map[string]string{
		"empty":             "",
		"damaged":           "hello",
		"cut off":           readFile(t, c, certFile)[:200],
		"not readable":      string(toPEM("CERTIFICATE", []byte("x"))),
		"for another key":   readFile(t, other, certFile),
		"ended":             made(nil, c.key, func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Second) }),
		"from the old root": made(&oldRoot, other.key, same),
		"not a CA": made(nil, c.key, func(c *x509.Certificate) {
			c.IsCA, c.MaxPathLen, c.MaxPathLenZero, c.KeyUsage = false, 0, false, x509.KeyUsageDigitalSignature
		}),
	} {
		writeFile(t, c, certFile, text)
		var log bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		again, err := Open(c.dir)
		slog.SetDefault(old)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !strings.Contains(log.String(), "the signing certificate is not usable; making a new one") {
			t.Errorf("%s: log %q", name, log.String())
		}
		if readFile(t, c, certFile) == text || !again.key.Equal(c.key) || again.cert.NotAfter.Before(time.Now().AddDate(19, 0, 0)) {
			t.Errorf("%s: not replaced", name)
		}
		// What was signed and revoked before is still so.
		block, _ := pem.Decode([]byte(login.PEM))
		cert, _ := x509.ParseCertificate(block.Bytes)
		if err := cert.CheckSignatureFrom(again.cert); err != nil || !bytes.Equal(cert.AuthorityKeyId, again.cert.SubjectKeyId) {
			t.Errorf("%s: the login certificate is not valid any more: %v", name, err)
		}
		before := readCRL(t, again).Number
		if err := again.WriteList(nil); err != nil || len(readCRL(t, again).RevokedCertificateEntries) != 1 {
			t.Errorf("%s: the revocation list lost an entry: %v", name, err)
		}
		// The host looks only at the list, so a new certificate needs a new list, once.
		if err := again.WriteList(nil); err != nil || readCRL(t, again).Number.Int64() != before.Int64()+1 {
			t.Errorf("%s: list %s after %s: %v", name, readCRL(t, again).Number, before, err)
		}
	}
}

// The broker uses OpenSSL, with the signing certificate as its only CA.
func TestOpenSSLAcceptsALoginCertificate(t *testing.T) {
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip("no openssl")
	}
	c := ready(t)
	verify := func(name string, s Signed) (string, error) {
		writeFile(t, c, name, s.PEM)
		out, err := exec.Command(openssl, "verify", "-x509_strict", "-purpose", "sslclient", "-crl_check", "-crl_check_all",
			"-CAfile", c.path(certFile), "-CRLfile", c.path(listFile),
			"-untrusted", c.path(name), // the mower sends both certificates
			c.path(name)).CombinedOutput()
		return string(out), err
	}
	sign := func() Signed {
		s, err := c.Sign("mower-01", &newKey(t, elliptic.P256()).PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	one, two := sign(), sign()
	for _, s := range []Signed{one, two} {
		if out, err := verify("login.pem", s); err != nil {
			t.Fatal(out)
		}
	}
	if err := c.WriteList([]Revoked{{one.Serial, time.Now(), one.NotAfter}}); err != nil {
		t.Fatal(err)
	}
	if out, err := verify("login.pem", one); err == nil || !strings.Contains(out, "revoked") {
		t.Fatal("the revoked certificate is accepted: ", out)
	}
	if out, err := verify("login.pem", two); err != nil {
		t.Fatal(out)
	}

	// A new certificate for the same key keeps the mowers' certificates valid (wiki Device-CA).
	before := readFile(t, c, certFile)
	writeFile(t, c, certFile, "damaged")
	c = open(t, c.dir)
	if err := c.WriteList(nil); err != nil {
		t.Fatal(err)
	}
	if readFile(t, c, certFile) == before {
		t.Fatal("no new certificate")
	}
	if out, err := verify("login.pem", two); err != nil {
		t.Fatal(out)
	}
	if out, err := verify("login.pem", one); err == nil || !strings.Contains(out, "revoked") {
		t.Fatal("the revoked certificate is accepted after the change: ", out)
	}

	stranger, err := ready(t).Sign("mower-01", &newKey(t, elliptic.P256()).PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := verify("login.pem", stranger); err == nil {
		t.Fatal("a certificate of another CA with the same name is accepted: ", out)
	}
}

func TestSign(t *testing.T) {
	c := ready(t)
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
	roots := x509.NewCertPool()
	roots.AddCert(c.cert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
		t.Fatal("the certificate is good for a server")
	}
	// It ends before the signing certificate, and nothing is signed after that.
	c.now = func() time.Time { return time.Now().AddDate(15, 0, 0) }
	if s, err = c.Sign("mower-01", &key.PublicKey); err != nil || !s.NotAfter.Before(c.cert.NotAfter) {
		t.Fatal(err, s.NotAfter)
	}
	c.now = func() time.Time { return time.Now().AddDate(20, 0, 0) }
	if _, err := c.Sign("mower-01", &key.PublicKey); !errors.Is(err, errEnded) {
		t.Fatal(err)
	}
}

func TestRevocationList(t *testing.T) {
	c := ready(t)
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
	c = open(t, c.dir)
	if _, err := c.ready(); err == nil {
		t.Fatal("ready before the list was looked at")
	}
	write(a, b)
	number(3, 2)
	if _, err := c.ready(); err != nil {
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
	other := ready(t)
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
