package tlsca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Every certificate in this file is made here, by newAuthority: a
// self-signed certificate for the loopback addresses that is its own
// authority, like the one net/http/httptest serves with.

// systemAuthority is the one authority the "system" trusts in these tests.
var systemAuthority tls.Certificate

// TestMain makes the system's authorities a known set: systemAuthority and
// nothing of the machine's. Go reads SSL_CERT_FILE and SSL_CERT_DIR once per
// process, so they are set before any test runs.
func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "tlsca")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if systemAuthority, err = newAuthority("system"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	file, empty := filepath.Join(dir, "system.pem"), filepath.Join(dir, "none")
	if err := errors.Join(os.WriteFile(file, certPEM(systemAuthority), 0o600), os.Mkdir(empty, 0o700),
		os.Setenv("SSL_CERT_FILE", file), os.Setenv("SSL_CERT_DIR", empty)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// needSystemAuthority skips where Go asks the platform to verify instead of
// reading SSL_CERT_FILE, so the tests cannot choose the system's authorities.
func needSystemAuthority(t *testing.T) {
	t.Helper()
	switch runtime.GOOS {
	case "darwin", "ios", "windows":
		t.Skipf("the system's authorities cannot be set for a test on %s", runtime.GOOS)
	}
}

func newAuthority(name string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

func authority(t *testing.T, name string) tls.Certificate {
	t.Helper()
	c, err := newAuthority(name)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func certPEM(c tls.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]})
}

// keyPEM is a PEM block that is not a certificate.
func keyPEM(t *testing.T, c tls.Certificate) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func write(t *testing.T, content []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// serveAs starts an https server that presents c and returns its address.
func serveAs(t *testing.T, c tls.Certificate) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{c}}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are expected
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL
}

// get makes one request through tr and returns its error.
func get(t *testing.T, tr *http.Transport, url string) error {
	t.Helper()
	t.Cleanup(tr.CloseIdleConnections)
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err == nil && string(body) != "ok" {
		err = fmt.Errorf("body %q, want ok", body)
	}
	return err
}

// trusted fails the test unless tr completes a request to url.
func trusted(t *testing.T, tr *http.Transport, url, what string) {
	t.Helper()
	if err := get(t, tr, url); err != nil {
		t.Errorf("%s: %v, want an answer", what, err)
	}
}

// refused fails the test unless tr refuses url's certificate as signed by an
// authority it does not know.
func refused(t *testing.T, tr *http.Transport, url, what string) {
	t.Helper()
	var unknown x509.UnknownAuthorityError
	if err := get(t, tr, url); !errors.As(err, &unknown) {
		t.Errorf("%s: %v, want the certificate refused as signed by an unknown authority", what, err)
	}
}

func mustTransport(t *testing.T, caFile string) *http.Transport {
	t.Helper()
	tr, err := Transport(caFile)
	if err != nil || tr == nil {
		t.Fatalf("Transport(%q) = %v, %v", caFile, tr, err)
	}
	return tr
}

// TestEmptyPath: without a file the transport behaves as the default one: it
// trusts the system's authorities and no other.
func TestEmptyPath(t *testing.T) {
	tr := mustTransport(t, "")
	if http.RoundTripper(tr) == http.DefaultTransport {
		t.Error("Transport returned http.DefaultTransport itself, want a clone the caller owns")
	}
	if tr.TLSClientConfig != nil && tr.TLSClientConfig.RootCAs != nil {
		t.Error("RootCAs is set without a CA file")
	}
	if tr.Proxy == nil || tr.TLSHandshakeTimeout != 10*time.Second || !tr.ForceAttemptHTTP2 {
		t.Errorf("the transport lacks the default transport's settings: %+v", tr)
	}
	refused(t, tr, serveAs(t, authority(t, "private")), "a server of a private authority")

	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	t.Cleanup(plain.Close)
	trusted(t, tr, plain.URL, "a server without TLS")

	needSystemAuthority(t)
	trusted(t, tr, serveAs(t, systemAuthority), "a server of a system authority")
}

// TestBundle: with a file the transport trusts the file's authorities and
// the system's, and still no other.
func TestBundle(t *testing.T) {
	private := authority(t, "private")
	tr := mustTransport(t, write(t, certPEM(private)))
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs == nil {
		t.Fatalf("TLSClientConfig = %+v, want RootCAs set", tr.TLSClientConfig)
	}
	if tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Errorf("MinVersion = %#x, want TLS 1.2 or newer", tr.TLSClientConfig.MinVersion)
	}
	if tr.TLSClientConfig.InsecureSkipVerify {
		t.Error("InsecureSkipVerify is set")
	}
	if tr.Proxy == nil || tr.TLSHandshakeTimeout != 10*time.Second || !tr.ForceAttemptHTTP2 {
		t.Errorf("the transport lacks the default transport's settings: %+v", tr)
	}
	trusted(t, tr, serveAs(t, private), "a server of the file's authority")
	refused(t, tr, serveAs(t, authority(t, "other")), "a server of an authority in neither set")

	needSystemAuthority(t)
	trusted(t, tr, serveAs(t, systemAuthority), "a server of a system authority, with a CA file")
}

