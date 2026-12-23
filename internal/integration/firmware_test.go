//go:build integration

// The firmware versions: who may upload one, what is refused, what stays, and
// that a mower gets the bytes that were uploaded.
//
// Covers: transfer+mower

package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/auth"
	"github.com/rmx-lt/rmx-server-app/internal/transfer"
)

// signer makes images like the CI of the autopilot, with its own key.
type signer struct {
	t        *testing.T
	bin, dir string
	key      string // for FIRMWARE_KEY_SHA256
}

func newSigner(t *testing.T) *signer {
	t.Helper()
	s := &signer{t: t, bin: buildDevsim(t), dir: t.TempDir()}
	s.key = s.run()
	return s
}

func (s *signer) run(args ...string) string {
	s.t.Helper()
	out, err := exec.Command(s.bin, append([]string{"firmware", "-dir", s.dir}, args...)...).Output()
	if err != nil {
		s.t.Fatalf("devsim firmware: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func (s *signer) image(version string, size int) []byte {
	s.t.Helper()
	s.run("-size", fmt.Sprint(size), version)
	b, err := os.ReadFile(filepath.Join(s.dir, version+".bin"))
	if err != nil {
		s.t.Fatal(err)
	}
	return b
}

// upload posts the image; hdr are more headers, as name, value.
func (a *testApp) upload(c *http.Client, path string, image []byte, hdr ...string) (int, string) {
	a.t.Helper()
	return a.uploadFrom(c, path, bytes.NewReader(image), hdr...)
}

func (a *testApp) uploadFrom(c *http.Client, path string, body io.Reader, hdr ...string) (int, string) {
	a.t.Helper()
	req, err := http.NewRequest("POST", a.url(path), body)
	if err != nil {
		a.t.Fatal(err)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := c.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (a *testApp) versions() map[string]api.FirmwareVersion {
	a.t.Helper()
	status, _, body := a.req(a.http, "GET", "/api/firmware", nil)
	eq(a.t, status, 200)
	out := map[string]api.FirmwareVersion{}
	for _, v := range decode[api.FirmwareList](a.t, body).Versions {
		out[v.Version] = v
	}
	return out
}

func firmwareApp(t *testing.T, key string) *testApp {
	return startAppOptions(t, newDatabase(t), appOptions{env: map[string]string{
		"FIRMWARE_KEY_SHA256": key,
		"FIRMWARE_DIR":        "/this/folder/is/gone", // an old setting does nothing
	}})
}

func TestAScriptUploadsAndTheMowerUpdates(t *testing.T) {
	t.Parallel()
	ci := newSigner(t)
	app := firmwareApp(t, ci.key)
	token, err := auth.CreateUploadToken(context.Background(), app.pool, "ci")
	if err != nil {
		t.Fatal(err)
	}
	image := ci.image("1.4.0", 300_000)
	status, body := app.upload(app.anon, "/api/firmware/upload?notes=faster%0Aand+safer", image,
		"Origin", origin, "Authorization", "Bearer "+string(token))
	if status != 201 {
		t.Fatalf("%d %s", status, body)
	}
	v := app.versions()["1.4.0"]
	if v.Size != int64(len(image)) || v.SHA256 != sha(image) || v.Notes != "faster\nand safer" || v.UploadedBy != "ci (token)" || v.UploadedAt.IsZero() {
		t.Fatalf("%+v", v)
	}

	// Every byte arrives, and the simulated mower runs the version.
	dev := app.mqttConnect()
	dev.subscribe(dev.topic(transfer.Firmware.Chunk()), dev.topic(transfer.Firmware.Response()))
	if got := dev.download(transfer.Firmware, "1.4.0.bin"); !bytes.Equal(got, image) {
		t.Fatal("the downloaded image differs")
	}
	m := newSimMower(t, app)
	progress := "/api/firmware/downloads/" + m.name
	eq(t, app.status(app.http, "GET", progress, nil), 204)
	if r := m.done("ota", params{"version": "1.4.0", "size": len(image)}); r["version"] != "1.4.0" || r["previous"] != "0.0.0-sim" {
		t.Fatalf("%v", r)
	}
	_, _, body2 := app.req(app.http, "GET", progress, nil)
	if d := decode[api.FirmwareDownload](t, body2); d.Version != "1.4.0" || d.Sent != v.Size || d.Size != v.Size || d.SentAt.IsZero() || d.Idle > 60 {
		t.Fatalf("%+v", d)
	}
	m.done("status", nil)
	_, _, body2 = app.req(app.http, "GET", "/api/devices/"+m.name+"/commands?cmd=ota", nil)
	if l := decode[api.CommandList](t, body2).Commands; len(l) != 1 || l[0].Cmd != "ota" {
		t.Fatalf("%+v", l)
	}
	m.waitFor("the new version", func() bool { return m.state().Firmware == "1.4.0" })
	// It runs there, so it stays.
	eq(t, app.status(app.http, "DELETE", "/api/firmware/1.4.0", nil), 409)
}

func TestWhoMayUploadFirmware(t *testing.T) {
	t.Parallel()
	ci := newSigner(t)
	app := firmwareApp(t, ci.key)
	ctx := context.Background()
	old, err := auth.CreateUploadToken(ctx, app.pool, "ci")
	if err != nil {
		t.Fatal(err)
	}
	token, err := auth.CreateUploadToken(ctx, app.pool, "ci")
	if err != nil {
		t.Fatal(err)
	}
	image := ci.image("1.0.0", 5000)
	try := func(want int, path string, c *http.Client, hdr ...string) {
		t.Helper()
		if status, body := app.upload(c, path, image, hdr...); status != want {
			t.Errorf("%s %v: %d %s, want %d", path, len(hdr), status, body, want)
		}
	}
	bearer := "Bearer " + string(token)
	const script, person = "/api/firmware/upload", "/api/firmware"
	try(401, script, app.anon, "Origin", origin)
	try(401, script, app.anon, "Origin", origin, "Authorization", "Bearer "+strings.Repeat("0", 64))
	try(401, script, app.anon, "Origin", origin, "Authorization", "Bearer x")
	try(401, script, app.anon, "Origin", origin, "Authorization", string(token))
	try(401, script, app.anon, "Origin", origin, "Authorization", "Bearer "+string(old)) // replaced
	try(401, script, app.http)                                                           // a session is no token
	try(403, script, app.anon, "Authorization", bearer)                                  // no Origin
	try(401, person, app.anon, "Origin", origin)
	try(401, person, app.anon, "Origin", origin, "Authorization", bearer)
	// The token opens nothing else.
	for _, r := range [][2]string{{"GET", "/api/firmware"}, {"DELETE", "/api/firmware/1.0.0"}, {"GET", "/api/devices"}, {"POST", "/api/devices/m/commands"}, {"GET", "/ws"}} {
		if s := app.status(app.anon, r[0], r[1], nil, "Origin", origin, "Authorization", bearer, "Cookie", cookie+"="+string(token)); s != 401 {
			t.Errorf("%s %s with a token: %d", r[0], r[1], s)
		}
	}
	eq(t, len(app.versions()), 0)

	// Only the hash is stored.
	var hash []byte
	if err := app.pool.QueryRow(ctx, `SELECT token_hash FROM upload_tokens`).Scan(&hash); err != nil || !bytes.Equal(hash, token.Hash()) {
		t.Fatalf("%x %v", hash, err)
	}

	try(201, script, app.anon, "Origin", origin, "Authorization", bearer)
	if err := auth.DeleteUploadToken(ctx, app.pool, "CI"); err != nil {
		t.Fatal(err)
	}
	try(401, script, app.anon, "Origin", origin, "Authorization", bearer)
	if err := auth.DeleteUploadToken(ctx, app.pool, "ci"); err == nil {
		t.Error("a token was deleted two times")
	}
}

func TestFirmwareThatIsRefused(t *testing.T) {
	t.Parallel()
	ci := newSigner(t)
	app := firmwareApp(t, ci.key)
	good := ci.image("1.0.0", 20000)
	edit := func(at int, b byte) []byte { c := bytes.Clone(good); c[at] ^= b; return c }
	tooBig := ci.image("9.0.0", transfer.MaxFirmwareBytes+1)
	for _, c := range []struct {
		name, want string
		image      []byte
	}{
		{"signed with another key", "another key", newSigner(t).image("1.0.0", 20000)},
		{"damaged", "damaged", edit(9000, 1)},
		{"another board", "another board", edit(12, 1)},
		{"cut", "no signature", good[:len(good)-100]},
		{"empty", "not a firmware image", nil},
		{"over the size of ota_0", "too large", tooBig},
	} {
		if status, body := app.upload(app.http, "/api/firmware", c.image); status != 400 || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", c.name, status, body)
		}
	}
	// The same without a Content-Length.
	if status, body := app.uploadFrom(app.http, "/api/firmware", io.MultiReader(bytes.NewReader(tooBig))); status != 400 || !strings.Contains(body, "too large") {
		t.Errorf("too large, in chunks: %d %s", status, body)
	}
	if status, _ := app.upload(app.http, "/api/firmware?notes="+strings.Repeat("a", 2001), good); status != 400 {
		t.Errorf("long notes: %d", status)
	}
	eq(t, len(app.versions()), 0)

	// The largest image that fits is taken, and a version only once.
	if status, body := app.upload(app.http, "/api/firmware", ci.image("2.0.0", transfer.MaxFirmwareBytes)); status != 201 {
		t.Fatalf("the largest image: %d %s", status, body)
	}
	if status, body := app.upload(app.http, "/api/firmware", ci.image("2.0.0", 5000)); status != 409 || !strings.Contains(body, "exists already") {
		t.Fatalf("a version again: %d %s", status, body)
	}
	eq(t, app.versions()["2.0.0"].Size, transfer.MaxFirmwareBytes)
	eq(t, app.status(app.http, "DELETE", "/api/firmware/7.7.7", nil), 404)
	eq(t, app.status(app.http, "DELETE", "/api/firmware/2.0.0", nil), 204)
	eq(t, len(app.versions()), 0)

	// Without the key, nothing is taken and the rest works.
	bare := firmwareApp(t, "")
	if status, body := bare.upload(bare.http, "/api/firmware", good); status != 409 || !strings.Contains(body, "FIRMWARE_KEY_SHA256") {
		t.Fatalf("no key: %d %s", status, body)
	}
	eq(t, len(bare.versions()), 0)
}

// Two uploads at the same time, and one that breaks off.
func TestUploadsAtTheSameTime(t *testing.T) {
	t.Parallel()
	ci := newSigner(t)
	app := firmwareApp(t, ci.key)
	image := ci.image("1.0.0", 100_000)

	conn, err := net.Dial("tcp", strings.TrimPrefix(app.base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "POST /api/firmware HTTP/1.1\r\nHost: app\r\nOrigin: %s\r\nCookie: %s\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", origin, app.cookie, len(image))
	// The server says "continue" when it reads the body: the upload runs.
	if line, err := bufio.NewReader(conn).ReadString('\n'); err != nil || !strings.Contains(line, "100") {
		t.Fatalf("%q %v", line, err)
	}
	if _, err := conn.Write(image[:len(image)/2]); err != nil {
		t.Fatal(err)
	}
	res, err := app.http.Post(app.url("/api/firmware"), "application/octet-stream", bytes.NewReader(image))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" {
		t.Fatalf("the second upload: %d %v", res.StatusCode, res.Header)
	}
	conn.Close() // the first breaks off

	// Then the next one works, and nothing of the first is there.
	eventually(t, "the next upload", func() bool {
		status, body := app.upload(app.http, "/api/firmware", image)
		if status != 201 && status != 429 {
			t.Fatalf("%d %s", status, body)
		}
		return status == 201
	})
	eq(t, app.versions()["1.0.0"].SHA256, sha(image))
	eq(t, count(t, app.pool, "firmware_images"), 1)

	// Many at once: the version is stored one time.
	image = ci.image("1.1.0", 100_000)
	answers := make(chan int, 8)
	for range cap(answers) {
		go func() {
			res, err := app.http.Post(app.url("/api/firmware"), "application/octet-stream", bytes.NewReader(image))
			if err != nil {
				answers <- 0
				return
			}
			res.Body.Close()
			answers <- res.StatusCode
		}()
	}
	stored := 0
	for range cap(answers) {
		switch s := <-answers; s {
		case 201:
			stored++
		case 409, 429:
		default:
			t.Errorf("answer %d", s)
		}
	}
	eq(t, stored, 1)
}

func TestTheNewestVersionsStay(t *testing.T) {
	t.Parallel()
	ci := newSigner(t)
	app := firmwareApp(t, ci.key)
	dev := app.mqttConnect()
	dev.publish(dev.topic("state"), []byte(`{"protocol":"0.7","boot":1,"firmware":"1.0.0","mode":"idle"}`))
	app.waitDevice(dev.id, "the state", func(d api.DeviceDetail) bool { return hasState(d.State) })
	for i := range 13 {
		if status, body := app.upload(app.http, "/api/firmware", ci.image(fmt.Sprintf("1.%d.0", i), 5000)); status != 201 {
			t.Fatalf("%d %s", status, body)
		}
	}
	have := app.versions()
	// The mower runs the oldest one.
	for i := range 13 {
		v := fmt.Sprintf("1.%d.0", i)
		if _, ok := have[v]; ok != (i == 0 || i >= 3) {
			b, _ := json.Marshal(have)
			t.Fatalf("%s is there: %v in %s", v, ok, b)
		}
	}
	eq(t, app.status(app.http, "DELETE", "/api/firmware/1.0.0", nil), 409)
}
