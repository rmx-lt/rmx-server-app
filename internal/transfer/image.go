package transfer

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/big"
	"regexp"
	"slices"
)

// What the server checks before it stores an image: an ESP-IDF app image for
// the autopilot board, signed with our key. The mower checks the signature
// again before it starts the image.

const (
	// MaxFirmwareBytes is the size of the partitions ota_0 and ota_1 of the
	// autopilot (partitions.csv in rmx-mower-autopilot).
	MaxFirmwareBytes = 0x3F0000

	firmwareProject = "rmx_mower_autopilot"
	chipESP32P4     = 0x12
	sectorBytes     = 4096
)

// imageVersion is a version whose "<version>.bin" is a file name the mower may ask for (§12).
var imageVersion = regexp.MustCompile(`^[A-Za-z0-9._-]{1,31}$`)

// checkImage returns the version in the image, or why it is refused. key is
// the SHA-256 of the public key, as `espsecure digest-sbv2-public-key` writes it.
func checkImage(b []byte, key [32]byte) (string, error) {
	// esp_image_header_t (24 bytes), the first segment header (8), esp_app_desc_t.
	if len(b) < 0x90 || b[0] != 0xE9 || binary.LittleEndian.Uint32(b[0x20:]) != 0xABCD5432 {
		return "", errors.New("the file is not a firmware image")
	}
	if chip := binary.LittleEndian.Uint16(b[12:]); chip != chipESP32P4 {
		return "", fmt.Errorf("the image is for another board: chip %#x, and the mower has an ESP32-P4 (%#x)", chip, chipESP32P4)
	}
	if p := cString(b[0x50:0x70]); p != firmwareProject {
		return "", fmt.Errorf("the image is of the project %q, not %s", p, firmwareProject)
	}
	version := cString(b[0x30:0x50])
	if !imageVersion.MatchString(version) {
		return "", fmt.Errorf("the version %q in the image is not 1 to 31 characters of letters, digits, . _ and -", version)
	}
	if err := checkSignature(b, key); err != nil {
		return "", err
	}
	return version, nil
}

func cString(b []byte) string {
	s, _, _ := bytes.Cut(b, []byte{0})
	return string(s)
}

// checkSignature checks the first block of the signature sector (Secure Boot
// V2 with RSA-3072), the only one the mower looks at.
// https://docs.espressif.com/projects/esp-idf/en/latest/esp32p4/security/secure-boot-v2.html#signature-block-format
func checkSignature(b []byte, key [32]byte) error {
	if len(b)%sectorBytes != 0 || len(b) < 2*sectorBytes {
		return errors.New("the image has no signature, or a part of the file is missing")
	}
	body, block := b[:len(b)-sectorBytes], b[len(b)-sectorBytes:]
	if block[0] != 0xE7 || block[1] != 2 || crc32.ChecksumIEEE(block[:1196]) != binary.LittleEndian.Uint32(block[1196:]) {
		return errors.New("the image has no signature (Secure Boot V2 with RSA-3072)")
	}
	if sha256.Sum256(block[36:812]) != key {
		return errors.New("the image is signed with another key")
	}
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], block[4:36]) {
		return errors.New("the file is damaged: its content is not what was signed")
	}
	// The numbers are little-endian in the block.
	bigEndian := func(p []byte) []byte { p = slices.Clone(p); slices.Reverse(p); return p }
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(bigEndian(block[36:420])), E: int(binary.LittleEndian.Uint32(block[420:]))}
	if rsa.VerifyPSS(pub, crypto.SHA256, sum[:], bigEndian(block[812:1196]), &rsa.PSSOptions{SaltLength: 32}) != nil {
		return errors.New("the signature of the image is wrong")
	}
	return nil
}
