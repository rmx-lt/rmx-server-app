// Package deviceca signs the login certificates of the mowers and writes the
// revocation list that the broker uses (wiki Server-Infra, "Device
// certificates: signing key and revocation list", and wiki Device-CA).
//
// It holds the files in DEVICE_CA_DIR and nothing else: which certificates
// exist and which are revoked is in the database of the mower domain. The
// signing key never leaves this package: it is in no error and no log.
package deviceca

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	keyFile  = "issuing.key.pem"
	certFile = "issuing.pem"
	listFile = "crl.pem"

	// Subject is the name of the signing certificate. It must differ from the
	// name of the issuing CA on the PC, or the broker mixes their lists up.
	Subject = "RMX Server Issuing CA"

	// deviceValidity is how long a login certificate is valid, if the signing
	// certificate does not end earlier.
	deviceValidity = 3650 * 24 * time.Hour
	// clockSkew: a certificate starts a little in the past, for a mower whose
	// clock is behind.
	clockSkew = time.Hour

	listValidity = 90 * 24 * time.Hour
	// renewListBefore: a new list is written when the last one has less than this left.
	renewListBefore = 60 * 24 * time.Hour
)

// ErrNoCertificate: the root has not signed the key of this server yet, or
// the signing certificate ended.
var ErrNoCertificate = errors.New("the server has no valid signing certificate")

// Rejected is a certificate or a request that the caller has to fix. Its text
// is for the person or the mower that sent it.
type Rejected struct{ reason string }

func (r Rejected) Error() string { return r.reason }

func reject(format string, args ...any) error { return Rejected{fmt.Sprintf(format, args...)} }

// Revoked is a certificate that the broker must refuse.
type Revoked struct {
	// Serial in hex, as Signed has it.
	Serial   string
	At       time.Time
	NotAfter time.Time
}

// CA is the signing key with its certificate and its revocation list.
type CA struct {
	dir  string
	root *x509.Certificate
	key  *ecdsa.PrivateKey
	now  func() time.Time

	mu   sync.Mutex
	cert *x509.Certificate // nil until the root signed the key
	// listOK: a list that this certificate signed is in place, so the broker
	// accepts what Sign returns.
	listOK bool
}

// Open reads the files in dir and makes the signing key if there is none.
// rootFile is the root certificate that must have signed the key.
func Open(dir, rootFile string) (*CA, error) {
	text, err := os.ReadFile(rootFile)
	if err != nil {
		return nil, fmt.Errorf("root certificate: %w", err)
	}
	root, err := parseCertificate(text)
	if err != nil {
		return nil, fmt.Errorf("root certificate: %w", err)
	}
	c := &CA{dir: dir, root: root, now: time.Now}
	if c.key, err = c.loadKey(); err != nil {
		return nil, fmt.Errorf("signing key: %w", err)
	}
	text, err = os.ReadFile(c.path(certFile))
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	} else if err != nil {
		return nil, fmt.Errorf("signing certificate: %w", err)
	}
	if c.cert, err = c.check(text); err != nil {
		// An upload repairs this, so the server keeps going without it.
		slog.Error("the signing certificate is not usable; upload a new one", "file", certFile, "error", err)
	}
	return c, nil
}

func (c *CA) path(name string) string { return filepath.Join(c.dir, name) }

// loadKey reads the signing key, or makes it when there is no file. It never
// replaces a file that it can't read.
func (c *CA) loadKey() (*ecdsa.PrivateKey, error) {
	text, err := os.ReadFile(c.path(keyFile))
	if err == nil {
		block, _ := pem.Decode(text)
		if block == nil {
			return nil, errors.New("not a PEM file")
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("not a PKCS#8 private key")
		}
		key, ok := k.(*ecdsa.PrivateKey)
		if !ok || key.Curve != elliptic.P256() {
			return nil, errors.New("not an ECDSA P-256 key")
		}
		return key, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := c.write(keyFile, 0o600, "PRIVATE KEY", der); err != nil {
		return nil, err
	}
	slog.Info("made a new signing key for mower certificates; the root key must sign its request")
	return key, nil
}

// write replaces a file at once: a reader sees the old one or the new one.
func (c *CA) write(name string, mode fs.FileMode, kind string, der []byte) error {
	// CreateTemp makes the file with mode 0600.
	f, err := os.CreateTemp(c.dir, ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // fails after the rename
	err = pem.Encode(f, &pem.Block{Type: kind, Bytes: der})
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), c.path(name))
}

