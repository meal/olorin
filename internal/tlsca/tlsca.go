// Package tlsca builds an HTTP transport that also trusts the certificate
// authorities of a PEM bundle file, for servers whose certificate is signed
// by a private authority.
package tlsca

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

// Transport returns a clone of http.DefaultTransport. With a caFile it
// trusts the system's authorities and those in the file; the file must hold
// at least one PEM certificate, and what else it holds is skipped. With ""
// it is the default transport's behaviour. The file is read on every call.
// The caller owns the result.
func Transport(caFile string) (*http.Transport, error) {
	t := standard()
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		t = def.Clone()
	}
	if caFile == "" {
		return t, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read CA file: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("CA file " + caFile + " holds no PEM certificate")
	}
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return t, nil
}

// standard is a transport with the settings net/http documents for
// http.DefaultTransport. It stands in when a program has replaced the
// default transport with a wrapper, which cannot be cloned.
func standard() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}
