package mower

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/db"
	"github.com/rmx-lt/rmx-server-app/internal/deviceca"
	"github.com/rmx-lt/rmx-server-app/internal/ratelimit"
)

// Certificates by one-time code (wiki Mower-Protocol §18, wiki Server-App
// "Certificates by one-time code"). A mower asks for a code without a login, a
// logged-in person approves it and chooses the name, and the mower collects.
// No code and no key goes into a log or an error.

const (
	// codeValidity is how long a person can approve a code.
	codeValidity = 15 * time.Minute
	// collectValidity is how long after the approval the mower gets its certificates.
	collectValidity = 15 * time.Minute
	collectInterval = 5 * time.Second
	// maxCodes limits what requests without a login can store.
	maxCodes = 10_000
	// maintainEvery is how often old codes go and the revocation list is looked at.
	maintainEvery = 10 * time.Minute

	codeLetters = "BCDFGHJKLMNPQRSTVWXZ"
	codeLength  = 8
	// maxLinkCert is the size limit of link_cert (§18.4).
	maxLinkCert = 8192
	linkDomain  = ".direct.rmx.lt"
)

// Wrong codes of a logged-in person: the wait is short, because a typing
// error is normal. With 20^8 codes, guessing has no chance at this speed.
var (
	wrongPerUser = ratelimit.Policy{FreeFailures: 10, FirstDelay: time.Second, MaxDelay: 15 * time.Minute, ForgetAfter: time.Hour}
	wrongPerAddr = ratelimit.Policy{FreeFailures: 30, FirstDelay: time.Second, MaxDelay: 15 * time.Minute, ForgetAfter: time.Hour}
)

// enrolling holds what the one-time codes need besides the database.
type enrolling struct {
	ca *deviceca.CA

	mu sync.Mutex // protects asks and collects
	// Many mowers can share one address of the mobile network, so these are
	// budgets that refill, not a growing wait.
	asks, collects *ratelimit.Budget

	// guess is held from the look at the limits until the result of the
	// look-up is counted, so requests at the same time get no extra tries.
	guess          sync.Mutex
	byUser, byAddr *ratelimit.Backoff
}

func (e *enrolling) init() {
	e.asks = ratelimit.NewBudget(20, 10*time.Second)
	e.collects = ratelimit.NewBudget(60, 200*time.Millisecond)
	e.byUser, e.byAddr = ratelimit.NewBackoff(wrongPerUser), ratelimit.NewBackoff(wrongPerAddr)
}

// SetDeviceCA sets what signs the login certificates. Without it (nil), no
// code can be approved. Call it before Run.
func (s *Service) SetDeviceCA(ca *deviceca.CA) { s.enroll.ca = ca }

var errNoCA = apperr.Conflict("this server does not sign mower certificates: DEVICE_CA_DIR is not set, or its files are not usable (see the server log)")

// ---- The mower's side (no login) -------------------------------------------------------

func (s *Service) budget(b *ratelimit.Budget, addr netip.Addr) error {
	s.enroll.mu.Lock()
	defer s.enroll.mu.Unlock()
	if wait := b.Take(ratelimit.AddrKey(addr), s.now()); wait > 0 {
		return apperr.TooManyRequests(ratelimit.Wait(wait))
	}
	return nil
}

