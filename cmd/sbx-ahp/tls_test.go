package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/testing/fakesbx"
	"github.com/cdupuis/sbx-ahp/internal/token"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
)

// writeCert writes a self-signed certificate for 127.0.0.1 valid until
// notAfter, and its key with keyMode.
func writeCert(t *testing.T, notAfter time.Time, keyMode os.FileMode) (certFile, keyFile string, cert *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "sbx-ahp test"},
		NotBefore: notAfter.Add(-48 * time.Hour), NotAfter: notAfter,
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if cert, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), keyMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keyFile, keyMode); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, cert
}

func TestServeTLS(t *testing.T) {
	d := fakesbx.New(t)
	d.AddSandbox(fakesbx.Sandbox{ID: "a", Name: "a", Kits: claudeKits(t)})
	socket := d.ServeUnix()
	dir := privateDir(t)
	certFile, keyFile, cert := writeCert(t, time.Now().Add(time.Hour), 0o600)
	r := startServe(t, testEnv(t), defaultFactory, serveArgs(socket, dir, "--tls-cert", certFile, "--tls-key", keyFile)...)
	m := regexp.MustCompile(`listening on (wss://\S+/ahp)`).FindStringSubmatch(r.stderr.String())
	if m == nil {
		t.Fatalf("no wss address in:\n%s", r.stderr)
	}
	tok, err := token.Load(filepath.Join(dir, "token"))
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Authorization": {"Bearer " + tok}}

	roots := x509.NewCertPool()
	roots.AddCert(cert)
	trusting := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	tr, err := ahpws.Connect(context.Background(), m[1], ahpws.DialOptions{HTTPClient: trusting, HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	c, err := ahp.Connect(context.Background(), tr, ahp.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	if _, err := c.Initialize(context.Background(), "tls", []string{ahptypes.ProtocolVersion}, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := ahpws.Connect(context.Background(), m[1], ahpws.DialOptions{HTTPHeader: header}); err == nil {
		t.Fatal("connected without trusting the certificate")
	}
	if _, err := ahpws.Connect(context.Background(), strings.Replace(m[1], "wss://", "ws://", 1), ahpws.DialOptions{HTTPHeader: header}); err == nil {
		t.Fatal("connected over plain ws://")
	}
}

func TestServeTLSRefusals(t *testing.T) {
	d := fakesbx.New(t)
	socket := d.ServeUnix()
	good, _, _ := writeCert(t, time.Now().Add(time.Hour), 0o600)
	_, openKey, _ := writeCert(t, time.Now().Add(time.Hour), 0o644)
	expired, expiredKey, _ := writeCert(t, time.Now().Add(-time.Hour), 0o600)
	for _, tc := range []struct {
		name, want string
		args       []string
	}{
		{"key readable by others", "grants access to other users", []string{"--tls-cert", good, "--tls-key", openKey}},
		{"expired", "expired", []string{"--tls-cert", expired, "--tls-key", expiredKey}},
		{"mismatched", "private key does not match", []string{"--tls-cert", good, "--tls-key", expiredKey}},
		{"cert without key", "go together", []string{"--tls-cert", good}},
	} {
		var stderr bytes.Buffer
		if code := serve(context.Background(), serveArgs(socket, privateDir(t), tc.args...), testEnv(t), defaultFactory, &stderr); code != exitUsage || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%s: exit %d: %s", tc.name, code, stderr.String())
		}
	}
}