// TestBundleKeepsHTTP2: the default transport speaks HTTP/2 to a server that
// offers it, and so does a transport built with a CA file, whose TLS
// configuration is a new one.
func TestBundleKeepsHTTP2(t *testing.T) {
	private := authority(t, "private")
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{private}}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	tr := mustTransport(t, write(t, certPEM(private)))
	t.Cleanup(tr.CloseIdleConnections)
	for range 2 { // a new connection, then the kept one
		resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		proto, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(proto) != "HTTP/2.0" {
			t.Errorf("the server saw %q (%v), want HTTP/2.0", proto, err)
		}
	}
}

// TestBundleForms: a bundle is any text holding at least one PEM
// certificate; what else it holds is skipped.
func TestBundleForms(t *testing.T) {
	private, other := authority(t, "private"), authority(t, "other")
	url := serveAs(t, private)
	for name, content := range map[string][]byte{
		"several certificates":             append(certPEM(other), certPEM(private)...),
		"text around the certificate":      []byte("# private authority\n" + string(certPEM(private)) + "\nend of bundle\n"),
		"CRLF line endings":                []byte(strings.ReplaceAll(string(certPEM(private)), "\n", "\r\n")),
		"another PEM block first":          append(keyPEM(t, other), certPEM(private)...),
		"an unusable certificate block":    append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not DER")}), certPEM(private)...),
		"no newline at the end of the PEM": []byte(strings.TrimRight(string(certPEM(private)), "\n")),
	} {
		t.Run(name, func(t *testing.T) {
			trusted(t, mustTransport(t, write(t, content)), url, "a server of the file's authority")
		})
	}
}

// TestUnreadable: a file that cannot be read is an error that says so and
// names the file; no transport is returned.
func TestUnreadable(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent.crt")
	tr, err := Transport(absent)
	if tr != nil || err == nil {
		t.Fatalf("Transport(absent) = %v, %v; want an error and no transport", tr, err)
	}
	if !errors.Is(err, fs.ErrNotExist) || !strings.HasPrefix(err.Error(), "read CA file: ") || !strings.Contains(err.Error(), absent) {
		t.Errorf("error %q, want one wrapping fs.ErrNotExist that starts with \"read CA file: \" and names %s", err, absent)
	}

	dir := t.TempDir()
	tr, err = Transport(dir)
	if tr != nil || err == nil {
		t.Fatalf("Transport(directory) = %v, %v; want an error and no transport", tr, err)
	}
	if !strings.HasPrefix(err.Error(), "read CA file: ") || !strings.Contains(err.Error(), dir) {
		t.Errorf("error %q, want one that starts with \"read CA file: \" and names %s", err, dir)
	}
}

// TestNoCertificate: a readable file without one usable PEM certificate is
// an error that names the file. It is never "trust the system only": a
// bundle was asked for.
func TestNoCertificate(t *testing.T) {
	private := authority(t, "private")
	whole := string(certPEM(private))
	for name, content := range map[string][]byte{
		"empty file":                     nil,
		"only whitespace":                []byte(" \n\n"),
		"text":                           []byte("this is not a certificate\n"),
		"a private key":                  keyPEM(t, private),
		"a certificate block, not DER":   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not DER")}),
		"a certificate cut short":        []byte(whole[:len(whole)/2]),
		"a certificate without its end":  []byte(strings.Replace(whole, "-----END CERTIFICATE-----\n", "", 1)),
		"DER, not PEM":                   private.Certificate[0],
		"a certificate request's header": []byte(strings.ReplaceAll(whole, "CERTIFICATE", "CERTIFICATE REQUEST")),
	} {
		t.Run(name, func(t *testing.T) {
			file := write(t, content)
			tr, err := Transport(file)
			if tr != nil || err == nil {
				t.Fatalf("Transport = %v, %v; want an error and no transport", tr, err)
			}
			if want := "CA file " + file + " holds no PEM certificate"; err.Error() != want {
				t.Errorf("error %q, want %q", err, want)
			}
		})
	}
}

// TestCallerOwnsTheResult: every call builds its own transport, and a bundle
// widens the trust of that transport only: not of the default transport, and
// not of a transport built later without the bundle.
func TestCallerOwnsTheResult(t *testing.T) {
	private := authority(t, "private")
	file, url := write(t, certPEM(private)), serveAs(t, private)

	first, second := mustTransport(t, file), mustTransport(t, file)
	if first == second {
		t.Error("two calls returned the same transport")
	}
	trusted(t, first, url, "the first transport")

	refused(t, mustTransport(t, ""), url, "a transport built without the file, after one built with it")
	def := http.DefaultTransport.(*http.Transport)
	if def.TLSClientConfig != nil && def.TLSClientConfig.RootCAs != nil {
		t.Error("http.DefaultTransport got RootCAs")
	}
	if err := get(t, def.Clone(), url); err == nil {
		t.Error("the default transport trusts the file's authority")
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestDefaultTransportReplaced: a program may wrap http.DefaultTransport in
// something that is not an *http.Transport. Transport then builds one with
// the standard settings instead of failing.
func TestDefaultTransportReplaced(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = roundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("the replaced default transport was used")
	})

	private := authority(t, "private")
	url := serveAs(t, private)
	refused(t, mustTransport(t, ""), url, "without the file")
	tr := mustTransport(t, write(t, certPEM(private)))
	trusted(t, tr, url, "with the file")
	if tr.Proxy == nil || tr.TLSHandshakeTimeout != 10*time.Second || !tr.ForceAttemptHTTP2 || tr.DialContext == nil {
		t.Errorf("the transport lacks the default transport's settings: %+v", tr)
	}
}
