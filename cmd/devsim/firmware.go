package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

// devsim firmware: test images for the server and the simulated mower, in the
// format of the real ones: an ESP-IDF image for the ESP32-P4. The code in them
// does nothing.

func firmware(args []string) int {
	fs := flag.NewFlagSet("devsim firmware", flag.ContinueOnError)
	dir := fs.String("dir", ".dev/firmware", "folder for <version>.bin")
	size := fs.Int("size", 200_000, "size of an image in bytes, rounded up to 16")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: devsim firmware [-dir .dev/firmware] [-size 200000] version ...")
		fs.PrintDefaults()
	}
	if fs.Parse(args) != nil {
		return 2
	}
	err := os.MkdirAll(*dir, 0o755)
	for _, v := range fs.Args() {
		if err == nil {
			err = os.WriteFile(filepath.Join(*dir, v+".bin"), testImage(v, *size), 0o644)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "devsim firmware:", err)
		return 1
	}
	return 0
}

const (
	fwProject = "rmx_mower_autopilot"
	fwChip    = 0x12 // ESP32-P4
)

// testImage is an image of one segment, with the description (esp_app_desc_t)
// and the SHA-256 of a real one.
func testImage(version string, size int) []byte {
	end := max((size+15)/16*16, 512) - sha256.Size
	b := bytes.Repeat([]byte{0x5A}, end)
	clear(b[:0x20])
	b[0], b[1], b[23] = 0xE9, 1, 1 // magic, segments, a SHA-256 follows
	binary.LittleEndian.PutUint16(b[12:], fwChip)
	binary.LittleEndian.PutUint32(b[28:], uint32(end-33)) // up to the checksum byte
	binary.LittleEndian.PutUint32(b[0x20:], 0xABCD5432)
	copy(b[0x30:0x50], append([]byte(version), make([]byte, 32)...))
	copy(b[0x50:0x70], append([]byte(fwProject), make([]byte, 32)...))
	check := byte(0xEF)
	for _, v := range b[0x20 : end-1] {
		check ^= v
	}
	b[end-1] = check
	sum := sha256.Sum256(b)
	return append(b, sum[:]...)
}

// readImage returns the version in an image, or what is wrong with it.
func readImage(b []byte) (string, error) {
	if len(b) < 0x90 || b[0] != 0xE9 || binary.LittleEndian.Uint32(b[0x20:]) != 0xABCD5432 {
		return "", errors.New("no firmware image")
	}
	end := 24
	for range b[1] {
		if end+8 > len(b) {
			return "", errors.New("a part is missing")
		}
		end += 8 + int(binary.LittleEndian.Uint32(b[end+4:]))
	}
	end = (end/16 + 1) * 16
	if end+sha256.Size > len(b) || sha256.Sum256(b[:end]) != [32]byte(b[end:end+sha256.Size]) {
		return "", errors.New("the SHA-256 is wrong")
	}
	text := func(b []byte) string { s, _, _ := bytes.Cut(b, []byte{0}); return string(s) }
	if p := text(b[0x50:0x70]); p != fwProject || binary.LittleEndian.Uint16(b[12:]) != fwChip {
		return "", fmt.Errorf("the image is of the project %q, or for another chip", p)
	}
	return text(b[0x30:0x50]), nil
}
