//go:build integration

// The browser test of the driving screen (web/e2e/drive.e2e.ts) against the
// real server and the real devsim: the same steps that `bun run e2e` does with
// its simulated server. It needs Bun and Chrome.
//
// Covers: mower

package integration

import (
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestDrivingScreenInABrowser(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil && os.Getenv("CI") == "" {
		t.Skip("bun is not installed")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close()
	app := startAppOptions(t, newDatabase(t), appOptions{env: map[string]string{
		"ALLOWED_ORIGINS": origin + ",http://localhost:" + port,
	}})
	control := startDevsimNamed(t, app, "mower-01")
	cmd := exec.Command(bun, "run", "e2e")
	cmd.Dir = "../../web"
	cmd.Env = append(os.Environ(), "E2E_SERVER="+app.base, "E2E_DEVSIM="+control, "E2E_PORT="+port,
		"E2E_USER="+user, "E2E_PASSWORD="+password)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), " 0 fail") {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Logf("%s", out)
}
