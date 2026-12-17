/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package sci

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// AuditLog reads the Audit Log Retrieval API of the BTP subaccount the IAS
// tenant writes its audit log to, with an auditlog-management service key.
type AuditLog struct {
	keyFile string
	http    *http.Client
	// rootCAs replaces the system roots in tests.
	rootCAs *x509.CertPool
}

// serviceKey is the part of the service key's credentials we use. With a
// certificate the token comes by mTLS from certurl, otherwise with the secret
// from url.
type serviceKey struct {
	URL string `json:"url"`
	UAA struct {
		ClientID     string `json:"clientid"`
		ClientSecret string `json:"clientsecret"`
		URL          string `json:"url"`
		CertURL      string `json:"certurl"`
		Certificate  string `json:"certificate"`
		Key          string `json:"key"`
	} `json:"uaa"`
}

// NewAuditLog checks the service key file. The file is read again for every
// token, so a rotated key needs no restart.
func NewAuditLog(keyFile string) (*AuditLog, error) {
	a := &AuditLog{keyFile: keyFile}
	if _, err := a.key(); err != nil {
		return nil, err
	}
	a.http = &http.Client{Timeout: Timeout, Transport: &oauth2.Transport{Source: oauth2.ReuseTokenSource(nil, a)}}
	return a, nil
}

func (a *AuditLog) key() (serviceKey, error) {
	var k serviceKey
	b, err := os.ReadFile(a.keyFile)
	if err != nil {
		return k, err
	}
	// Errors name the file only: it holds the secret.
	if err := json.Unmarshal(b, &k); err != nil {
		return k, fmt.Errorf("%s is not a service key in JSON", a.keyFile)
	}
	switch {
	case k.URL == "" || k.UAA.ClientID == "":
		return k, fmt.Errorf("%s has no url or uaa.clientid", a.keyFile)
	case k.UAA.Certificate != "" || k.UAA.Key != "":
		if k.UAA.Certificate == "" || k.UAA.Key == "" || k.UAA.CertURL == "" {
			return k, fmt.Errorf("%s needs uaa.certificate, uaa.key and uaa.certurl together", a.keyFile)
		}
	case k.UAA.ClientSecret == "" || k.UAA.URL == "":
		return k, fmt.Errorf("%s has neither uaa.certificate and uaa.key nor uaa.clientsecret and uaa.url", a.keyFile)
	}
	return k, nil
}

// Token gets a token with the service key as it is now.
func (a *AuditLog) Token() (*oauth2.Token, error) {
	k, err := a.key()
	if err != nil {
		return nil, err
	}
	cc := clientcredentials.Config{ClientID: k.UAA.ClientID}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: a.rootCAs, MinVersion: tls.VersionTLS12}}
	defer tr.CloseIdleConnections()
	if k.UAA.Certificate != "" {
		cert, err := tls.X509KeyPair([]byte(k.UAA.Certificate), []byte(k.UAA.Key))
		if err != nil {
			return nil, fmt.Errorf("the certificate in %s: %w", a.keyFile, err)
		}
		tr.TLSClientConfig.Certificates = []tls.Certificate{cert}
		cc.TokenURL = strings.TrimSuffix(k.UAA.CertURL, "/") + "/oauth/token"
		cc.AuthStyle = oauth2.AuthStyleInParams
	} else {
		cc.ClientSecret = k.UAA.ClientSecret
		cc.TokenURL = strings.TrimSuffix(k.UAA.URL, "/") + "/oauth/token"
		cc.AuthStyle = oauth2.AuthStyleInHeader
	}
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	return cc.Token(context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Transport: tr}))
}

// Record is one audit log record. Message is left to ParseLogin.
type Record struct {
	ID       string          `json:"message_uuid"`
	Time     string          `json:"time"`
	Category string          `json:"category"`
	Message  json.RawMessage `json:"message"`
}

// apiTime is the API's time format, UTC, whole seconds.
const apiTime = "2006-01-02T15:04:05"

// Records reads every record between from and to, page by page. An empty category
// reads all categories.
func (a *AuditLog) Records(ctx context.Context, from, to time.Time, category string) ([]Record, error) {
	k, err := a.key()
	if err != nil {
		return nil, err
	}
	base := strings.TrimSuffix(k.URL, "/")
	q := url.Values{"time_from": {from.UTC().Format(apiTime)}, "time_to": {to.UTC().Format(apiTime)}}
	if category != "" {
		q.Set("category", category)
	}
	var all []Record
	for {
		page, next, err := a.page(ctx, base, q)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == "" {
			return all, nil
		}
		// The handle encodes the query, so it goes alone.
		q = url.Values{"handle": {next}}
	}
}

const recordsPath = "/auditlog/v2/auditlogrecords"

func (a *AuditLog) page(ctx context.Context, base string, q url.Values) ([]Record, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+recordsPath+"?"+q.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := a.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, "", fmt.Errorf("GET %s: %w", recordsPath, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNoContent:
		return nil, "", nil
	case http.StatusNotImplemented:
		return nil, "", fmt.Errorf("GET %s: 501: this subaccount can't filter by category, set the category to empty", recordsPath)
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return nil, "", fmt.Errorf("GET %s: %s: %s", recordsPath, resp.Status, msg)
	}
	var records []Record
	if err := json.NewDecoder(resp.Body).Decode(&records); err != nil {
		return nil, "", fmt.Errorf("GET %s: %w", recordsPath, err)
	}
	next, _ := strings.CutPrefix(resp.Header.Get("Paging"), "handle=")
	return records, next, nil
}