// askCode makes a code for the key of a certificate request. The older code of
// the same key ends.
func (s *Service) askCode(ctx context.Context, csr string) (device, user string, err error) {
	key, err := deviceca.ParseRequest(csr)
	if err != nil {
		return "", "", rejected(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return "", "", apperr.Internal(err)
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", "", apperr.Internal(err)
	}
	device, user = base64.RawURLEncoding.EncodeToString(secret), newUserCode()
	now := s.now()
	if err := deleteOldCodes(ctx, s.pool, now); err != nil {
		return "", "", apperr.DB(err)
	}
	stored, err := saveCode(ctx, s.pool, spki, hashCode(device), user, now.Add(codeValidity), maxCodes)
	if err != nil {
		return "", "", apperr.DB(err)
	}
	if !stored {
		slog.Warn("too many open codes of mowers", "limit", maxCodes)
		return "", "", apperr.TooManyRequests(60)
	}
	return device, user, nil
}

// newUserCode draws the letters without a bias: bytes past the last whole
// multiple of the alphabet are thrown away.
func newUserCode() string {
	out := make([]byte, 0, codeLength)
	b := make([]byte, 1)
	for len(out) < codeLength {
		_, _ = rand.Read(b) // never fails (crypto/rand)
		if n := int(b[0]); n < 256/len(codeLetters)*len(codeLetters) {
			out = append(out, codeLetters[n%len(codeLetters)])
		}
	}
	return string(out)
}

func hashCode(device string) []byte {
	sum := sha256.Sum256([]byte(device))
	return sum[:]
}

var errCodeEnded = apperr.NotFound("this code is not valid any more")

// collect returns the certificates of an approved code, or ok=false while
// nobody approved it.
func (s *Service) collect(ctx context.Context, device string) (out mowerCertificates, ok bool, err error) {
	if b, err := base64.RawURLEncoding.Strict().DecodeString(device); err != nil || len(b) != 32 {
		return out, false, apperr.BadRequest("device_code is not a device code")
	}
	now := s.now()
	hash := hashCode(device)
	c, err := codeByDevice(ctx, s.pool, hash, now)
	if errors.Is(err, errNoCode) {
		return out, false, errCodeEnded
	} else if err != nil {
		return out, false, apperr.DB(err)
	}
	if c.cert == nil {
		return out, false, nil
	}
	// Read again each time: the key of the link is never stored in the database.
	link, until, err := s.linkCert(c.name)
	if err != nil {
		// Not the mower's fault: it asks again, for example after a renewal of the files.
		return out, false, apperr.Internal(fmt.Errorf("link certificate of %s: %w", c.name, err))
	}
	first, err := markCollected(ctx, s.pool, *c.cert, until, now)
	if err != nil {
		return out, false, apperr.DB(err)
	}
	if first {
		slog.Info("mower collected its certificates", "device", c.name, "serial", c.serial)
	}
	return mowerCertificates{Name: c.name, LoginCert: c.pem, LinkCert: link}, true, nil
}

// ---- The person's side (login necessary) ------------------------------------------------

// ParseUserCode reads a typed code: any case, with or without "-" and spaces.
func ParseUserCode(typed string) (string, bool) {
	if len(typed) > 64 {
		return "", false
	}
	code := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(typed))
	if len(code) != codeLength || strings.Trim(code, codeLetters) != "" {
		return "", false
	}
	return code, true
}

var mowerName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// ValidMowerName reports whether a new mower can get this name (§18.4, wiki
// Device-CA §4). It is narrower than core.ParseDeviceID, because the name is
// also a DNS name.
func ValidMowerName(name string) bool {
	return mowerName.MatchString(name) && !slices.Contains([]string{"app", "events", "status"}, name)
}

// findTyped looks a typed code up for a person. Wrong codes are counted.
func (s *Service) findTyped(ctx context.Context, typed string, user core.CurrentUser, addr netip.Addr) (code string, c codeRow, err error) {
	e := &s.enroll
	e.guess.Lock()
	defer e.guess.Unlock()
	now := s.now()
	who, from := user.Username, ratelimit.AddrKey(addr)
	if wait := max(e.byUser.Check(who, now), e.byAddr.Check(from, now)); wait > 0 {
		return "", c, apperr.TooManyRequests(ratelimit.Wait(wait))
	}
	code, ok := ParseUserCode(typed)
	if !ok {
		return "", c, apperr.BadRequest("a code has 8 letters, for example WDJB-MJHT")
	}
	c, err = codeByUser(ctx, s.pool, code, now)
	if errors.Is(err, errNoCode) {
		e.byUser.Failure(who, now)
		e.byAddr.Failure(from, now)
		slog.Warn("wrong code of a mower", "username", who, "ip", addr)
		return "", c, apperr.NotFound("this code is wrong or not valid any more")
	} else if err != nil {
		return "", c, apperr.DB(err)
	}
	return code, c, nil
}

