package mower

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"regexp"
	"slices"
	"strings"

	"github.com/rmx-lt/rmx-server-app/internal/core"
)

// Removes passwords, keys and identities from log lines and crash reports
// before they are stored (wiki Mower-Protocol §19). It is the second barrier:
// the firmware must not write them. The server can only find what it knows
// (exact values) or what has a typical form; a password in free text, or the
// raw bytes of a key that only the mower has, stays.

const (
	removed = "[removed]"
	// minSecretLen: a shorter exact value would also match normal text.
	minSecretLen = 6
)

// secretForm finds a secret by its form. Group 1, when there is one, is the
// part to remove; otherwise the whole match is.
var secretForms = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[A-Za-z0-9+/=\s\\]*(?:-----END [A-Z ]*PRIVATE KEY-----)?`),
	regexp.MustCompile(`(?i)authorization["']?\s*[:=]\s*["']?((?:[a-z]+ +)?[!-~]+)`),
	// password=x, wifi_psk: "x", "token":"x"
	regexp.MustCompile(`(?i)(?:password|passwd|passphrase|pwd|psk|secret|token|key|device_code|imei|imsi|iccid)["']?\s*[:=]\s*("[^"\x00-\x1f]*"|'[^'\x00-\x1f]*'|[!-~]+)`),
	regexp.MustCompile(`://([^\s/:@\x00]+:[^\s/@\x00]+)@`),
	// A one-time code (§18).
	regexp.MustCompile(`\b[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}\b`),
	// IMEI, IMSI (15 digits), ICCID (19 or 20).
	regexp.MustCompile(`\b[0-9]{14,22}\b`),
}

// longRandom is a run that can be a key as hex or base64. Only log lines are
// searched for it: a report needs the hash of its firmware.
var longRandom = regexp.MustCompile(`[A-Za-z0-9+/_-]{32,}=*`)

var onlyHex = regexp.MustCompile(`^[0-9a-fA-F]+$`)

func looksRandom(run string) bool {
	return onlyHex.MatchString(run) ||
		strings.ContainsAny(run, "0123456789") && strings.ToLower(run) != run && strings.ToUpper(run) != run
}

// redactText removes the secrets from a text.
func redactText(s string, known [][]byte) string {
	for _, k := range known {
		s = strings.ReplaceAll(s, string(k), removed)
	}
	for _, re := range secretForms {
		var out strings.Builder
		last := 0
		for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
			from, to := secretSpan(m)
			out.WriteString(s[last:from])
			out.WriteString(removed)
			last = to
		}
		s = out.String() + s[last:]
	}
	return longRandom.ReplaceAllStringFunc(s, func(run string) string {
		if looksRandom(run) {
			return removed
		}
		return run
	})
}

func secretSpan(m []int) (int, int) {
	if len(m) > 2 && m[2] >= 0 {
		return m[2], m[3]
	}
	return m[0], m[1]
}

// redactReport overwrites the secrets in a crash report with "*" and writes the
// checksum of the core dump again. It returns the new bytes and how many
// places changed.
func redactReport(report []byte, known [][]byte) ([]byte, int) {
	out := slices.Clone(report)
	n := 0
	wipe := func(from, to int) {
		if to > from && len(bytes.Trim(out[from:to], "*")) > 0 {
			copy(out[from:to], bytes.Repeat([]byte("*"), to-from))
			n++
		}
	}
	for _, k := range known {
		for at := 0; ; {
			i := bytes.Index(out[at:], k)
			if i < 0 {
				break
			}
			wipe(at+i, at+i+len(k))
			at += i + len(k)
		}
	}
	for _, re := range secretForms {
		for _, m := range re.FindAllSubmatchIndex(out, -1) {
			wipe(secretSpan(m))
		}
	}
	if n > 0 {
		fixChecksum(report, out)
	}
	return out, n
}

// fixChecksum writes the checksum of the changed core dump. The image ends with
// a CRC-32 or a SHA-256, by the version of its format; new versions
// include the header in it, old ones do not. The original shows which one it is.
func fixChecksum(original, changed []byte) {
	crc := func(b []byte) []byte { return binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(b)) }
	sha := func(b []byte) []byte { s := sha256.Sum256(b); return s[:] }
	for _, sum := range []func([]byte) []byte{crc, sha} {
		end := len(original) - len(sum(nil))
		for _, start := range []int{0, 16, 20, 24} {
			if start <= end && bytes.Equal(sum(original[start:end]), original[end:]) {
				copy(changed[end:], sum(changed[start:end]))
				return
			}
		}
	}
}

// knownSecrets are the exact values the server has that must not be in what
// this mower sends.
func (s *Service) knownSecrets(device core.DeviceID) [][]byte {
	var out [][]byte
	add := func(b []byte) {
		if len(b) >= minSecretLen {
			out = append(out, b)
		}
	}
	if s.ntrip != nil {
		c := s.ntrip.cfg
		if c.Password != "" {
			add([]byte(base64.StdEncoding.EncodeToString([]byte(c.User + ":" + c.Password))))
		}
		add([]byte(c.Password))
		add(s.ntrip.key) // the MQTT password of the server
	}
	// The key of the direct link: its text, and its number in both byte orders.
	if cert, err := s.DirectCert(string(device)); err == nil {
		if pair, err := tls.X509KeyPair([]byte(cert.PEM), []byte(cert.PEM)); err == nil {
			if key, ok := pair.PrivateKey.(*ecdsa.PrivateKey); ok {
				if raw, err := key.Bytes(); err == nil {
					add(raw)
					little := slices.Clone(raw)
					slices.Reverse(little)
					add(little)
				}
			}
		}
		text, _, _ := strings.Cut(cert.PEM, "-----END")
		for _, line := range strings.Split(text, "\n")[1:] {
			// The first line of an EC key is the same for every key, but it holds no words.
			add([]byte(strings.TrimSpace(line)))
		}
	}
	return out
}
