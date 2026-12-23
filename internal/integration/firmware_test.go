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
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/auth"
	"github.com/rmx-lt/rmx-server-app/internal/transfer"
)

// images makes test images like the build of the autopilot.
type images struct {
	t        *testing.T
	bin, dir string
}

func newImages(t *testing.T) *images {
	t.Helper()
	return &images{t: t, bin: buildDevsim(t), dir: t.TempDir()}
}

func (s *images) image(version string, size int) []byte {
	s.t.Helper()
	if out, err := exec.Command(s.bin, "firmware", "-dir", s.dir, "-size", fmt.Sprint(size), version).CombinedOutput(); err != nil {
		s.t.Fatalf("devsim firmware: %v %s", err, out)
	}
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

func TestAScriptUploadsAndTheMowerUpdates(t *testing.T) {
	t.Parallel()
	ci := newImages(t)
	app := startApp(t, newDatabase(t))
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
	ci := newImages(t)
	app := startApp(t, newDatabase(t))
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
	for _, r := range [][2]string{{"GET", "/api/firmware"}, {"GET", "/api/firmware/downloads/m"}, {"DELETE", "/api/firmware/1.0.0"}, {"GET", "/api/devices"}, {"POST", "/api/devices/m/commands"}, {"GET", "/ws"}} {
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
	ci := newImages(t)
	app := startApp(t, newDatabase(t))
	good := ci.image("1.0.0", 20000)
	edit := func(at int, b byte) []byte { c := bytes.Clone(good); c[at] ^= b; return c }
	tooBig := ci.image("9.0.0", transfer.MaxFirmwareBytes+1)
	for _, c := range []struct {
		name, want string
		image      []byte
	}{
		{"damaged", "damaged", edit(9000, 1)},
		{"another board", "another board", edit(12, 1)},
		{"cut", "a part is missing", good[:len(good)-100]},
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
}

// Two uploads at the same time, and one that breaks off.
func TestUploadsAtTheSameTime(t *testing.T) {
	t.Parallel()
	ci := newImages(t)
	app := startApp(t, newDatabase(t))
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
	ci := newImages(t)
	app := startApp(t, newDatabase(t))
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

	// Builds of a developer have their own limit.
	for i := range 12 {
		if status, body := app.upload(app.http, "/api/firmware", ci.image(fmt.Sprintf("dev-%02d", i), 5000)); status != 201 {
			t.Fatalf("%d %s", status, body)
		}
	}
	now := app.versions()
	eq(t, len(now), len(have)+10)
	for v := range have {
		if _, ok := now[v]; !ok {
			t.Errorf("%s is gone", v)
		}
	}
	if _, ok := now["dev-01"]; ok {
		t.Error("an old build stays")
	}
}

// script is what a program can ask with only an upload token.
type script struct {
	*testApp
	hdr []string
}

func newScript(t *testing.T, app *testApp) script {
	t.Helper()
	token, err := auth.CreateUploadToken(context.Background(), app.pool, "tool")
	if err != nil {
		t.Fatal(err)
	}
	return script{app, []string{"Origin", origin, "Authorization", "Bearer " + string(token)}}
}

func (s script) upload(image []byte) {
	s.t.Helper()
	if status, body := s.testApp.upload(s.anon, "/api/firmware/upload", image, s.hdr...); status != 201 {
		s.t.Fatalf("%d %s", status, body)
	}
}

func (s script) start(mower, version string) (int, string) {
	s.t.Helper()
	status, _, body := s.req(s.anon, "POST", "/api/firmware/update", map[string]string{"mower": mower, "version": version}, s.hdr...)
	return status, string(body)
}

func (s script) update(mower string) api.MowerUpdate {
	s.t.Helper()
	status, _, body := s.req(s.anon, "GET", "/api/firmware/update/"+mower, nil, s.hdr...)
	eq(s.t, status, 200)
	return decode[api.MowerUpdate](s.t, body)
}

// ends waits for the end of an update.
func (s script) ends(mower, state string) api.FirmwareUpdate {
	s.t.Helper()
	var u api.MowerUpdate
	eventuallyLong(s.t, "the end of the update", func() bool {
		u = s.update(mower)
		return u.Update.State == "done" || u.Update.State == "failed"
	})
	if u.Update.State != state {
		s.t.Fatalf("%+v", *u.Update)
	}
	return *u.Update
}

// The flash tool of a developer: a build goes to the mower with the token only,
// and the tool sees the new version or the error.
func TestAScriptUpdatesAMower(t *testing.T) {
	t.Parallel()
	ci := newImages(t)
	app := startApp(t, newDatabase(t))
	tool := newScript(t, app)
	m := newSimMower(t, app)

	status, _, body := app.req(app.anon, "GET", "/api/firmware/update/"+m.name, nil, tool.hdr...)
	eq(t, status, 200)
	eq(t, strings.TrimSpace(string(body)), `{"online":true,"running":"0.0.0-sim","update":null}`)

	const first, second = "dev-1a2b3c4-20261223-203000", "dev-1a2b3c4-20261223-204500"
	tool.upload(ci.image(first, 60_000))
	m.set("download-delay", "100")
	if status, body := tool.start(m.name, first); status != 200 || !strings.Contains(body, `"update":{"version":"`+first+`","state":"`) {
		t.Fatalf("%d %s", status, body)
	}
	if status, body := tool.start(m.name, first); status != 409 || !strings.Contains(body, "runs already") {
		t.Fatalf("two updates: %d %s", status, body)
	}
	eventually(t, "some percent", func() bool {
		u := tool.update(m.name).Update
		return u.State == "downloading" && u.Percent > 0 && u.Percent < 100
	})
	if u := tool.ends(m.name, "done"); u.Version != first || u.Percent != 100 || u.Error != nil {
		t.Fatalf("%+v", u)
	}
	eventually(t, "the new version", func() bool { r := tool.update(m.name).Running; return r != nil && *r == first })
	if status, body := tool.start(m.name, first); status != 409 || !strings.Contains(body, "already") {
		t.Fatalf("the same version: %d %s", status, body)
	}

	// A version that does not work: the old one runs again.
	m.set("download-delay", "0")
	m.set("ota-rollback", "on")
	tool.upload(ci.image(second, 20_000))
	if status, body := tool.start(m.name, second); status != 200 {
		t.Fatalf("%d %s", status, body)
	}
	if u := tool.ends(m.name, "failed"); u.Version != second || u.Error == nil || *u.Error != "rolled_back" || u.Message == nil {
		t.Fatalf("%+v", u)
	}
	eq(t, *tool.update(m.name).Running, first)
	m.set("ota-rollback", "off")

	// A damaged file: the server refuses it, and so does the mower.
	bad := ci.image("dev-bad", 20_000)
	bad[9000]++
	if status, body := app.upload(app.anon, "/api/firmware/upload", bad, tool.hdr...); status != 400 || !strings.Contains(body, "damaged") {
		t.Fatalf("%d %s", status, body)
	}
	tool.upload(ci.image("dev-bad", 20_000))
	if _, err := app.pool.Exec(context.Background(), `UPDATE firmware_images SET image = $1, sha256 = sha256($1) WHERE version = 'dev-bad'`, bad); err != nil {
		t.Fatal(err)
	}
	tool.start(m.name, "dev-bad")
	if u := tool.ends(m.name, "failed"); u.Error == nil || *u.Error != "bad_image" {
		t.Fatalf("%+v", u)
	}

	// The rules of the button in the app.
	refused := func(want int, text, mower, version string) {
		t.Helper()
		if status, body := tool.start(mower, version); status != want || !strings.Contains(body, text) {
			t.Errorf("%s: %d %s", text, status, body)
		}
	}
	refused(404, "no version", m.name, "dev-none")
	refused(404, "device not found", "nobody", second)
	eq(t, app.status(app.anon, "GET", "/api/firmware/update/nobody", nil, tool.hdr...), 404)
	m.done("manual_start", nil)
	m.waitMode("manual")
	refused(409, "mode manual", m.name, second)
	m.done("manual_stop", nil)
	m.waitMode("idle")
	m.set("link", "down")
	eventually(t, "offline", func() bool { return !tool.update(m.name).Online })
	refused(409, "not connected", m.name, second)

	// Only with the token.
	eq(t, app.status(app.anon, "GET", "/api/firmware/update/"+m.name, nil), 401)
	eq(t, app.status(app.http, "GET", "/api/firmware/update/"+m.name, nil), 401)
	eq(t, app.status(app.anon, "POST", "/api/firmware/update", map[string]string{"mower": m.name, "version": second}, "Origin", origin), 401)
}

// noMowers is a mower domain without a mower.
type noMowers struct{ transfer.Mowers }

func (noMowers) FirmwareInUse(context.Context) ([]string, error) { return nil, nil }

// The newest release of the autopilot gets into the list by itself, one time.
func TestTheServerTakesAReleaseFromGitHub(t *testing.T) {
	t.Parallel()
	ci := newImages(t)
	app := startApp(t, newDatabase(t))
	files := transfer.New(app.pool, noMowers{})
	var (
		status    int
		release   string
		file      []byte
		downloads int
	)
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/moved":
			downloads++
			_, _ = w.Write(file)
		case r.URL.Path == "/file":
			http.Redirect(w, r, "/moved", http.StatusFound)
		case status != 200:
			w.WriteHeader(status)
		default:
			fmt.Fprint(w, strings.ReplaceAll(release, "URL", "http://"+r.Host+"/file"))
		}
	}))
	defer github.Close()
	const asset = `{"id":%d,"name":"rmx_mower_autopilot-%s.%s","browser_download_url":"URL"}`
	publish := func(id int, version string) {
		status = 200
		release = fmt.Sprintf(`{"tag_name":"v%s","body":" Quieter blade\u0000 ","assets":[`+asset+`,`+asset+`]}`, version, id+1, version, "elf", id, version, "bin")
	}
	sync := func(wantErr string, wantDownloads int) {
		t.Helper()
		err := files.SyncRelease(context.Background(), github.URL)
		if (err == nil) != (wantErr == "") || err != nil && !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("%v, want %q", err, wantErr)
		}
		eq(t, downloads, wantDownloads)
	}

	status = 404 // no release yet
	sync("", 0)
	status = 403 // too many requests
	sync("403", 0)
	status, release = 200, "<html>"
	sync("invalid", 0)
	release = `{"tag_name":"v0.2.0","assets":[]}`
	sync("has no file rmx_mower_autopilot-0.2.0.bin", 0)

	publish(10, "0.2.0")
	file = ci.image("0.2.0", 50_000)
	sync("", 1)
	sync("", 1) // it is there
	v := app.versions()["0.2.0"]
	if v.SHA256 != sha(file) || v.Notes != "Quieter blade" || v.UploadedBy != "GitHub" {
		t.Fatalf("%+v", v)
	}

	// Files that are no good are downloaded one time.
	publish(20, "0.3.0")
	sync("the image has the version 0.2.0", 2)
	sync("", 2)
	publish(30, "0.3.0")
	file = bytes.Clone(ci.image("0.3.0", 50_000))
	file[9000]++
	sync("damaged", 3)
	sync("", 3)
	publish(40, "0.3.0")
	file = ci.image("0.3.0", transfer.MaxFirmwareBytes+1)
	sync("too large", 4)
	sync("", 4)
	publish(50, "0.3.0")
	file = ci.image("0.3.0", 50_000)
	sync("", 5)
	eq(t, len(app.versions()), 2)
	github.Close()
	sync("refused", 5)
}
