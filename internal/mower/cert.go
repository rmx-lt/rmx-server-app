package mower

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strconv"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/apperr"
	"github.com/rmx-lt/rmx-server-app/internal/core"
	"github.com/rmx-lt/rmx-server-app/internal/httpx"
)

// The certificate of the direct link (wiki Mower-Protocol §17.6). The infra
// stack renews it and replaces the files while the server runs; the app
// carries it to the mower over the mower's Wi-Fi. The key never goes into a
// log, an error or the database.

// SetDirectCertDir sets the directory with <mower>/fullchain.pem and
// <mower>/privkey.pem. Empty: no mower has a certificate here.
func (s *Service) SetDirectCertDir(dir string) { s.certDir = dir }

// DirectCert reads a mower's certificate and key as they are now.
func (s *Service) DirectCert(name string) (api.DirectCert, error) {
	none := apperr.NotFound("no certificate for this mower")
	id, ok := core.ParseDeviceID(name)
	if !ok || s.certDir == "" {
		return api.DirectCert{}, none
	}
	// The name has no path characters; the root refuses a link that leaves the directory too.
	root, err := os.OpenRoot(s.certDir)
	if errors.Is(err, fs.ErrNotExist) {
		return api.DirectCert{}, none
	} else if err != nil {
		return api.DirectCert{}, apperr.Internal(err)
	}
	defer root.Close()
	chain, err := root.ReadFile(string(id) + "/fullchain.pem")
	var key []byte
	if err == nil {
		key, err = root.ReadFile(string(id) + "/privkey.pem")
	}
	if errors.Is(err, fs.ErrNotExist) {
		return api.DirectCert{}, none
	} else if err != nil {
		return api.DirectCert{}, apperr.Internal(err)
	}
	cert, err := directCert(chain, key)
	if err != nil {
		return api.DirectCert{}, apperr.Internal(fmt.Errorf("certificate of %s: %w", id, err))
	}
	return cert, nil
}

// directCert checks that the key fits the certificate and writes the text the
// mower stores: the key, its certificate, the intermediate ones.
func directCert(chain, key []byte) (api.DirectCert, error) {
	// Fails between the two replacements of a renewal; the app asks again at its next connection.
	pair, err := tls.X509KeyPair(chain, key)
	if err != nil {
		return api.DirectCert{}, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		return api.DirectCert{}, err
	}
	var text bytes.Buffer
	_ = pem.Encode(&text, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	for _, c := range pair.Certificate {
		_ = pem.Encode(&text, &pem.Block{Type: "CERTIFICATE", Bytes: c})
	}
	return api.DirectCert{CertUntil: pair.Leaf.NotAfter.Unix(), PEM: text.String()}, nil
}

// handleDirectCert reads ?after= (Unix time): the end date of the certificate
// the mower has. When the server has none that ends later, the answer is 204,
// so the key leaves the server only when the mower needs it.
func (s *Service) handleDirectCert(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var after int64
	if v := r.URL.Query().Get("after"); v != "" {
		var err error
		if after, err = strconv.ParseInt(v, 10, 64); err != nil {
			httpx.WriteError(w, apperr.BadRequest("after must be a whole number"))
			return
		}
	}
	cert, err := s.DirectCert(r.PathValue("name"))
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	if cert.CertUntil <= after {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, cert)
}
