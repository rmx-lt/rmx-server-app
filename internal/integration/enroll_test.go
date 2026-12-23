//go:build integration

// Certificates by one-time code: a mower asks without a login, a person
// approves, and a real Mosquitto with the settings of the VPS (port 8884: TLS,
// client certificates, revocation list) accepts what the mower collected.
//
// Covers: mower
package integration

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/db"
)

// testCA is the root on the PC, and the folders that the infra stack gives the app.
type testCA struct {
	t      *testing.T
	key    *ecdsa.PrivateKey
	cert   *x509.Certificate
	dir    string // DEVICE_CA_DIR
	links  string // DIRECT_CERT_DIR
	root   string // DEVICE_ROOT_CERT
	serial int64
}

func ecKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func pemText(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	c := &testCA{t: t, key: ecKey(t), dir: t.TempDir(), links: t.TempDir(), root: filepath.Join(t.TempDir(), "root.pem"), serial: 1}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(20, 0, 0),
		IsCA: true, BasicConstraintsValid: true, MaxPathLen: 1, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &c.key.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	c.cert, _ = x509.ParseCertificate(der)
	writeFile(t, c.root, pemText("CERTIFICATE", der))
	return c
}

func (c *testCA) sign(tmpl *x509.Certificate, pub any) []byte {
	c.t.Helper()
	c.serial++
	tmpl.SerialNumber, tmpl.NotBefore, tmpl.BasicConstraintsValid = big.NewInt(c.serial), time.Now().Add(-time.Minute), true
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, pub, c.key)
	if err != nil {
		c.t.Fatal(err)
	}
	return der
}

// link puts a certificate for <name>.direct.rmx.lt where the infra stack puts it.
func (c *testCA) link(name string, until time.Time) {
	c.t.Helper()
	key := ecKey(c.t)
	der := c.sign(&x509.Certificate{DNSNames: []string{name + ".direct.rmx.lt"}, NotAfter: until}, &key.PublicKey)
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	writeFile(c.t, filepath.Join(c.links, name, "fullchain.pem"), pemText("CERTIFICATE", der))
	writeFile(c.t, filepath.Join(c.links, name, "privkey.pem"), pemText("PRIVATE KEY", keyDER))
}

func (c *testCA) env(more map[string]string) appOptions {
	env := map[string]string{"DEVICE_CA_DIR": c.dir, "DEVICE_ROOT_CERT": c.root, "DIRECT_CERT_DIR": c.links}
	for k, v := range more {
		env[k] = v
	}
	return appOptions{env: env}
}

// setup downloads the request of the server, signs it and uploads the certificate.
func (c *testCA) setup(a *testApp) {
	c.t.Helper()
	status, _, text := a.req(a.http, "GET", "/api/device-ca/request", nil)
	eq(c.t, status, 200)
	block, _ := pem.Decode(text)
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		c.t.Fatal(err)
	}
	der := c.sign(&x509.Certificate{
		Subject: req.Subject, NotAfter: time.Now().AddDate(15, 0, 0), IsCA: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}, req.PublicKey)
	status, body := a.putPEM(pemText("CERTIFICATE", der))
	if status != 200 || decode[api.DeviceCACertificate](c.t, body).Subject != "CN=RMX Server Issuing CA" {
		c.t.Fatalf("%d %s", status, body)
	}
}

func (a *testApp) putPEM(text string) (int, []byte) {
	a.t.Helper()
	req, _ := http.NewRequest("PUT", a.url("/api/device-ca/certificate"), strings.NewReader(text))
	res, err := a.http.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(res.Body)
	return res.StatusCode, b.Bytes()
}

// newMower is a mower without certificates: no login, but the Origin of the server.
type newMower struct {
	a    *testApp
	key  *ecdsa.PrivateKey
	http *http.Client
}

type mowerCode struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	Link       string `json:"link"`
	ExpiresIn  int    `json:"expires_in"`
	Interval   int    `json:"interval"`
}

type collected struct {
	State     string `json:"state"`
	Name      string `json:"name"`
	LoginCert string `json:"login_cert"`
	LinkCert  string `json:"link_cert"`
}

func (a *testApp) newMower() *newMower {
	return &newMower{a, ecKey(a.t), client("", origin)}
}

func (m *newMower) csr() string {
	m.a.t.Helper()
	// The names are ignored: the person chooses the name.
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "app"}, DNSNames: []string{"app.rmx.lt"},
	}, m.key)
	if err != nil {
		m.a.t.Fatal(err)
	}
	return pemText("CERTIFICATE REQUEST", der)
}

