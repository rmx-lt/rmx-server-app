package transfer

import (
	"bytes"
	"encoding/binary"
	"os"
	"slices"
	"strings"
	"testing"
)

// testdata/signed-1.2.3.bin was made with esptool and espsecure 5.5.0: an image
// of two segments, and the signature sector that images had before.
func TestCheckImage(t *testing.T) {
	signed, err := os.ReadFile("testdata/signed-1.2.3.bin")
	if err != nil {
		t.Fatal(err)
	}
	good := signed[:4080] // as esptool wrote it
	for name, image := range map[string][]byte{"plain": good, "with a signature": signed} {
		if v, err := checkImage(image); err != nil || v != "1.2.3" {
			t.Errorf("%s: %q %v", name, v, err)
		}
	}

	edit := func(f func(b []byte)) []byte { b := slices.Clone(good); f(b); return b }
	for name, c := range map[string]struct {
		image []byte
		want  string
	}{
		"empty":               {nil, "not a firmware image"},
		"text":                {bytes.Repeat([]byte("hello "), 2000), "not a firmware image"},
		"only the start":      {good[:0x90], "a part is missing"},
		"another board":       {edit(func(b []byte) { b[12] = 9 }), "another board"},
		"another project":     {edit(func(b []byte) { copy(b[0x50:], "rmx_mower_gateway\x00\x00\x00") }), "rmx_mower_gateway"},
		"version is a path":   {edit(func(b []byte) { copy(b[0x30:], "../1") }), "version"},
		"no version":          {edit(func(b []byte) { b[0x30] = 0 }), "version"},
		"cut":                 {good[:len(good)-1], "a part is missing"},
		"cut in a segment":    {good[:2000], "a part is missing"},
		"a byte is missing":   {slices.Concat(good[:2000], good[2001:], []byte{0}), "damaged"},
		"content changed":     {edit(func(b []byte) { b[2000]++ }), "checksum is wrong"},
		"signed, but changed": {slices.Concat(edit(func(b []byte) { b[2000]++ }), signed[len(good):]), "checksum is wrong"},
		"checksum changed":    {edit(func(b []byte) { b[len(b)-1]++ }), "checksum is wrong"},
		"no checksum":         {edit(func(b []byte) { b[23] = 0 }), "no checksum"},
		"a huge segment":      {edit(func(b []byte) { binary.LittleEndian.PutUint32(b[28:], 0xFFFFFFFF) }), "a part is missing"},
		"too many segments":   {edit(func(b []byte) { b[1] = 255 }), "damaged"},
	} {
		if v, err := checkImage(c.image); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q %v", name, v, err)
		}
	}
}
