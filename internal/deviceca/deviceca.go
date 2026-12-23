// Package deviceca signs the login certificates of the mowers and writes the
// revocation list that the broker uses (wiki Server-Infra, "Device
// certificates: signing key and revocation list"). It is a CA of its own: it makes
// the key and the self-signed certificate that the broker trusts.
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

	// subject is the name of the signing certificate. Login certificates and
	// the revocation list name it, so it never changes.
	subject = "RMX Server Issuing CA"
	// caYears is how long a new signing certificate is valid.
	caYears = 20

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

var errEnded = errors.New("the signing certificate ended; a restart of the server makes a new one")

// Rejected is a request that the caller has to fix. Its text is for the mower
// that sent it.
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
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
	now  func() time.Time

	mu sync.Mutex
	// listDue: the certificate is new. The host copies both files to the
	// broker when the list changes, so the list is written again.
	listDue bool
	// listOK: a list that this certificate signed is in place, so the broker
	// accepts what Sign returns.
	listOK bool
}

// Open reads the files in dir. It makes the signing key if there is none, and
// the signing certificate if there is none that fits. Call WriteList next: Sign
// works only after it.
func Open(dir string) (*CA, error) {
	c := &CA{dir: dir, now: time.Now}
	var err error
	if c.key, err = c.loadKey(); err != nil {
		return nil, fmt.Errorf("signing key: %w", err)
	}
	if c.cert, err = c.loadCertificate(); err != nil {
		return nil, fmt.Errorf("signing certificate: %w", err)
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
	slog.Info("made a new signing key for mower certificates")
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

// loadCertificate reads the signing certificate. It makes a new one for the
// same key when there is none, or when the one in the file is not usable. The
// name and the key stay, so the login certificates in use stay valid.
func (c *CA) loadCertificate() (*x509.Certificate, error) {
	text, err := os.ReadFile(c.path(certFile))
	if err == nil {
		cert, err := c.check(text)
		if err == nil {
			return cert, nil
		}
		slog.Warn("the signing certificate is not usable; making a new one", "file", certFile, "reason", err)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	id, err := keyID(&c.key.PublicKey)
	if err != nil {
		return nil, err
	}
	now := c.now()
	tmpl := &x509.Certificate{
		Subject:               pkix.Name{CommonName: subject},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.AddDate(caYears, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
		SubjectKeyId:          id,
		SignatureAlgorithm:    x509.ECDSAWithSHA256,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &c.key.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	if err := c.write(certFile, 0o644, "CERTIFICATE", der); err != nil {
		return nil, err
	}
	slog.Info("made a new signing certificate for mower certificates", "file", certFile, "until", tmpl.NotAfter)
	c.listDue = true
	return x509.ParseCertificate(der)
}

// keyID is the subjectKeyIdentifier of a key.
func keyID(pub *ecdsa.PublicKey) ([]byte, error) {
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	id := sha256.Sum256(spki)
	return id[:20], nil
}

// check accepts only a self-signed certificate that makes our own key a CA.
func (c *CA) check(text []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(text)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("it is not a certificate in PEM format")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errors.New("it is not readable")
	}
	const usage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	now := c.now()
	switch {
	case !c.key.PublicKey.Equal(cert.PublicKey):
		return nil, errors.New("it is for another key")
	case cert.CheckSignatureFrom(cert) != nil:
		return nil, errors.New("it is not self-signed")
	case len(cert.Subject.Names) != 1 || cert.Subject.CommonName != subject || !cert.MaxPathLenZero ||
		cert.KeyUsage&usage != usage || len(cert.SubjectKeyId) == 0:
		return nil, errors.New("it is not a certificate that this server makes")
	case now.Before(cert.NotBefore) || !now.Before(cert.NotAfter):
		return nil, fmt.Errorf("it is valid from %s to %s", cert.NotBefore.Format(time.DateOnly), cert.NotAfter.Format(time.DateOnly))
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

// ready returns the end of a login certificate that is signed now.
func (c *CA) ready() (time.Time, error) {
	now := c.now()
	end := now.Add(deviceValidity)
	// Shorter than the signing certificate.
	if last := c.cert.NotAfter.Add(-24 * time.Hour); end.After(last) {
		end = last
	}
	if !end.After(now) {
		return time.Time{}, errEnded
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
	id, err := keyID(pub)
	if err != nil {
		return Signed{}, err
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             start,
		NotAfter:              end,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true, // CA:FALSE
		SubjectKeyId:          id,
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
// revoked certificate back. Sign works only after it.
func (c *CA) WriteList(revoked []Revoked) error {
	c.mu.Lock()
	defer c.mu.Unlock()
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
	changed := !ours || c.listDue || old.NextUpdate.Sub(now) < renewListBefore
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
	c.listOK, c.listDue = true, false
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
