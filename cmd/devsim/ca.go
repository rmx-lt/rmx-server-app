package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// devsim ca: what the VPS has for the certificates of the mowers, made up for
// local development. A test root plays the root key on the PC and the public
// authority of the link certificates. The server must run with
//
//	DEVICE_CA_DIR=<dir>/device-ca DEVICE_ROOT_CERT=<dir>/root.pem DIRECT_CERT_DIR=<dir>/direct-certs

// The names are never those of a real mower: the app brings a newer link
// certificate to the mower, and one from this root would break it.
const (
	linkCertDays = 30
	linkNames    = "mower-test-1,mower-test-2"
)

func ca(args []string) int {
	fs := flag.NewFlagSet("devsim ca", flag.ContinueOnError)
	dir := fs.String("dir", ".dev/ca", "folder for the files; what is there and did not end stays")
	names := fs.String("names", linkNames, "mowers that get a certificate for <name>.direct.rmx.lt")
	if fs.Parse(args) != nil {
		return 2
	}
	if err := makeCA(*dir, strings.Split(*names, ",")); err != nil {
		fmt.Fprintln(os.Stderr, "devsim ca:", err)
		return 1
	}
	return 0
}

// makeCA makes the files that are missing.
func makeCA(dir string, names []string) error {
	root, err := loadPair(filepath.Join(dir, "root.pem"), filepath.Join(dir, "root.key"), func(key *ecdsa.PrivateKey) ([]byte, error) {
		tmpl := caTemplate("Test Root", 20)
		tmpl.MaxPathLen = 1
		return x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	})
	if err != nil {
		return err
	}
	signed := func(tmpl *x509.Certificate) func(*ecdsa.PrivateKey) ([]byte, error) {
		return func(key *ecdsa.PrivateKey) ([]byte, error) {
			return x509.CreateCertificate(rand.Reader, tmpl, root.cert, &key.PublicKey, root.key)
		}
	}
	// As if the server made its key and the root signed its request (wiki
	// Server-App, "Set up the signing key").
	issuing := caTemplate("RMX Server Issuing CA", 10)
	issuing.MaxPathLenZero = true
	own := filepath.Join(dir, "device-ca")
	if _, err := loadPair(filepath.Join(own, "issuing.pem"), filepath.Join(own, "issuing.key.pem"), signed(issuing)); err != nil {
		return err
	}
	for _, name := range names {
		link := filepath.Join(dir, "direct-certs", name)
		host := name + ".direct.rmx.lt"
		tmpl := certTemplate(host)
		tmpl.DNSNames, tmpl.NotAfter = []string{host}, time.Now().AddDate(0, 0, linkCertDays)
		if _, err := loadPair(filepath.Join(link, "fullchain.pem"), filepath.Join(link, "privkey.pem"), signed(tmpl)); err != nil {
			return err
		}
	}
	return nil
}

func certTemplate(cn string) *x509.Certificate {
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 100))
	return &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Minute), BasicConstraintsValid: true}
}

func caTemplate(cn string, years int) *x509.Certificate {
	t := certTemplate(cn)
	t.IsCA, t.KeyUsage, t.NotAfter = true, x509.KeyUsageCertSign|x509.KeyUsageCRLSign, time.Now().AddDate(years, 0, 0)
	return t
}

type keyPair struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// loadPair reads a certificate with its key. It makes both when they are
// missing or the certificate ended.
func loadPair(certFile, keyFile string, sign func(*ecdsa.PrivateKey) ([]byte, error)) (keyPair, error) {
	if p, err := readPair(certFile, keyFile); err == nil && time.Now().Before(p.cert.NotAfter) {
		return p, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return p, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return keyPair{}, err
	}
	der, err := sign(key)
	if err != nil {
		return keyPair{}, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return keyPair{}, err
	}
	err = errors.Join(os.MkdirAll(filepath.Dir(certFile), 0o755),
		os.WriteFile(keyFile, []byte(pemText("PRIVATE KEY", keyDER)), 0o600),
		os.WriteFile(certFile, []byte(pemText("CERTIFICATE", der)), 0o644))
	if err != nil {
		return keyPair{}, err
	}
	return readPair(certFile, keyFile)
}

func readPair(certFile, keyFile string) (keyPair, error) {
	certText, err := os.ReadFile(certFile)
	if err != nil {
		return keyPair{}, err
	}
	keyText, err := os.ReadFile(keyFile)
	if err != nil {
		return keyPair{}, err
	}
	certBlock, _ := pem.Decode(certText)
	keyBlock, _ := pem.Decode(keyText)
	if certBlock == nil || keyBlock == nil {
		return keyPair{}, fmt.Errorf("%s or its key is not PEM", certFile)
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return keyPair{}, err
	}
	k, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return keyPair{}, err
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return keyPair{}, fmt.Errorf("%s is not an ECDSA key", keyFile)
	}
	return keyPair{cert, key}, nil
}

func pemText(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}
