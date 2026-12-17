/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package sci_test

import (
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
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-mesh/contrib-eventing/internal/sci"
	"github.com/platform-mesh/contrib-eventing/internal/sci/scitest"
)

var t0 = time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)

// writeKey writes a service key with the client secret and returns its path.
func writeKey(t *testing.T, dir, apiURL, secret string) string {
	return writeJSONFile(t, filepath.Join(dir, "key.json"), map[string]any{
		"url": apiURL,
		"uaa": map[string]any{"clientid": "auditlog", "clientsecret": secret, "url": apiURL},
	})
}

func writeJSONFile(t *testing.T, path string, v any) string {
	b, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

func TestRecordsPages(t *testing.T) {
	f := scitest.NewAuditLog(t0.Add(time.Hour))
	f.PageSize = 2
	for i := range 5 {
		f.Add(scitest.Login(fmt.Sprintf("r%d", i), "alice@example.com", "successful"), t0.Add(time.Duration(i)*time.Second), t0)
	}
	f.Add(scitest.Login("later", "alice@example.com", "successful"), t0.Add(time.Minute), t0)
	srv := httptest.NewServer(f)
	defer srv.Close()
	a, err := sci.NewAuditLog(writeKey(t, t.TempDir(), srv.URL, "s3cret"))
	require.NoError(t, err)

	records, err := a.Records(context.Background(), t0, t0.Add(10*time.Second), "audit.security-events")
	require.NoError(t, err)
	ids := make([]string, 0, len(records))
	for _, r := range records {
		ids = append(ids, r.ID)
	}
	assert.Equal(t, []string{"r0", "r1", "r2", "r3", "r4"}, ids, "three pages, the handle keeps the window")
	assert.Equal(t, []scitest.Query{{From: t0, To: t0.Add(10 * time.Second), Category: "audit.security-events"}}, f.Queries())

	records, err = a.Records(context.Background(), t0.Add(2*time.Minute), t0.Add(3*time.Minute), "")
	require.NoError(t, err, "204")
	assert.Empty(t, records)
}

func TestRecordsErrors(t *testing.T) {
	f := scitest.NewAuditLog(t0)
	srv := httptest.NewServer(f)
	defer srv.Close()
	dir := t.TempDir()
	ctx := context.Background()

	a, err := sci.NewAuditLog(writeKey(t, dir, srv.URL, "wrong"))
	require.NoError(t, err)
	_, err = a.Records(ctx, t0, t0, "")
	require.Error(t, err, "bad credentials")

	// The key is read again for a token, so the rotated one works.
	writeKey(t, dir, srv.URL, "s3cret")
	_, err = a.Records(ctx, t0, t0, "")
	require.NoError(t, err)

	f.Fail(http.StatusTooManyRequests)
	_, err = a.Records(ctx, t0, t0, "")
	require.ErrorContains(t, err, "429")
	f.Fail(http.StatusNotImplemented)
	_, err = a.Records(ctx, t0, t0, "audit.security-events")
	require.ErrorContains(t, err, "set the category to empty")
}

func TestServiceKeyChecks(t *testing.T) {
	dir := t.TempDir()
	for name, key := range map[string]any{
		"no url":           map[string]any{"uaa": map[string]any{"clientid": "c", "clientsecret": "s", "url": "u"}},
		"no secret":        map[string]any{"url": "u", "uaa": map[string]any{"clientid": "c", "url": "u"}},
		"half a cert":      map[string]any{"url": "u", "uaa": map[string]any{"clientid": "c", "certificate": "x", "certurl": "u"}},
		"not a key":        []string{"x"},
		"key without cert": map[string]any{"url": "u", "uaa": map[string]any{"clientid": "c", "clientsecret": "TOPSECRET", "url": "u", "key": "x"}},
	} {
		_, err := sci.NewAuditLog(writeJSONFile(t, filepath.Join(dir, "key.json"), key))
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "TOPSECRET", name)
	}
	_, err := sci.NewAuditLog(filepath.Join(dir, "missing.json"))
	require.Error(t, err)
}

// With a certificate in the key the token comes by mTLS from certurl, with
// the client id but no secret.
func TestRecordsMTLS(t *testing.T) {
	certPEM, keyPEM, cert := clientCert(t)
	uaa := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" || len(r.TLS.PeerCertificates) == 0 || !r.TLS.PeerCertificates[0].Equal(cert) ||
			r.PostFormValue("client_id") != "auditlog" || r.PostFormValue("client_secret") != "" {
			http.Error(w, "bad client", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"audit-token","token_type":"bearer","expires_in":3600}`)
	}))
	uaa.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	uaa.StartTLS()
	defer uaa.Close()
	f := scitest.NewAuditLog(t0)
	f.Add(scitest.Login("r1", "alice@example.com", "successful"), t0, t0)
	api := httptest.NewServer(f)
	defer api.Close()

	path := writeJSONFile(t, filepath.Join(t.TempDir(), "key.json"), map[string]any{
		"url": api.URL,
		"uaa": map[string]any{"clientid": "auditlog", "certurl": uaa.URL, "certificate": certPEM, "key": keyPEM, "url": "https://unused.example.com"},
	})
	a, err := sci.NewAuditLog(path)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(uaa.Certificate())
	sci.SetRootCAs(a, roots)
	records, err := a.Records(context.Background(), t0, t0, "")
	require.NoError(t, err)
	assert.Len(t, records, 1)
}

func clientCert(t *testing.T) (certPEM, keyPEM string, cert *x509.Certificate) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "auditlog"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err = x509.ParseCertificate(der)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})), cert
}
