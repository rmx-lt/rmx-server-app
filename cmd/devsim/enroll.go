package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// devsim enroll: a mower that gets its name and its certificates with a
// one-time code (wiki Mower-Protocol §18), from the local rmx-server. After
// that it runs as the simulated mower with that name. The local broker has no
// TLS, so the login itself still uses the password of test-device.
//
// It is apart from the rest of the simulator: it only starts and stops it.

// openFor: the page counts as open this long after a load (§18.5).
const openFor = 15 * time.Second

// certificates are what the mower stores (§18.4). LoginCert fits Key, and
// LinkCert has its own key.
type certificates struct {
	Name      string `json:"name"`
	LoginCert string `json:"login_cert"`
	LinkCert  string `json:"link_cert"`
	Key       string `json:"key"`
}

type enroller struct {
	server, origin string
	file           string // "": in memory
	http           *http.Client
	// start runs the simulated mower with these certificates until ctx ends.
	start func(ctx context.Context, name string, certUntil int64)

	mu     sync.Mutex
	key    *ecdsa.PrivateKey
	have   *certificates
	ended  bool   // the stored ones count as ended (POST /expire)
	device string // the device code; "" without a code
	code   string
	link   string
	until  time.Time // when the code ends
	failed string    // what went wrong; the next load of the page tries again
	noNet  bool
	loaded time.Time
}

func enroll(b broker, args []string) int {
	fs := flag.NewFlagSet("devsim enroll", flag.ContinueOnError)
	server := fs.String("server", "http://127.0.0.1:8080", "address of the local rmx-server")
	origin := fs.String("origin", "http://localhost:3000", "address of the app, one of ALLOWED_ORIGINS; the link on the page starts with it")
	page := fs.String("page", "127.0.0.1:18092", "address of the page of the mower (http://192.168.4.1/ on the real one)")
	file := fs.String("certs", ".dev/devsim-certs.json", "file for the certificates (\"-\" keeps them in memory)")
	if fs.Parse(args) != nil {
		return 2
	}
	if *file == "-" {
		*file = ""
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	e := newEnroller(*server, *origin, *file, func(ctx context.Context, name string, certUntil int64) {
		cfg := simConfig{prefix: b.prefix, name: name, version: "0.0.0-sim", statePath: ".dev/devsim-" + name + ".json", certUntil: &certUntil}
		if err := simulate(ctx, b, cfg, "", nil); err != nil {
			slog.Error("devsim", "error", err)
		}
	})
	srv := &http.Server{Addr: *page, Handler: e.page(), ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("the page of the mower is not available", "error", err)
			stop()
		}
	}()
	fmt.Printf("The page of the mower: http://%s/\nEnd its certificates:  curl -X POST http://%s/expire\n", *page, *page)
	e.run(ctx)
	return 0
}

func newEnroller(server, origin, file string, start func(context.Context, string, int64)) *enroller {
	e := &enroller{server: server, origin: origin, file: file, start: start, http: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if text, err := os.ReadFile(file); err == nil && file != "" {
		var c certificates
		if json.Unmarshal(text, &c) == nil {
			e.have = &c
		}
	}
	return e
}

// run asks, collects and starts the mower until ctx ends.
func (e *enroller) run(ctx context.Context) {
	stop := func() {}
	defer func() { stop() }()
	var running *certificates
	backoff := time.Duration(0)
	for ctx.Err() == nil {
		e.mu.Lock()
		have, needs := e.have, e.needs(time.Now())
		wants := needs && e.failed == "" && (e.device != "" || time.Since(e.loaded) < openFor)
		e.mu.Unlock()

		if have != nil && have != running && !needs {
			stop() // the old connection ends, and the new one uses the new certificates
			stop, running = e.startMower(ctx, *have), have
		}
		wait := 200 * time.Millisecond
		if wants {
			var again time.Duration
			var err error
			if e.device == "" {
				err = e.ask(ctx)
			} else if again, err = e.collect(ctx); err == nil {
				wait = again
			}
			var busy tooMany
			switch {
			case errors.As(err, &busy):
				wait = busy.wait
			case err != nil: // §18.2: 5 s, doubled up to 60 s
				backoff = min(max(5*time.Second, 2*backoff), time.Minute)
				wait = backoff
				slog.Warn("no answer from the server", "error", err, "again_in", wait)
			default:
				backoff = 0
			}
			e.mu.Lock()
			e.noNet = err != nil && !errors.As(err, &busy)
			e.mu.Unlock()
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

func (e *enroller) startMower(ctx context.Context, c certificates) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	leaf, _ := certificate(c.LinkCert)
	slog.Info("the mower starts", "name", c.Name, "cert_until", leaf.NotAfter)
	go func() { defer close(done); e.start(ctx, c.Name, leaf.NotAfter.Unix()) }()
	return func() { cancel(); <-done }
}

// needs: a certificate is missing or ended (§18.1). Call it with the lock.
func (e *enroller) needs(now time.Time) bool {
	return e.have == nil || e.ended || e.have.check(now) != nil
}

type tooMany struct{ wait time.Duration }

func (t tooMany) Error() string { return "too many requests" }

// post sends a request of §18.2. A status that the caller must handle is no error.
func (e *enroller) post(ctx context.Context, path string, body, answer any) (int, error) {
	text, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.server+path, bytes.NewReader(text))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", e.origin)
	res, err := e.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16384))
	if err != nil {
		return 0, err
	}
	switch res.StatusCode {
	case http.StatusOK, http.StatusAccepted:
		return res.StatusCode, json.Unmarshal(data, answer)
	case http.StatusBadRequest, http.StatusNotFound:
		return res.StatusCode, nil
	case http.StatusTooManyRequests:
		secs, _ := strconv.Atoi(res.Header.Get("Retry-After"))
		return 0, tooMany{time.Duration(max(secs, 1)) * time.Second}
	}
	return 0, fmt.Errorf("%s: %s", path, res.Status)
}