func (m *newMower) ask() mowerCode {
	m.a.t.Helper()
	status, h, body := m.a.req(m.http, "POST", "/api/mower-codes", map[string]string{"csr": m.csr()})
	if status != 200 || h.Get("Cache-Control") != "no-store" {
		m.a.t.Fatalf("%d %s", status, body)
	}
	return decode[mowerCode](m.a.t, body)
}

func (m *newMower) collect(c mowerCode) (int, collected) {
	m.a.t.Helper()
	status, h, body := m.a.req(m.http, "POST", "/api/mower-codes/collect", map[string]string{"device_code": c.DeviceCode})
	if h.Get("Cache-Control") != "no-store" || len(body) > 16384 {
		m.a.t.Fatal(h, len(body))
	}
	return status, decode[collected](m.a.t, body)
}

func (a *testApp) approve(code, name string) (int, api.MowerCodeStatus, api.ApiError) {
	a.t.Helper()
	status, _, body := a.req(a.http, "POST", "/api/mower-codes/approve", api.MowerCodeApproval{Code: code, Name: name})
	return status, decode[api.MowerCodeStatus](a.t, body), decode[api.ApiError](a.t, body)
}

func (a *testApp) lookup(code string) (int, api.MowerCodeStatus) {
	a.t.Helper()
	status, _, body := a.req(a.http, "POST", "/api/mower-codes/lookup", api.MowerCodeLookup{Code: code})
	return status, decode[api.MowerCodeStatus](a.t, body)
}

func (a *testApp) exec(sql string, args ...any) {
	a.t.Helper()
	if _, err := a.pool.Exec(context.Background(), sql, args...); err != nil {
		a.t.Fatal(err)
	}
}

// ---- The broker ---------------------------------------------------------------------------

// tlsBroker is a Mosquitto with the listener 8884 of the VPS, and 1883 for the app.
type tlsBroker struct {
	t           *testing.T
	dir, id     string
	plain, mtls string // host:port
	ca          *testCA
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func startTLSBroker(t *testing.T, ca *testCA) *tlsBroker {
	t.Helper()
	b := &tlsBroker{t: t, dir: t.TempDir(), ca: ca}
	key := ecKey(t)
	der := ca.sign(&x509.Certificate{DNSNames: []string{"mqtt.test"}, NotAfter: time.Now().AddDate(1, 0, 0)}, &key.PublicKey)
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	root, _ := os.ReadFile(ca.root)
	for name, text := range map[string]string{
		"server.pem": pemText("CERTIFICATE", der),
		"server.key": pemText("PRIVATE KEY", keyDER),
		"root.pem":   string(root),
		"acl":        "user app\ntopic readwrite mower/#\npattern readwrite mower/%u/#\npattern read mower/status/server\n",
		"mosquitto.conf": `allow_anonymous false
password_file /tmp/passwd
acl_file /b/acl
log_dest stdout
listener 1883
listener 8884
certfile /b/server.pem
keyfile /b/server.key
cafile /b/root.pem
crlfile /b/crl.pem
require_certificate true
use_identity_as_username true
use_username_as_clientid true
tls_version tlsv1.2
`,
	} {
		writeFile(t, filepath.Join(b.dir, name), text)
	}
	b.copyList()
	b.id = docker(t, "run", "-d", "--rm", "-p", "127.0.0.1::1883", "-p", "127.0.0.1::8884", "-v", b.dir+":/b:ro",
		"-e", "APP_PASSWORD="+os.Getenv("MQTT_PASSWORD"), "eclipse-mosquitto:2.1-alpine", "sh", "-c",
		`mosquitto_passwd -c -b /tmp/passwd app "$APP_PASSWORD" && chown mosquitto /tmp/passwd && exec mosquitto -c /b/mosquitto.conf`)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(docker(t, "logs", b.id))
		}
		docker(t, "rm", "-f", b.id)
	})
	port := func(p string) string { return strings.Split(docker(t, "port", b.id, p), "\n")[0] }
	b.plain, b.mtls = port("1883"), port("8884")
	eventually(t, "broker is up", func() bool {
		return strings.Contains(docker(t, "logs", b.id), "running")
	})
	return b
}