// Request returns the PKCS#10 request for the signing certificate, in PEM. It
// has no extensions: the person with the root key chooses them.
func (c *CA) Request() ([]byte, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: Subject},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}, c.key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// SetCertificate checks and stores the signing certificate that the root key
// made from Request. Call WriteList next: Sign works only after it.
func (c *CA) SetCertificate(text []byte) (*x509.Certificate, error) {
	cert, err := c.check(text)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert != nil && !bytes.Equal(c.cert.SubjectKeyId, cert.SubjectKeyId) {
		// Certificates that are in use name the old identifier.
		return nil, reject("the certificate has another subjectKeyIdentifier than the one in use")
	}
	if err := c.write(certFile, 0o644, "CERTIFICATE", cert.Raw); err != nil {
		return nil, err
	}
	c.cert, c.listOK = cert, false
	return cert, nil
}

func parseCertificate(text []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(text)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) > 0 {
		return nil, reject("the text must be one certificate in PEM format")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, reject("the certificate is not readable")
	}
	return cert, nil
}

// check accepts only a certificate that makes our own key a CA for client
// certificates below the root.
func (c *CA) check(text []byte) (*x509.Certificate, error) {
	cert, err := parseCertificate(text)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(c.root)
	const usage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	switch {
	case !c.key.PublicKey.Equal(cert.PublicKey):
		return nil, reject("the certificate is for another key, not for the request of this server")
	case len(cert.Subject.Names) != 1 || cert.Subject.CommonName != Subject:
		return nil, reject("the subject of the certificate must be CN=%s", Subject)
	case !cert.BasicConstraintsValid || !cert.IsCA || !cert.MaxPathLenZero:
		return nil, reject("the certificate must have basicConstraints CA:TRUE, pathlen:0")
	case cert.KeyUsage&usage != usage:
		return nil, reject("the certificate must have keyUsage keyCertSign and cRLSign")
	case len(cert.SubjectKeyId) == 0:
		return nil, reject("the certificate has no subjectKeyIdentifier")
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots: roots, CurrentTime: c.now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return nil, reject("the root certificate of this server does not accept the certificate: %v", err)
	}
	return cert, nil
}

// Signed is a new login certificate.
type Signed struct {
	Serial    string
	NotBefore time.Time
	NotAfter  time.Time
	// PEM: the login certificate, then the signing certificate.
	PEM string
}

// Ready reports whether Sign works, else ErrNoCertificate or why not.
func (c *CA) Ready() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.ready()
	return err
}

// ready returns the end of a login certificate that is signed now.
func (c *CA) ready() (time.Time, error) {
	if c.cert == nil {
		return time.Time{}, ErrNoCertificate
	}
	now := c.now()
	end := now.Add(deviceValidity)
	// Shorter than the signing certificate.
	if last := c.cert.NotAfter.Add(-24 * time.Hour); end.After(last) {
		end = last
	}
	if !end.After(now) {
		return time.Time{}, ErrNoCertificate
	}
	if !c.listOK {
		return time.Time{}, errors.New("the server could not write its revocation list yet")
	}
	return end, nil
}

// Sign makes a login certificate for a mower: name and key, nothing from the
// mower's request. The caller checked the name.
func (c *CA) Sign(name string, pub *ecdsa.PublicKey) (Signed, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	end, err := c.ready()
	if err != nil {
		return Signed{}, err
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return Signed{}, err
	}
	raw[0] = raw[0]&0x7f | 0x40 // positive, and always 16 bytes
	serial := new(big.Int).SetBytes(raw)
	start := c.now().Add(-clockSkew)
	if start.Before(c.cert.NotBefore) {
		start = c.cert.NotBefore
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return Signed{}, err
	}
	id := sha256.Sum256(spki)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             start,
		NotAfter:              end,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true, // CA:FALSE
		SubjectKeyId:          id[:20],
		SignatureAlgorithm:    x509.ECDSAWithSHA256,
	}, c.cert, pub, c.key)
	if err != nil {
		return Signed{}, err
	}
	var text bytes.Buffer
	_ = pem.Encode(&text, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	_ = pem.Encode(&text, &pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Raw})
	// The certificate has whole seconds.
	return Signed{serial.Text(16), start.Truncate(time.Second), end.Truncate(time.Second), text.String()}, nil
}