func (e *enroller) ask(ctx context.Context) error {
	if e.key == nil {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return err
		}
		e.key = key
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{SignatureAlgorithm: x509.ECDSAWithSHA256}, e.key)
	if err != nil {
		return err
	}
	var a struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		Link       string `json:"link"`
		ExpiresIn  int    `json:"expires_in"`
	}
	status, err := e.post(ctx, "/api/mower-codes", map[string]string{"csr": pemText("CERTIFICATE REQUEST", der)}, &a)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if status != http.StatusOK {
		e.failed = "The server refused the request."
		return nil
	}
	e.device, e.code, e.link, e.until = a.DeviceCode, a.UserCode, a.Link, time.Now().Add(time.Duration(a.ExpiresIn)*time.Second)
	return nil
}

// collect asks for the certificates (§18.4) and says when to ask again.
func (e *enroller) collect(ctx context.Context) (time.Duration, error) {
	var c certificates
	status, err := e.post(ctx, "/api/mower-codes/collect", map[string]string{"device_code": e.device}, &c)
	if err != nil {
		return 0, err
	}
	if status == http.StatusAccepted {
		return 5 * time.Second, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.device, e.code, e.link = "", "", ""
	switch status {
	case http.StatusBadRequest:
		e.failed = "The server refused the request."
	case http.StatusOK:
		der, err := x509.MarshalPKCS8PrivateKey(e.key)
		if err != nil {
			return 0, err
		}
		c.Key = pemText("PRIVATE KEY", der)
		if err := c.check(time.Now()); err != nil {
			slog.Error("the certificates are not usable", "error", err)
			e.failed = "The certificates from the server are not usable."
			return 0, nil
		}
		if e.file != "" {
			text, _ := json.MarshalIndent(c, "", "  ")
			if err := errors.Join(os.MkdirAll(filepath.Dir(e.file), 0o755), os.WriteFile(e.file, text, 0o600)); err != nil {
				return 0, err
			}
		}
		e.have, e.ended, e.key = &c, false, nil
	}
	return 0, nil
}

// certificate is the first certificate in a PEM text.
func certificate(text string) (*x509.Certificate, error) {
	rest := []byte(text)
	for {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			return nil, errors.New("no certificate")
		} else if block.Type == "CERTIFICATE" {
			return x509.ParseCertificate(block.Bytes)
		}
	}
}

// check does the checks of §18.4 before the mower stores the certificates.
func (c certificates) check(now time.Time) error {
	login, err := certificate(c.LoginCert)
	if err != nil {
		return fmt.Errorf("login certificate: %w", err)
	}
	if _, err := tls.X509KeyPair([]byte(c.LoginCert), []byte(c.Key)); err != nil {
		return errors.New("the login certificate does not fit the key")
	}
	if c.Name == "" || login.Subject.CommonName != c.Name {
		return errors.New("the login certificate has another name")
	}
	link, err := certificate(c.LinkCert)
	if err != nil {
		return fmt.Errorf("link certificate: %w", err)
	}
	if _, err := tls.X509KeyPair([]byte(c.LinkCert), []byte(c.LinkCert)); err != nil {
		return errors.New("the link certificate does not fit its key")
	}
	if err := link.VerifyHostname(c.Name + ".direct.rmx.lt"); err != nil {
		return err
	}
	if now.After(login.NotAfter) || now.After(link.NotAfter) {
		return errors.New("a certificate ended")
	}
	return nil
}

// ---- The page of the mower (§18.5) --------------------------------------------------

var pageHTML = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
{{if ne .State "failed"}}<meta http-equiv="refresh" content="5">{{end}}<title>Mower</title></head>
<body style="font: 18px sans-serif; margin: 2em; max-width: 30em" data-state="{{.State}}">
<h1>Mower (simulated)</h1>
{{if .NoNet}}<p>The mower has no internet, or the server does not answer. It tries again.</p>
{{else if eq .State "no internet"}}<p>The mower asks the server for a code.</p>{{end}}
{{if eq .State "waiting"}}<p>Code: <b id="code" style="font-size: 1.6em">{{.Code}}</b></p>
<p><a href="{{.Link}}">Open the app with this code</a></p><p>The code is valid for {{.Minutes}} more minutes.</p>{{end}}
{{if eq .State "done"}}<p>This is <b>{{.Name}}</b>. The app can connect now.</p>{{end}}
{{if eq .State "failed"}}<p>{{.Failed}} Open this page again to start a new try.</p>{{end}}
</body></html>`))

func (e *enroller) page() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		e.mu.Lock()
		now := time.Now()
		v := struct {
			State, Code, Link, Name, Failed string
			Minutes                         int
			NoNet                           bool
		}{State: "no internet", Code: e.code, Link: e.link, Failed: e.failed, Minutes: int(e.until.Sub(now).Minutes()) + 1, NoNet: e.noNet}
		switch {
		case e.failed != "":
			v.State = "failed"
			e.failed = "" // the next load comes from a person and starts a new try
			e.loaded = time.Time{}
		case !e.needs(now):
			v.State, v.Name = "done", e.have.Name
		default:
			e.loaded = now
			if e.device != "" && now.Before(e.until) {
				v.State = "waiting"
			}
		}
		e.mu.Unlock()
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = pageHTML.Execute(w, v)
	})
	// Only here, not on the mower: the certificates count as ended.
	mux.HandleFunc("POST /expire", func(w http.ResponseWriter, _ *http.Request) {
		e.mu.Lock()
		e.ended = true
		e.mu.Unlock()
		fmt.Fprintln(w, "ended")
	})
	return mux
}