// copyList does what rmx-device-crl-sync does on the VPS: the list of the app
// goes to the broker.
func (b *tlsBroker) copyList() {
	b.t.Helper()
	list, err := os.ReadFile(filepath.Join(b.ca.dir, "crl.pem"))
	if err != nil {
		b.t.Fatal(err)
	}
	writeFile(b.t, filepath.Join(b.dir, "crl.pem"), string(list))
	if b.id != "" {
		docker(b.t, "kill", "-s", "HUP", b.id)
		time.Sleep(500 * time.Millisecond)
	}
}

// login connects as a mower with its login certificate.
func (b *tlsBroker) login(c collected, key *ecdsa.PrivateKey) (*paho.Client, error) {
	b.t.Helper()
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	pair, err := tls.X509KeyPair([]byte(c.LoginCert), []byte(pemText("PRIVATE KEY", keyDER)))
	if err != nil {
		b.t.Fatal("the login certificate does not fit the key of the mower: ", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(b.ca.cert)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: roots, ServerName: "mqtt.test"}}
	conn, err := d.DialContext(ctx, "tcp", b.mtls)
	if err != nil {
		return nil, err
	}
	// A tls.Conn is not safe for two writers, and the keep-alive writes too.
	m := paho.NewClient(paho.ClientConfig{Conn: packets.NewThreadSafeConn(conn), ClientID: c.Name})
	ack, err := m.Connect(ctx, &paho.Connect{ClientID: c.Name, KeepAlive: 30, CleanStart: true})
	if err != nil {
		conn.Close()
		return nil, err
	}
	if ack.ReasonCode != 0 {
		b.t.Fatal(ack.ReasonCode)
	}
	return m, nil
}

func (b *tlsBroker) publish(m *paho.Client, topic, payload string, retain bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_, err := m.Publish(ctx, &paho.Publish{Topic: topic, QoS: 1, Retain: retain, Payload: []byte(payload)})
	return err
}

// ---- Tests ----------------------------------------------------------------------------------