func (s *Service) codeStatus(ctx context.Context, c codeRow) (api.MowerCodeStatus, error) {
	out := api.MowerCodeStatus{State: api.CodeWaiting, Until: c.ends}
	if c.cert != nil {
		out.Name, out.CertUntil = &c.name, &c.notAfter
		switch {
		case c.used:
			out.State = api.CodeInUse
		case c.collected:
			out.State = api.CodeCollected
		default:
			out.State = api.CodeApproved
		}
	}
	var err error
	if out.Names, err = s.nameOptions(ctx); err != nil {
		return out, err
	}
	return out, nil
}

// nameOptions lists the names with a usable certificate of the direct link.
func (s *Service) nameOptions(ctx context.Context) ([]api.MowerNameOption, error) {
	out := []api.MowerNameOption{}
	if s.certDir == "" {
		return out, nil
	}
	entries, err := os.ReadDir(s.certDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, apperr.Internal(err)
	}
	ends, err := certEnds(ctx, s.pool, s.now())
	if err != nil {
		return nil, apperr.DB(err)
	}
	for _, e := range entries {
		if !ValidMowerName(e.Name()) {
			continue
		}
		if _, _, err := s.linkCert(e.Name()); err != nil {
			continue
		}
		o := api.MowerNameOption{Name: e.Name()}
		if end, ok := ends[e.Name()]; ok {
			o.CertUntil = &end
		}
		out = append(out, o)
	}
	return out, nil
}

// linkCert reads the certificate of <name>.direct.rmx.lt with its key, if a
// mower can use it now. A Conflict error says to a person what is missing.
func (s *Service) linkCert(name string) (text string, until time.Time, err error) {
	host := name + linkDomain
	cert, err := s.DirectCert(name)
	if e, ok := err.(*apperr.Error); ok && e.Code == api.CodeNotFound {
		return "", until, apperr.Conflict("the server has no certificate for %s. Add %s to direct_mowers in rmx-server-infra and deploy it, then approve the code again", host, name)
	} else if err != nil {
		return "", until, err
	}
	_, rest := pem.Decode([]byte(cert.PEM)) // the key
	block, _ := pem.Decode(rest)
	if block == nil {
		return "", until, apperr.Internal(errors.New("no certificate after the key"))
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", until, apperr.Internal(err)
	}
	switch {
	case leaf.VerifyHostname(host) != nil:
		return "", until, apperr.Conflict("the certificate in the folder of %s is not for %s", name, host)
	case !leaf.NotAfter.After(s.now()):
		return "", until, apperr.Conflict("the certificate for %s ended, and the server did not renew it", host)
	case len(cert.PEM) > maxLinkCert:
		return "", until, apperr.Conflict("the certificate for %s is too long for a mower", host)
	}
	return cert.PEM, leaf.NotAfter, nil
}

// approve signs a login certificate for the mower that shows the code. It works
// only when both certificates are there; if not, the code stays valid.
func (s *Service) approve(ctx context.Context, req api.MowerCodeApproval, user core.CurrentUser, addr netip.Addr) (api.MowerCodeStatus, error) {
	var none api.MowerCodeStatus
	code, _, err := s.findTyped(ctx, req.Code, user, addr)
	if err != nil {
		return none, err
	}
	if !ValidMowerName(req.Name) {
		return none, apperr.BadRequest("a name has 1 to 32 characters: a-z, 0-9 and -, not - at the ends. app, events and status are not allowed")
	}
	if s.enroll.ca == nil {
		return none, errNoCA
	}
	if _, _, err := s.linkCert(req.Name); err != nil {
		return none, err
	}
	now := s.now()
	var serial string
	err = db.InTx(ctx, s.pool, func(tx db.DBTX) error {
		// The lock makes a second approval at the same time wait, and then find the code used.
		spki, used, err := lockCode(ctx, tx, code, now)
		if errors.Is(err, errNoCode) {
			return apperr.NotFound("this code is wrong or not valid any more")
		} else if err != nil {
			return apperr.DB(err)
		}
		if used {
			return apperr.Conflict("this code was already approved")
		}
		pub, err := x509.ParsePKIXPublicKey(spki)
		if err != nil {
			return apperr.Internal(err)
		}
		key, ok := pub.(*ecdsa.PublicKey)
		if !ok {
			return apperr.Internal(errors.New("the stored key is not ECDSA"))
		}
		signed, err := s.enroll.ca.Sign(req.Name, key)
		if err != nil {
			slog.Error("signing a mower certificate failed", "error", err)
			return apperr.Conflict("the server can not sign now: %v", err)
		}
		serial = signed.Serial
		if err := saveApproval(ctx, tx, code, req.Name, signed, user.Username, now, now.Add(collectValidity)); err != nil {
			return apperr.DB(err)
		}
		return nil
	})
	if err != nil {
		if e, ok := err.(*apperr.Error); ok {
			return none, e
		}
		return none, apperr.DB(err) // begin or commit
	}
	slog.Info("mower certificate approved", "device", req.Name, "serial", serial, "username", user.Username)
	c, err := codeByUser(ctx, s.pool, code, now)
	if err != nil {
		return none, apperr.DB(err)
	}
	return s.codeStatus(ctx, c)
}

