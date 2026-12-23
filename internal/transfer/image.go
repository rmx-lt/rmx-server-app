package transfer

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
)

// What the server checks before it stores an image: an undamaged ESP-IDF app
// image for the autopilot board. The mower checks it again before it starts it.

const (
	// MaxFirmwareBytes is the size of the partitions ota_0 and ota_1 of the
	// autopilot (partitions.csv in rmx-mower-autopilot).
	MaxFirmwareBytes = 0x3F0000

	firmwareProject = "rmx_mower_autopilot"
	chipESP32P4     = 0x12
)

// imageVersion is a version whose "<version>.bin" is a file name the mower may ask for (§12).
var imageVersion = regexp.MustCompile(`^[A-Za-z0-9._-]{1,31}$`)

// checkImage returns the version in the image, or why it is refused.
func checkImage(b []byte) (string, error) {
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
	if err := checkSum(b); err != nil {
		return "", err
	}
	return version, nil
}

func cString(b []byte) string {
	s, _, _ := bytes.Cut(b, []byte{0})
	return string(s)
}

// checkSum checks the SHA-256 that ESP-IDF appends: it covers everything before
// it. What comes after does not count: an older image has its signature there.
// https://docs.espressif.com/projects/esptool/en/latest/esp32p4/advanced-topics/firmware-image-format.html
func checkSum(b []byte) error {
	if b[23] != 1 {
		return errors.New("the image has no checksum")
	}
	end := int64(24)
	for range b[1] { // the segments: address, length, data
		if end+8 > int64(len(b)) {
			return errCut
		}
		end += 8 + int64(binary.LittleEndian.Uint32(b[end+4:]))
	}
	end = (end/16 + 1) * 16 // one more byte ends a block of 16
	if end+sha256.Size > int64(len(b)) {
		return errCut
	}
	if sum := sha256.Sum256(b[:end]); !bytes.Equal(sum[:], b[end:end+sha256.Size]) {
		return errors.New("the file is damaged: its checksum is wrong")
	}
	return nil
}

var errCut = errors.New("the file is damaged: a part is missing")
