package transfer

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"os"
	"slices"
	"strings"
	"testing"
)

// testKey is the output of `espsecure digest-sbv2-public-key` for the key that
// signed testdata/signed-1.2.3.bin with `espsecure sign-data --version 2`
// (espsecure 5.5.0). The key itself was thrown away.
const testKey = "dd2a300f7a110edd315a40710ac6eea339af98e4c19c3c210fc12e413b1c798e"

func TestCheckImage(t *testing.T) {
	good, err := os.ReadFile("testdata/signed-1.2.3.bin")
	if err != nil {
		t.Fatal(err)
	}
	key := [32]byte{}
	if _, err := hex.Decode(key[:], []byte(testKey)); err != nil {
		t.Fatal(err)
	}
	if v, err := checkImage(good, key); err != nil || v != "1.2.3" {
		t.Fatalf("%q %v", v, err)
	}

	sig := len(good) - sectorBytes
	crc := func(b []byte) {
		binary.LittleEndian.PutUint32(b[sig+1196:], crc32.ChecksumIEEE(b[sig:sig+1196]))
	}
	edit := func(f func(b []byte)) []byte { b := slices.Clone(good); f(b); return b }
	for name, c := range map[string]struct {
		image []byte
		want  string
	}{
		"empty":                {nil, "not a firmware image"},
		"text":                 {bytes.Repeat([]byte("hello "), 2000), "not a firmware image"},
		"another board":        {edit(func(b []byte) { b[12] = 9 }), "another board"},
		"another project":      {edit(func(b []byte) { copy(b[0x50:], "rmx_mower_gateway\x00\x00\x00") }), "rmx_mower_gateway"},
		"version is a path":    {edit(func(b []byte) { copy(b[0x30:], "../1") }), "version"},
		"no version":           {edit(func(b []byte) { b[0x30] = 0 }), "version"},
		"not signed":           {good[:sig], "no signature"},
		"cut":                  {good[:len(good)-1000], "no signature"},
		"one chunk is missing": {slices.Concat(good[:sig-1], good[sig:]), "no signature"},
		"content changed":      {edit(func(b []byte) { b[2000]++ }), "damaged"},
		"signature changed":    {edit(func(b []byte) { b[sig+900]++; crc(b) }), "signature of the image is wrong"},
		"block changed":        {edit(func(b []byte) { b[sig+900]++ }), "no signature"},
		"key changed":          {edit(func(b []byte) { b[sig+40]++; crc(b) }), "another key"},
		"ECDSA":                {edit(func(b []byte) { b[sig+1] = 3; crc(b) }), "no signature"},
	} {
		if v, err := checkImage(c.image, key); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q %v", name, v, err)
		}
	}
	// Signed well, with the key of somebody else.
	if _, err := checkImage(good, [32]byte{1}); err == nil || !strings.Contains(err.Error(), "another key") {
		t.Errorf("another key: %v", err)
	}
}
