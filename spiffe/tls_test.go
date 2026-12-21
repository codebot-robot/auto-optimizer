// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package spiffe_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gke-labs/auto-optimizer/spiffe"
)

type testCA struct {
	cert      *x509.Certificate
	key       *ecdsa.PrivateKey
	bundlePEM []byte
}

type credFiles struct {
	cert, key, bundle string
}

func (c credFiles) opts(trustDomain string, allowed ...string) spiffe.TLSOptions {
	return spiffe.TLSOptions{CertFile: c.cert, KeyFile: c.key, BundleFile: c.bundle, TrustDomain: trustDomain, AllowedIDs: allowed}
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	now := time.Now()
	certPEM, keyPEM := makeSelfSignedCA(t, now.Add(-time.Hour), now.Add(time.Hour), true)
	keyBlock, _ := pem.Decode(keyPEM)
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatalf("parse CA key: %v", err)
	}
	return &testCA{cert: parseCert(t, certPEM), key: key, bundlePEM: certPEM}
}

func (ca *testCA) issue(t *testing.T, spiffeURI string, mutate func(*x509.Certificate)) credFiles {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	if spiffeURI != "" {
		tmpl.URIs = []*url.URL{mustParseURI(t, spiffeURI)}
	}
	if mutate != nil {
		mutate(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyBytes, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	dir := t.TempDir()
	cf := credFiles{
		cert:   filepath.Join(dir, "svid.pem"),
		key:    filepath.Join(dir, "svid_key.pem"),
		bundle: filepath.Join(dir, "bundle.pem"),
	}
	writeTestFile(t, cf.cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	writeTestFile(t, cf.key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}))
	writeTestFile(t, cf.bundle, ca.bundlePEM)
	return cf
}

func mustParseURI(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse URI %q: %v", raw, err)
	}
	return u
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func mustTLSConfig(t *testing.T, fn func(spiffe.TLSOptions) (*tls.Config, error), opts spiffe.TLSOptions) *tls.Config {
	t.Helper()
	cfg, err := fn(opts)
	if err != nil {
		t.Fatalf("build TLS config: %v", err)
	}
	return cfg
}

func runMTLSHandshake(serverCfg, clientCfg *tls.Config) (ss, cs tls.ConnectionState, sErr, cErr error) {
	cConn, sConn := net.Pipe()
	defer func() { _ = cConn.Close(); _ = sConn.Close() }()

	srv, cli := tls.Server(sConn, serverCfg), tls.Client(cConn, clientCfg)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if sErr = srv.Handshake(); sErr == nil {
			ss = srv.ConnectionState()
			_, _ = srv.Write([]byte("ok"))
		}
		_ = srv.Close()
	}()
	if cErr = cli.Handshake(); cErr == nil {
		cs = cli.ConnectionState()
		_, cErr = io.ReadAll(cli)
	}
	_ = cli.Close()
	wg.Wait()
	return ss, cs, sErr, cErr
}

