package mower

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"hash/crc32"
	"strings"
	"testing"
	"time"
)

func TestRedactText(t *testing.T) {
	known := [][]byte{[]byte("caster-pass")}
	for in, want := range map[string]string{
		"login with caster-pass failed":         "login with [removed] failed",
		"wifi_password=hunter2, retry":          "wifi_password=[removed] retry",
		`{"token": "a b", "n": 1}`:              `{"token": [removed], "n": 1}`,
		"Authorization: Basic dXNlcjpwYXNz":     "Authorization: [removed]",
		"GET http://user:pw@caster:2101/x":      "GET http://[removed]@caster:2101/x",
		"code BCDF-GHJK shown":                  "code [removed] shown",
		"IMEI 490154203237518 found":            "IMEI [removed] found",
		"psk " + strings.Repeat("0a", 32):       "psk [removed]",
		"blob MIGHAgEAMBMGByqGSM49AgEGCCqGSM49": "blob [removed]",
		// Normal lines stay.
		"no Wi-Fi network: no password is stored":            "no Wi-Fi network: no password is stored",
		"I2C failed, motors off (0x107) after 1794650020":    "I2C failed, motors off (0x107) after 1794650020",
		"components/link-server/src/link_server_socket.c:42": "components/link-server/src/link_server_socket.c:42",
	} {
		if got := redactText(in, known); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
	key := "-----BEGIN PRIVATE KEY-----\nMIGHAgEA\nabc\n-----END PRIVATE KEY----- after"
	if got := redactText(key, nil); got != "[removed] after" {
		t.Errorf("%q", got)
	}
}

func TestRedactReport(t *testing.T) {
	elf := strings.Repeat("ab12cd34", 8)
	header := bytes.Repeat([]byte{1, 0, 2, 0}, 6)
	body := []byte("\x00\x01stack\x00caster-pass\x00\xff\xfe password=hunter2\x00IMEI 490154203237518\x00" + elf + "\x00code BCDF-GHJK\x00")
	body = append(body, 0xDE, 0xAD, 0xBE, 0xEF, 0x11, 0x22) // a raw key
	known := [][]byte{[]byte("caster-pass"), {0xDE, 0xAD, 0xBE, 0xEF, 0x11, 0x22}}
	plain := append(bytes.Clone(header), body...)
	crc := func(b []byte) []byte { return binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(b)) }
	sha := func(b []byte) []byte { s := sha256.Sum256(b); return s[:] }
	for name, c := range map[string]struct {
		sum  func([]byte) []byte
		from int
	}{"crc": {crc, 0}, "sha256": {sha, 0}, "crc without header": {crc, 24}, "sha256 without header": {sha, 20}} {
		report := append(bytes.Clone(plain), c.sum(plain[c.from:])...)
		before := bytes.Clone(report)
		got, n := redactReport(report, known)
		if !bytes.Equal(report, before) {
			t.Fatal("changed its input")
		}
		if n != 5 || len(got) != len(report) {
			t.Errorf("%s: %d places, %d bytes, want 5 and %d", name, n, len(got), len(report))
		}
		for _, secret := range []string{"caster-pass", "hunter2", "490154203237518", "BCDF-GHJK", "\xDE\xAD\xBE\xEF"} {
			if bytes.Contains(got, []byte(secret)) {
				t.Errorf("%s: %q is still there", name, secret)
			}
		}
		if !bytes.Contains(got, []byte(elf)) {
			t.Errorf("%s: the hash of the firmware is gone", name)
		}
		if end := len(plain); !bytes.Equal(got[end:], c.sum(got[c.from:end])) {
			t.Errorf("%s: the checksum is wrong", name)
		}
	}
	if got, n := redactReport(header, known); n != 0 || !bytes.Equal(got, header) {
		t.Error("changed a report without a secret")
	}
}

// The key of the direct link must not stay in a report, as text or as raw bytes.
func TestKnownSecretsHoldTheLinkKey(t *testing.T) {
	dir := t.TempDir()
	writeCert(t, dir, "m1", time.Now().Add(time.Hour))
	s := New(nil, nil)
	s.SetDirectCertDir(dir)
	known := s.knownSecrets("m1")
	cert, err := s.DirectCert("m1")
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(cert.PEM), []byte(cert.PEM))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := pair.PrivateKey.(*ecdsa.PrivateKey).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	report := append([]byte(strings.Split(cert.PEM, "-----END")[0][28:]), raw...)
	got, _ := redactReport(report, known)
	if bytes.Contains(got, raw) || strings.Trim(string(got), "*\n") != "" {
		t.Errorf("left: %q", got)
	}
}
