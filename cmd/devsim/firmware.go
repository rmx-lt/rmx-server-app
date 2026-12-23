package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"hash/crc32"
	"math/big"
	"os"
	"path/filepath"
	"slices"
)

// devsim firmware: signed test images for the server and the simulated mower,
// in the format of the real ones: an ESP-IDF image for the ESP32-P4 with a
// signature sector (Secure Boot V2, RSA-3072). The code in them does nothing.
// It prints the fingerprint of the test key: the server must run with
// FIRMWARE_KEY_SHA256 set to it.

const fwSector = 4096

func firmware(args []string) int {
	fs := flag.NewFlagSet("devsim firmware", flag.ContinueOnError)
	dir := fs.String("dir", ".dev/firmware", "folder for <version>.bin and the test key; a key that is there stays")
	size := fs.Int("size", 200_000, "size of an image in bytes, rounded up to 4096")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: devsim firmware [-dir .dev/firmware] [-size 200000] [version ...]")
		fs.PrintDefaults()
	}
	if fs.Parse(args) != nil {
		return 2
	}
	key, err := firmwareKey(filepath.Join(*dir, "key.pem"))
	for _, v := range fs.Args() {
		if err == nil {
			err = os.WriteFile(filepath.Join(*dir, v+".bin"), signImage(testImage(v, *size), key), 0o644)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "devsim firmware:", err)
		return 1
	}
	fmt.Printf("%x\n", sha256.Sum256(publicKeyBlock(&key.PublicKey)))
	return 0
}

// firmwareKey reads the test key, or makes it.
func firmwareKey(file string) (*rsa.PrivateKey, error) {
	text, err := os.ReadFile(file)
	if err == nil {
		block, _ := pem.Decode(text)
		if block == nil {
			return nil, fmt.Errorf("%s is not PEM", file)
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		key, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%s is not an RSA key", file)
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return key, errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(pemText("PRIVATE KEY", der)), 0o600))
}

// testImage has the header and the description (esp_app_desc_t) of a real image.
func testImage(version string, size int) []byte {
	b := bytes.Repeat([]byte{0x5A}, max((size+fwSector-1)/fwSector-1, 1)*fwSector)
	b[0] = 0xE9
	binary.LittleEndian.PutUint16(b[12:], 0x12) // ESP32-P4
	binary.LittleEndian.PutUint32(b[0x20:], 0xABCD5432)
	copy(b[0x30:0x50], append([]byte(version), make([]byte, 32)...))
	copy(b[0x50:0x70], append([]byte("rmx_mower_autopilot"), make([]byte, 32)...))
	return b
}

// publicKeyBlock is the key as the signature block has it: n, e, and two
// numbers the chip computes with. All numbers are little-endian.
func publicKeyBlock(pub *rsa.PublicKey) []byte {
	word := new(big.Int).Lsh(big.NewInt(1), 32)
	r := new(big.Int).Lsh(big.NewInt(1), 2*3072)
	m := new(big.Int).ModInverse(pub.N, word)
	b := littleEndian(pub.N.Bytes())
	b = binary.LittleEndian.AppendUint32(b, uint32(pub.E))
	b = append(b, littleEndian(r.Mod(r, pub.N).Bytes())...)
	return binary.LittleEndian.AppendUint32(b, uint32(word.Sub(word, m).Uint64()))
}

func littleEndian(p []byte) []byte {
	out := make([]byte, 384)
	copy(out[384-len(p):], p)
	slices.Reverse(out)
	return out
}

// signImage adds the signature sector to an image that ends on a sector.
func signImage(image []byte, key *rsa.PrivateKey) []byte {
	sum := sha256.Sum256(image)
	sig, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, sum[:], &rsa.PSSOptions{SaltLength: 32})
	if err != nil {
		panic("devsim: signing: " + err.Error())
	}
	block := slices.Concat([]byte{0xE7, 2, 0, 0}, sum[:], publicKeyBlock(&key.PublicKey), littleEndian(sig))
	block = binary.LittleEndian.AppendUint32(block, crc32.ChecksumIEEE(block))
	block = append(block, make([]byte, 16)...)
	return slices.Concat(image, block, bytes.Repeat([]byte{0xFF}, fwSector-len(block)))
}