func TestMTLSHandshake(t *testing.T) {
	const (
		serverID = "spiffe://cluster.local/ns/ao-system/sa/ao"
		clientID = "spiffe://cluster.local/ns/ao-system/sa/ao-cli"
		otherID  = "spiffe://cluster.local/ns/ao-system/sa/other"
	)

	ca, otherCA := newTestCA(t), newTestCA(t)
	srvCreds := ca.issue(t, serverID, nil)
	cliCreds := ca.issue(t, clientID, nil)
	otherCreds := ca.issue(t, otherID, nil)
	otherCASrv := otherCA.issue(t, serverID, nil)
	otherCACli := otherCA.issue(t, clientID, nil)

	srvCfg := mustTLSConfig(t, spiffe.ServerTLSConfig, srvCreds.opts("", clientID))
	cliCfg := mustTLSConfig(t, spiffe.ClientTLSConfig, cliCreds.opts("", serverID))
	if !srvCfg.SessionTicketsDisabled {
		t.Fatal("expected server SessionTicketsDisabled to be true")
	}

	tdSrv := mustTLSConfig(t, spiffe.ServerTLSConfig, srvCreds.opts(spiffe.TrustDomain))
	tdCli := mustTLSConfig(t, spiffe.ClientTLSConfig, otherCreds.opts(spiffe.TrustDomain))

	type handshakeCase struct {
		name      string
		serverCfg *tls.Config
		clientCfg *tls.Config
		wantOK    bool
	}
	cases := []handshakeCase{
		{"authorized exact SPIFFE IDs", srvCfg, cliCfg, true},
		{"authorized trust domain", tdSrv, tdCli, true},
		{"missing client cert", srvCfg, &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true}, false},
		{"untrusted CA client", srvCfg, mustTLSConfig(t, spiffe.ClientTLSConfig, credFiles{otherCACli.cert, otherCACli.key, cliCreds.bundle}.opts("", serverID)), false},
		{"untrusted CA server", mustTLSConfig(t, spiffe.ServerTLSConfig, credFiles{otherCASrv.cert, otherCASrv.key, srvCreds.bundle}.opts("", clientID)), cliCfg, false},
		{"unauthorized client SPIFFE ID", srvCfg, mustTLSConfig(t, spiffe.ClientTLSConfig, otherCreds.opts("", serverID)), false},
		{"unauthorized server SPIFFE ID", srvCfg, mustTLSConfig(t, spiffe.ClientTLSConfig, cliCreds.opts("", otherID)), false},
		{"expired client cert", tdSrv, mustTLSConfig(t, spiffe.ClientTLSConfig, ca.issue(t, clientID, func(c *x509.Certificate) {
			c.NotBefore, c.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
		}).opts(spiffe.TrustDomain)), false},
		{"expired server cert", mustTLSConfig(t, spiffe.ServerTLSConfig, ca.issue(t, serverID, func(c *x509.Certificate) {
			c.NotBefore, c.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
		}).opts(spiffe.TrustDomain)), tdCli, false},
		{"CA cert as client leaf", tdSrv, mustTLSConfig(t, spiffe.ClientTLSConfig, ca.issue(t, clientID, func(c *x509.Certificate) {
			c.IsCA, c.KeyUsage = true, x509.KeyUsageCertSign|x509.KeyUsageDigitalSignature
		}).opts(spiffe.TrustDomain)), false},
		{"CA cert as server leaf", mustTLSConfig(t, spiffe.ServerTLSConfig, ca.issue(t, serverID, func(c *x509.Certificate) {
			c.IsCA, c.KeyUsage = true, x509.KeyUsageCertSign|x509.KeyUsageDigitalSignature
		}).opts(spiffe.TrustDomain)), tdCli, false},
		{"missing URI SAN", tdSrv, mustTLSConfig(t, spiffe.ClientTLSConfig, ca.issue(t, "", nil).opts(spiffe.TrustDomain)), false},
		{"multiple URI SANs", tdSrv, mustTLSConfig(t, spiffe.ClientTLSConfig, ca.issue(t, clientID, func(c *x509.Certificate) {
			c.URIs = append(c.URIs, mustParseURI(t, otherID))
		}).opts(spiffe.TrustDomain)), false},
		{"wrong EKU client", tdSrv, mustTLSConfig(t, spiffe.ClientTLSConfig, ca.issue(t, clientID, func(c *x509.Certificate) {
			c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		}).opts(spiffe.TrustDomain)), false},
		{"wrong EKU server", mustTLSConfig(t, spiffe.ServerTLSConfig, ca.issue(t, serverID, func(c *x509.Certificate) {
			c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}).opts(spiffe.TrustDomain)), tdCli, false},
	}

	for _, badURI := range []string{
		"https://cluster.local/ns/ao-system/sa/ao-cli",
		"spiffe://cluster.local/ns/ao-system/sa/ao-cli?x=1",
		"spiffe://cluster.local/ns/ao-system/sa/ao-cli#frag",
		"spiffe://cluster.local:8443/ns/ao-system/sa/ao-cli",
		"spiffe://user@cluster.local/ns/ao-system/sa/ao-cli",
	} {
		cases = append(cases, handshakeCase{
			"invalid URI " + badURI, tdSrv, mustTLSConfig(t, spiffe.ClientTLSConfig, ca.issue(t, badURI, nil).opts(spiffe.TrustDomain)), false,
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ss, cs, sErr, cErr := runMTLSHandshake(tc.serverCfg, tc.clientCfg)
			if tc.wantOK {
				if sErr != nil || cErr != nil {
					t.Fatalf("handshake failed: server=%v client=%v", sErr, cErr)
				}
				if ss.Version != tls.VersionTLS13 || cs.Version != tls.VersionTLS13 {
					t.Fatalf("TLS versions = (%x, %x), want TLS 1.3", ss.Version, cs.Version)
				}
			} else if sErr == nil || cErr == nil {
				t.Fatalf("expected handshake failure, got server=%v client=%v", sErr, cErr)
			}
		})
	}

	t.Run("reloads rotated SVIDs and fails closed on corrupt reload", func(t *testing.T) {
		ss1, cs1, sErr, cErr := runMTLSHandshake(srvCfg, cliCfg)
		if sErr != nil || cErr != nil {
			t.Fatalf("initial handshake failed: server=%v client=%v", sErr, cErr)
		}
		for _, pair := range [][2]string{
			{otherCASrv.cert, srvCreds.cert}, {otherCASrv.key, srvCreds.key}, {otherCASrv.bundle, srvCreds.bundle},
			{otherCACli.cert, cliCreds.cert}, {otherCACli.key, cliCreds.key}, {otherCACli.bundle, cliCreds.bundle},
		} {
			data, err := os.ReadFile(pair[0])
			if err != nil {
				t.Fatalf("read %s: %v", pair[0], err)
			}
			writeTestFile(t, pair[1], data)
		}
		ss2, cs2, sErr, cErr := runMTLSHandshake(srvCfg, cliCfg)
		if sErr != nil || cErr != nil {
			t.Fatalf("post-rotation handshake failed: server=%v client=%v", sErr, cErr)
		}
		if ss2.PeerCertificates[0].SerialNumber.Cmp(ss1.PeerCertificates[0].SerialNumber) == 0 ||
			cs2.PeerCertificates[0].SerialNumber.Cmp(cs1.PeerCertificates[0].SerialNumber) == 0 {
			t.Fatal("expected rotated SVID serial numbers on both sides")
		}

		// Corrupting the trust bundle with trailing malformed PEM must fail closed.
		corruptBundle := append(append([]byte(nil), otherCA.bundlePEM...), []byte("\nnot-valid-pem\n")...)
		writeTestFile(t, cliCreds.bundle, corruptBundle)
		if _, _, sErr, cErr := runMTLSHandshake(srvCfg, cliCfg); sErr == nil || cErr == nil {
			t.Fatalf("expected corrupt client bundle reload to fail, got server=%v client=%v", sErr, cErr)
		}
		writeTestFile(t, cliCreds.bundle, otherCA.bundlePEM)

		// Mismatched server cert and key on disk must fail closed.
		otherCertPEM, err := os.ReadFile(otherCreds.cert)
		if err != nil {
			t.Fatalf("read cert: %v", err)
		}
		writeTestFile(t, srvCreds.cert, otherCertPEM)
		if _, _, sErr, cErr := runMTLSHandshake(srvCfg, cliCfg); sErr == nil || cErr == nil {
			t.Fatalf("expected mismatched server keypair reload to fail, got server=%v client=%v", sErr, cErr)
		}
	})

	t.Run("rejects invalid options and partially corrupt bundle", func(t *testing.T) {
		badBundle := filepath.Join(t.TempDir(), "bad-bundle.pem")
		writeTestFile(t, badBundle, append(append([]byte(nil), ca.bundlePEM...), []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n")...))
		invalid := []spiffe.TLSOptions{
			otherCreds.opts(""),
			otherCreds.opts("", "spiffe://cluster.local"),
			otherCreds.opts("other.local", clientID),
			credFiles{filepath.Join(t.TempDir(), "missing.pem"), otherCreds.key, otherCreds.bundle}.opts(spiffe.TrustDomain),
			credFiles{otherCreds.cert, otherCreds.key, badBundle}.opts(spiffe.TrustDomain),
		}
		for _, opts := range invalid {
			if _, err := spiffe.ServerTLSConfig(opts); err == nil {
				t.Errorf("ServerTLSConfig(%+v) succeeded, want error", opts)
			}
			if _, err := spiffe.ClientTLSConfig(opts); err == nil {
				t.Errorf("ClientTLSConfig(%+v) succeeded, want error", opts)
			}
		}
	})
}