// logBuffer keeps every log line of the server.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Not parallel: it reads the log of the whole process.
func TestMowerGetsCertificatesThatTheBrokerAccepts(t *testing.T) {
	var logs logBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)
	defer func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	}()

	ca := newTestCA(t)
	linkEnd := time.Now().AddDate(0, 0, 60).Truncate(time.Second)
	ca.link("mower-01", linkEnd)
	pool := newDatabase(t)

	// The first server makes the key and the list; the broker needs the list to start.
	first := startAppOptions(t, pool, ca.env(nil))
	ca.setup(first)
	broker := startTLSBroker(t, ca)
	host, port, _ := net.SplitHostPort(broker.plain)
	first.shutdown()

	pool = newDatabase(t)
	a := startAppOptions(t, pool, ca.env(map[string]string{"MQTT_HOST": host, "MQTT_PORT": port, "MQTT_TOPIC_PREFIX": "mower"}))

	var secrets []string
	enroll := func(m *newMower) (mowerCode, collected) {
		t.Helper()
		code := m.ask()
		if len(code.DeviceCode) != 43 || len(code.UserCode) != 9 || code.Link != origin+"/approve#"+code.UserCode || code.ExpiresIn != 900 || code.Interval != 5 {
			t.Fatalf("%+v", code)
		}
		if status, c := m.collect(code); status != 202 || c.State != "waiting" {
			t.Fatal(status, c.State)
		}
		status, s := a.lookup(strings.ToLower(strings.ReplaceAll(code.UserCode, "-", " ")))
		if status != 200 || s.State != api.CodeWaiting || s.Name != nil || len(s.Names) != 1 || s.Names[0].Name != "mower-01" {
			t.Fatalf("%d %+v", status, s)
		}
		status, s, e := a.approve(code.UserCode, "mower-01")
		if status != 200 || s.State != api.CodeApproved || *s.Name != "mower-01" {
			t.Fatalf("%d %+v %+v", status, s, e)
		}
		status, c := m.collect(code)
		eq(t, status, 200)
		// A lost answer: the same again.
		status, again := m.collect(code)
		if status != 200 || again != c || c.Name != "mower-01" || len(c.LoginCert) > 4096 || len(c.LinkCert) > 8192 {
			t.Fatal(status, c.Name)
		}
		if _, err := tls.X509KeyPair([]byte(c.LinkCert), []byte(c.LinkCert)); err != nil {
			t.Fatal(err)
		}
		_, s = a.lookup(code.UserCode)
		eq(t, s.State, api.CodeCollected)
		keyDER, _ := x509.MarshalPKCS8PrivateKey(m.key)
		secrets = append(secrets, code.DeviceCode, code.UserCode, strings.ReplaceAll(code.UserCode, "-", ""),
			strings.Split(c.LinkCert, "\n")[1], strings.Split(pemText("PRIVATE KEY", keyDER), "\n")[1])
		return code, c
	}
	state := func(boot int, until time.Time) string {
		return fmt.Sprintf(`{"protocol":"0.6","boot":%d,"mode":"idle","cert_until":%d}`, boot, until.Unix())
	}
	revoked := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM mower_certs WHERE revoked_at IS NOT NULL").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// The first setup.
	one := a.newMower()
	code1, certs1 := enroll(one)
	m1, err := broker.login(certs1, one.key)
	if err != nil {
		t.Fatal("the broker refuses the new certificate: ", err)
	}
	if err := broker.publish(m1, "mower/mower-01/status", "online", true); err != nil {
		t.Fatal(err)
	}
	if err := broker.publish(m1, "mower/mower-02/status", "online", false); err == nil {
		t.Fatal("the mower can publish for another mower")
	}
	if err := broker.publish(m1, "mower/mower-01/state", state(1, linkEnd), true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the first certificate is in use", func() bool { _, s := a.lookup(code1.UserCode); return s.State == api.CodeInUse })
	eq(t, revoked(), 0)

	// The link certificate ended: the same name gets new certificates.
	newEnd := linkEnd.AddDate(0, 0, 30)
	ca.link("mower-01", newEnd)
	two := a.newMower()
	code2 := two.ask()
	if _, s := a.lookup(code2.UserCode); len(s.Names) != 1 || s.Names[0].CertUntil == nil {
		t.Fatalf("no warning that the name is in use: %+v", s.Names)
	}
	code2, certs2 := enroll(two)

	// The old certificate still works, also for a new login, until the mower uses the new one.
	if m1, err = broker.login(certs1, one.key); err != nil {
		t.Fatal("the old certificate is refused too early: ", err)
	}
	if err := broker.publish(m1, "mower/mower-01/status", "online", true); err != nil {
		t.Fatal(err)
	}
	if err := broker.publish(m1, "mower/mower-01/state", state(2, linkEnd), true); err != nil {
		t.Fatal(err)
	}
	a.waitDevice("mower-01", "the state after the login with the old one", func(d api.DeviceDetail) bool { return d.Boot != nil && *d.Boot == 2 })
	eq(t, revoked(), 0)

	m2, err := broker.login(certs2, two.key)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.publish(m2, "mower/mower-01/status", "online", true); err != nil {
		t.Fatal(err)
	}
	if err := broker.publish(m2, "mower/mower-01/state", state(3, newEnd), true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second certificate is in use", func() bool { _, s := a.lookup(code2.UserCode); return s.State == api.CodeInUse })
	eventually(t, "the first one is revoked", func() bool {
		text, _ := os.ReadFile(filepath.Join(ca.dir, "crl.pem"))
		block, _ := pem.Decode(text)
		if block == nil {
			return false
		}
		l, err := x509.ParseRevocationList(block.Bytes)
		return err == nil && len(l.RevokedCertificateEntries) == 1
	})
	eq(t, revoked(), 1)
	broker.copyList()
	if _, err := broker.login(certs1, one.key); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatal("the broker does not refuse the revoked certificate: ", err)
	}
	if _, err := broker.login(certs2, two.key); err != nil {
		t.Fatal("the new certificate is refused: ", err)
	}
	// The code of the revoked certificate gives nothing any more.
	if status, _ := one.collect(code1); status != 404 {
		t.Fatal(status)
	}

	// The record has who, when and what, and no secret; the log has no secret either.
	var name, by, serial string
	if err := pool.QueryRow(context.Background(), "SELECT name, approved_by, serial FROM mower_certs ORDER BY id DESC LIMIT 1").Scan(&name, &by, &serial); err != nil {
		t.Fatal(err)
	}
	eq(t, name+" "+by, "mower-01 "+user)
	a.shutdown()
	signingKey, err := os.ReadFile(filepath.Join(ca.dir, "issuing.key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	text := logs.String()
	if !strings.Contains(text, serial) {
		t.Fatal("the log was not captured")
	}
	for _, s := range append(secrets, strings.Split(string(signingKey), "\n")[1]) {
		if strings.Contains(text, s) {
			t.Error("a key or a code is in the log")
		}
	}
}

func TestMowerCodesThatAreRefused(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	ca.link("mower-01", time.Now().AddDate(0, 0, 60))
	ca.link("ended", time.Now().Add(-time.Second))
	a := startAppOptions(t, newDatabase(t), ca.env(nil))
	m := a.newMower()

	// The app without a login, and a mower without the Origin header.
	other := client("", origin)
	for _, p := range []string{"lookup", "approve"} {
		eq(t, a.status(other, "POST", "/api/mower-codes/"+p, map[string]string{"code": "x"}), 401)
	}
	eq(t, a.status(other, "GET", "/api/device-ca/request", nil), 401)
	eq(t, a.status(other, "PUT", "/api/device-ca/certificate", "x"), 401)
	eq(t, a.status(a.anon, "POST", "/api/mower-codes", map[string]string{"csr": m.csr()}), 403)

	// Requests that are not usable.
	for _, body := range []any{"x", map[string]string{}, map[string]string{"csr": ""}, map[string]string{"csr": m.csr() + m.csr()}, map[string]string{"csr": strings.Repeat("x", 20000)}} {
		eq(t, a.status(other, "POST", "/api/mower-codes", body), 400)
	}
	for _, code := range []string{"", "x", strings.Repeat("A", 42), strings.Repeat("A", 44)} {
		status, _ := m.collect(mowerCode{DeviceCode: code})
		eq(t, status, 400)
	}
	status, _ := m.collect(mowerCode{DeviceCode: strings.Repeat("A", 43)})
	eq(t, status, 404)

	// Before the root signed the key: the person sees why, and the code stays valid.
	code := m.ask()
	status, _, e := a.approve(code.UserCode, "mower-01")
	if status != 409 || !strings.Contains(e.Message, "signing certificate") {
		t.Fatal(status, e)
	}
	ca.setup(a)

	for name, want := range map[string]int{"": 400, "Mower-01": 400, "app": 400, "events": 400, "status": 400, "../x": 400, "mower-02": 409, "ended": 409} {
		status, _, e := a.approve(code.UserCode, name)
		if status != want {
			t.Errorf("%q: %d %s", name, status, e.Message)
		}
		if name == "mower-02" && !strings.Contains(e.Message, "direct_mowers") {
			t.Error("the answer does not say what is missing: ", e.Message)
		}
	}
	if status, c := m.collect(code); status != 202 {
		t.Fatal("the code did not stay valid", status, c.State)
	}

	// A wrong code, and a new code of the same key ends the older one.
	status, _, _ = a.approve("BBBB-BBBB", "mower-01")
	eq(t, status, 404)
	newer := m.ask()
	status, _, _ = a.approve(code.UserCode, "mower-01")
	eq(t, status, 404)
	status, _ = m.collect(code)
	eq(t, status, 404)

	// Two approvals at the same time: one works.
	var wg sync.WaitGroup
	results := make([]int, 8)
	for i := range results {
		wg.Go(func() {
			body, _ := json.Marshal(api.MowerCodeApproval{Code: newer.UserCode, Name: "mower-01"})
			res, err := a.http.Post(a.url("/api/mower-codes/approve"), "application/json", bytes.NewReader(body))
			if err == nil {
				res.Body.Close()
				results[i] = res.StatusCode
			}
		})
	}
	wg.Wait()
	good := 0
	for _, s := range results {
		if s == 200 {
			good++
		} else if s != 409 {
			t.Error("status", s)
		}
	}
	eq(t, good, 1)
	eq(t, count(t, a.pool, "mower_certs"), 1)
	status, _, _ = a.approve(newer.UserCode, "mower-01") // used
	eq(t, status, 409)
	status, _ = m.collect(newer)
	eq(t, status, 200)

	// 15 minutes after the approval, the certificates are gone.
	a.exec("UPDATE mower_codes SET ends_at = now() - interval '1 second'")
	status, _ = m.collect(newer)
	eq(t, status, 404)

	// An old code.
	old := m.ask()
	a.exec("UPDATE mower_codes SET ends_at = now() - interval '1 second'")
	status, _, _ = a.approve(old.UserCode, "mower-01")
	eq(t, status, 404)
	status, _ = m.collect(old)
	eq(t, status, 404)

	// Two requests of one key at the same time: one code is left.
	csr := m.csr()
	for range 4 {
		wg.Go(func() { a.status(m.http, "POST", "/api/mower-codes", map[string]string{"csr": csr}) })
	}
	wg.Wait()
	eq(t, count(t, a.pool, "mower_codes"), 1)
}

// The broker keeps the last "online" and the last state of a mower. After a
// restart of the server they are no proof of a login with the new certificate.
func TestStoredOnlineIsNoLogin(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	end := time.Now().AddDate(0, 0, 60)
	ca.link("mower-01", end)
	prefix := "mower/it-" + randomHex(8)
	opts := ca.env(map[string]string{"MQTT_TOPIC_PREFIX": prefix})
	pool := newDatabase(t)
	url := pool.Config().ConnString()
	a := startAppOptions(t, pool, opts)
	ca.setup(a)
	m := a.newMower()
	code := m.ask()
	status, _, _ := a.approve(code.UserCode, "mower-01")
	eq(t, status, 200)
	status, _ = m.collect(code)
	eq(t, status, 200)
	a.shutdown()

	d := a.mqttConnect()
	publish := func(suffix, payload string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		if _, err := d.cm.Publish(ctx, &paho.Publish{Topic: prefix + "/mower-01/" + suffix, QoS: 1, Retain: true, Payload: []byte(payload)}); err != nil {
			t.Fatal(err)
		}
	}
	login := func(boot int) {
		publish("status", "online")
		publish("state", fmt.Sprintf(`{"boot":%d,"cert_until":%d}`, boot, end.Unix()))
	}
	defer publish("status", "")
	defer publish("state", "")
	login(1)

	pool, err := db.Connect(context.Background(), url, 5)
	if err != nil {
		t.Fatal(err)
	}
	opts.sameDatabase = true
	a = startAppOptions(t, pool, opts)
	a.waitDevice("mower-01", "the stored state", func(d api.DeviceDetail) bool { return d.Boot != nil })
	_, s := a.lookup(code.UserCode)
	eq(t, s.State, api.CodeCollected)
	login(2)
	eventually(t, "the live login", func() bool { _, s := a.lookup(code.UserCode); return s.State == api.CodeInUse })
}

func TestWithoutASigningKeyNothingIsApproved(t *testing.T) {
	t.Parallel()
	a := startApp(t, newDatabase(t))
	eq(t, a.status(a.http, "GET", "/api/device-ca/request", nil), 409)
	code := a.newMower().ask()
	status, _, e := a.approve(code.UserCode, "mower-01")
	if status != 409 || !strings.Contains(e.Message, "DEVICE_CA_DIR") {
		t.Fatal(status, e)
	}
}

func TestMowerCodeLimits(t *testing.T) {
	t.Parallel()
	a := startApp(t, newDatabase(t))
	m := a.newMower()
	csr := map[string]string{"csr": m.csr()}
	good := m.ask()

	// Asking: 20 at once for each address, this one included.
	ask := func(ip string) (int, string) {
		status, h, _ := a.req(m.http, "POST", "/api/mower-codes", csr, "X-Forwarded-For", ip)
		return status, h.Get("Retry-After")
	}
	limited := 0
	for range 25 {
		if status, after := ask("192.0.2.1"); status == 429 && after != "" {
			limited++
		}
	}
	if limited < 4 || limited > 5 {
		t.Fatal("limited", limited)
	}
	status, _ := ask("192.0.2.2")
	eq(t, status, 200)

	// Guessing: 10 wrong codes of a person are free, also when they come at
	// once and from many addresses. Then a right code has to wait too.
	good = m.ask()
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[int]int{}
	for i := range 30 {
		wg.Go(func() {
			status, h, _ := a.req(a.http, "POST", "/api/mower-codes/lookup", api.MowerCodeLookup{Code: "BBBBBBBB"},
				"X-Forwarded-For", fmt.Sprintf("192.0.2.%d", i+10))
			mu.Lock()
			defer mu.Unlock()
			got[status]++
			if status == 429 && h.Get("Retry-After") == "" {
				t.Error("429 without Retry-After")
			}
		})
	}
	wg.Wait()
	// 11, and one more for each second that a slow computer needs.
	if got[404] < 11 || got[404] > 14 || got[404]+got[429] != 30 {
		t.Fatal(got)
	}
	status, _, _ = a.approve(good.UserCode, "mower-01")
	eq(t, status, 429)
	// The mower itself is not slowed down by that.
	status, _ = m.collect(good)
	eq(t, status, 202)
}