func rejected(err error) error {
	var r deviceca.Rejected
	if errors.As(err, &r) {
		return apperr.BadRequest("%s", r.Error())
	}
	return apperr.Internal(err)
}

// setSigningCertificate stores the certificate that the root key made for this server.
func (s *Service) setSigningCertificate(ctx context.Context, text []byte, user core.CurrentUser) (api.DeviceCACertificate, error) {
	if s.enroll.ca == nil {
		return api.DeviceCACertificate{}, errNoCA
	}
	cert, err := s.enroll.ca.SetCertificate(text)
	if err != nil {
		return api.DeviceCACertificate{}, rejected(err)
	}
	slog.Info("signing certificate stored", "username", user.Username, "until", cert.NotAfter)
	if err := s.writeRevocations(ctx); err != nil {
		return api.DeviceCACertificate{}, apperr.Internal(err)
	}
	return api.DeviceCACertificate{Subject: cert.Subject.String(), Until: cert.NotAfter}, nil
}

// ---- Revocation ------------------------------------------------------------------------------

func (s *Service) writeRevocations(ctx context.Context) error {
	list, err := listRevoked(ctx, s.pool)
	if err != nil {
		return err
	}
	return s.enroll.ca.WriteList(list)
}

// maintainEnroll deletes old codes and renews the revocation list. It also
// writes a revocation that a failure kept out of the list.
func (s *Service) maintainEnroll(ctx context.Context) {
	if err := deleteOldCodes(ctx, s.pool, s.now()); err != nil && ctx.Err() == nil {
		slog.Warn("deleting old codes of mowers failed", "error", err)
	}
	if s.enroll.ca == nil {
		return
	}
	if err := s.writeRevocations(ctx); err != nil && ctx.Err() == nil {
		slog.Error("writing the revocation list failed", "error", err)
	}
}

// The broker does not say which certificate a login used. A mower stores its
// login certificate and its link certificate together (§18.4), so this is the
// sign that it uses the new ones: after it collected them, a live "online",
// and then a state whose cert_until is the end of the new link certificate.
// Until then the older certificates stay valid.

func (s *Service) noteOnline(ctx context.Context, device core.DeviceID) {
	if s.enroll.ca == nil {
		return
	}
	if err := markOnline(ctx, s.pool, device, s.now()); err != nil && ctx.Err() == nil {
		slog.Error("noting the login of a mower failed", "device", string(device), "error", err)
	}
}

func (s *Service) noteCertUntil(ctx context.Context, device core.DeviceID, until int64) {
	if s.enroll.ca == nil {
		return
	}
	const year9999 = 253402300799 // the database takes no much later time
	if until > year9999 {
		return
	}
	now := s.now()
	var used bool
	var revoked int64
	err := db.InTx(ctx, s.pool, func(tx db.DBTX) (err error) {
		used, revoked, err = markUsed(ctx, tx, device, time.Unix(until, 0), now)
		return err
	})
	if err == nil && used {
		slog.Info("mower uses its new certificate", "device", string(device), "revoked", revoked)
	}
	if err == nil && revoked > 0 {
		err = s.writeRevocations(ctx) // maintainEnroll tries again after a failure
	}
	if err != nil && ctx.Err() == nil {
		slog.Error("revoking the older certificates of a mower failed", "device", string(device), "error", err)
	}
}
