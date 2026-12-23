package main

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"testing"
	"time"
)

func TestCAMakesWhatTheServerNeeds(t *testing.T) {
	dir := t.TempDir()
	if err := makeCA(dir, []string{"mower-01"}); err != nil {
		t.Fatal(err)
	}
	pair := func(cert, key string) keyPair {
		p, err := readPair(filepath.Join(dir, cert), filepath.Join(dir, key))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	root, issuing := pair("root.pem", "root.key"), pair("device-ca/issuing.pem", "device-ca/issuing.key.pem")
	link := pair("direct-certs/mower-01/fullchain.pem", "direct-certs/mower-01/privkey.pem")
	for _, c := range []*x509.Certificate{issuing.cert, link.cert} {
		if err := c.CheckSignatureFrom(root.cert); err != nil {
			t.Error(err)
		}
	}
	if s := issuing.cert.Subject.String(); s != "CN=RMX Server Issuing CA" || !issuing.cert.MaxPathLenZero {
		t.Errorf("signing certificate %q", s)
	}
	if err := link.cert.VerifyHostname("mower-01.direct.rmx.lt"); err != nil {
		t.Error(err)
	}
	// A second run keeps the files, so the server and the mowers keep working.
	if err := makeCA(dir, []string{"mower-01", "mower-02"}); err != nil {
		t.Fatal(err)
	}
	if !pair("root.pem", "root.key").cert.Equal(root.cert) || !pair("direct-certs/mower-01/fullchain.pem", "direct-certs/mower-01/privkey.pem").cert.Equal(link.cert) {
		t.Error("a file changed")
	}
	pair("direct-certs/mower-02/fullchain.pem", "direct-certs/mower-02/privkey.pem")
}

// fakeServer plays §18 of the server: it approves every code at once.
type fakeServer struct {
	*httptest.Server
	dir       string
	asked     atomic.Int32
	loginName atomic.Value // the name in the login certificate
	csr       *x509.CertificateRequest
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{dir: t.TempDir()}
	f.loginName.Store("mower-01")
	if err := makeCA(f.dir, []string{"mower-01"}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/mower-codes", func(w http.ResponseWriter, r *http.Request) {
		var b struct{ CSR string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		block, _ := pem.Decode([]byte(b.CSR))
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil || csr.CheckSignature() != nil || r.Header.Get("Origin") != "http://app" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.csr = csr
		f.asked.Add(1)
		_, _ = io.WriteString(w, `{"device_code":"secret","user_code":"WDJB-MJHT","link":"http://app/approve#WDJB-MJHT","expires_in":900,"interval":5}`)
	})
	mux.HandleFunc("POST /api/mower-codes/collect", func(w http.ResponseWriter, _ *http.Request) {
		issuing, err := readPair(filepath.Join(f.dir, "device-ca/issuing.pem"), filepath.Join(f.dir, "device-ca/issuing.key.pem"))
		if err != nil {
			t.Error(err)
			return
		}
		tmpl := certTemplate(f.loginName.Load().(string))
		tmpl.NotAfter = time.Now().Add(time.Hour)
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, issuing.cert, f.csr.PublicKey, issuing.key)
		chain, _ := os.ReadFile(filepath.Join(f.dir, "direct-certs/mower-01/fullchain.pem"))
		key, _ := os.ReadFile(filepath.Join(f.dir, "direct-certs/mower-01/privkey.pem"))
		_ = json.NewEncoder(w).Encode(map[string]string{"name": "mower-01", "login_cert": pemText("CERTIFICATE", der), "link_cert": string(chain) + string(key)})
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

type started struct {
	name      string
	certUntil int64
}

type testMower struct {
	t      *testing.T
	e      *enroller
	page   *httptest.Server
	starts chan started
}

func startEnroller(t *testing.T, f *fakeServer, file string) *testMower {
	m := &testMower{t: t, starts: make(chan started, 4)}
	m.e = newEnroller(f.URL, "http://app", file, func(ctx context.Context, name string, certUntil int64) {
		m.starts <- started{name, certUntil}
		<-ctx.Done()
	})
	m.page = httptest.NewServer(m.e.page())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.e.run(ctx) }()
	t.Cleanup(func() { cancel(); <-done; m.page.Close() })
	return m
}

var stateRe = regexp.MustCompile(`data-state="([^"]+)"`)

// load opens the page, as a person does, and returns its state.
func (m *testMower) load() string {
	m.t.Helper()
	res, err := http.Get(m.page.URL)
	if err != nil {
		m.t.Fatal(err)
	}
	defer res.Body.Close()
	text, _ := io.ReadAll(res.Body)
	return stateRe.FindStringSubmatch(string(text))[1]
}

func (m *testMower) waitState(want string) {
	m.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if m.load() == want {
			return
		}
	}
	m.t.Fatalf("the page did not say %q", want)
}

func (m *testMower) waitStart() started {
	m.t.Helper()
	select {
	case s := <-m.starts:
		return s
	case <-time.After(5 * time.Second):
		m.t.Fatal("the mower did not start")
		return started{}
	}
}

func TestEnroll(t *testing.T) {
	f, file := newFakeServer(t), filepath.Join(t.TempDir(), "certs.json")
	m := startEnroller(t, f, file)
	time.Sleep(500 * time.Millisecond)
	if n := f.asked.Load(); n != 0 {
		t.Fatalf("asked %d times while the page was closed", n)
	}
	m.waitState("done")
	link, _ := readPair(filepath.Join(f.dir, "direct-certs/mower-01/fullchain.pem"), filepath.Join(f.dir, "direct-certs/mower-01/privkey.pem"))
	if s := m.waitStart(); s != (started{"mower-01", link.cert.NotAfter.Unix()}) {
		t.Fatalf("started %+v", s)
	}

	// The certificates end: it asks again, with the page open.
	if _, err := http.Post(m.page.URL+"/expire", "", nil); err != nil {
		t.Fatal(err)
	}
	m.waitState("done")
	m.waitStart()
	if n := f.asked.Load(); n != 2 {
		t.Fatalf("asked %d times", n)
	}

	// After a restart it has them still.
	again := startEnroller(t, f, file)
	again.waitStart()
	if s := again.load(); s != "done" || f.asked.Load() != 2 {
		t.Fatalf("after a restart: %s, asked %d times", s, f.asked.Load())
	}
}

func TestEnrollRefusesWrongCertificates(t *testing.T) {
	f := newFakeServer(t)
	f.loginName.Store("mower-02")
	m := startEnroller(t, f, "")
	m.waitState("failed")
	m.e.mu.Lock()
	stored := m.e.have != nil
	m.e.mu.Unlock()
	if stored {
		t.Fatal("stored them")
	}
	f.loginName.Store("mower-01")
	m.waitState("done") // the next load of the page starts a new try
}

func TestStateHasTheEndOfTheCertificate(t *testing.T) {
	end := int64(1785492000)
	r := newRig(t, func(c *simConfig) { c.certUntil = &end }).online()
	if got := r.apState()["cert_until"]; got != float64(end) {
		t.Fatal(got)
	}
}