// WriteList makes sure that crl.pem has all of revoked and does not end soon.
// It keeps what the list already has, so a lost database does not bring a
// revoked certificate back. Without a signing certificate it does nothing.
func (c *CA) WriteList(revoked []Revoked) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert == nil {
		return nil
	}
	now := c.now().UTC().Truncate(time.Second)
	number := big.NewInt(1)
	entries := map[string]x509.RevocationListEntry{}
	old, ours, err := c.readList()
	if err != nil {
		return err
	}
	if old != nil && old.Number != nil {
		number.Add(old.Number, number)
	}
	changed := !ours || old.NextUpdate.Sub(now) < renewListBefore
	if ours {
		for _, e := range old.RevokedCertificateEntries {
			entries[e.SerialNumber.Text(16)] = x509.RevocationListEntry{SerialNumber: e.SerialNumber, RevocationTime: e.RevocationTime}
		}
	}
	for _, r := range revoked {
		_, has := entries[r.Serial]
		if ended := !r.NotAfter.After(now); ended && has {
			delete(entries, r.Serial)
			changed = true
		} else if !ended && !has {
			serial, ok := new(big.Int).SetString(r.Serial, 16)
			if !ok {
				return fmt.Errorf("serial %q is not a number", r.Serial)
			}
			entries[r.Serial] = x509.RevocationListEntry{SerialNumber: serial, RevocationTime: r.At}
			changed = true
		}
	}
	if !changed {
		c.listOK = true
		return nil
	}
	list := &x509.RevocationList{
		Number: number, ThisUpdate: now, NextUpdate: now.Add(listValidity), SignatureAlgorithm: x509.ECDSAWithSHA256,
	}
	for _, e := range entries {
		list.RevokedCertificateEntries = append(list.RevokedCertificateEntries, e)
	}
	der, err := x509.CreateRevocationList(rand.Reader, list, c.cert, crypto.Signer(c.key))
	if err != nil {
		return err
	}
	if err := c.write(listFile, 0o644, "X509 CRL", der); err != nil {
		return err
	}
	c.listOK = true
	slog.Info("wrote the revocation list", "number", number.String(), "revoked", len(entries), "until", list.NextUpdate)
	return nil
}

// readList returns the list in the folder, nil without one. ours: the signing
// certificate signed it.
func (c *CA) readList() (list *x509.RevocationList, ours bool, err error) {
	text, err := os.ReadFile(c.path(listFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	block, _ := pem.Decode(text)
	if block == nil {
		slog.Error("the revocation list is damaged; writing a new one from the database")
		return nil, false, nil
	}
	if list, err = x509.ParseRevocationList(block.Bytes); err != nil {
		slog.Error("the revocation list is damaged; writing a new one from the database", "error", err)
		return nil, false, nil
	}
	return list, list.CheckSignatureFrom(c.cert) == nil, nil
}

// maxRequest is the longest certificate request (wiki Mower-Protocol §18.3).
const maxRequest = 2048

// ParseRequest returns the public key of a mower's request: ECDSA P-256, with
// a signature that proves that the mower has the private key. The names and
// the extensions in the request are ignored.
func ParseRequest(text string) (*ecdsa.PublicKey, error) {
	if len(text) > maxRequest {
		return nil, reject("the certificate request is longer than %d characters", maxRequest)
	}
	block, rest := pem.Decode([]byte(text))
	if block == nil || block.Type != "CERTIFICATE REQUEST" || len(bytes.TrimSpace(rest)) > 0 {
		return nil, reject("csr must be one certificate request in PEM format")
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, reject("the certificate request is not readable")
	}
	key, ok := req.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() || req.SignatureAlgorithm != x509.ECDSAWithSHA256 {
		return nil, reject("the certificate request must have an ECDSA P-256 key and a SHA-256 signature")
	}
	if req.CheckSignature() != nil {
		return nil, reject("the signature of the certificate request is wrong")
	}
	return key, nil
}
