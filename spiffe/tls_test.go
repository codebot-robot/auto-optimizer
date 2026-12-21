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
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gke-labs/auto-optimizer/spiffe"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type credFiles struct {
	cert, key, bundle string
}

func (c credFiles) opts(trustDomain string, allowed ...string) spiffe.TLSOptions {
	return spiffe.TLSOptions{
		CertFile:    c.cert,
		KeyFile:     c.key,
		BundleFile:  c.bundle,
		TrustDomain: trustDomain,
		AllowedIDs:  allowed,
	}
}

func issueCredFiles(t *testing.T, accounts ...string) map[string]credFiles {
	t.Helper()
	ids := make([]spiffe.Identity, len(accounts))
	for i, sa := range accounts {
		ids[i] = spiffe.Identity{Namespace: "ao-system", ServiceAccount: sa}
	}
	kubeClient := newFakeClient(t, interceptor.Funcs{})
	if err := spiffe.EnsureCredentials(t.Context(), kubeClient, spiffe.Options{
		AuthorityNamespace: "ao-system",
		Now:                time.Now,
		Identities:         ids,
	}); err != nil {
		t.Fatalf("EnsureCredentials: %v", err)
	}

	dir := t.TempDir()
	out := make(map[string]credFiles, len(accounts))
	for _, sa := range accounts {
		var secret corev1.Secret
		mustGet(t, kubeClient, "ao-system", sa+"-svid", &secret)
		var bundle corev1.ConfigMap
		mustGet(t, kubeClient, "ao-system", spiffe.BundleConfigMapName, &bundle)

		cf := credFiles{
			cert:   filepath.Join(dir, sa+"-svid.pem"),
			key:    filepath.Join(dir, sa+"-svid_key.pem"),
			bundle: filepath.Join(dir, sa+"-bundle.pem"),
		}
		writeTestFile(t, cf.cert, secret.Data[spiffe.SVIDCertDataKey])
		writeTestFile(t, cf.key, secret.Data[spiffe.SVIDKeyDataKey])
		writeTestFile(t, cf.bundle, []byte(bundle.Data[spiffe.BundleDataKey]))
		out[sa] = cf
	}
	return out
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

	creds := issueCredFiles(t, "ao", "ao-cli", "other")
	otherCA := issueCredFiles(t, "ao", "ao-cli")

	srvCfg := mustTLSConfig(t, spiffe.ServerTLSConfig, creds["ao"].opts("", clientID))
	cliCfg := mustTLSConfig(t, spiffe.ClientTLSConfig, creds["ao-cli"].opts("", serverID))

	bundlePEM, err := os.ReadFile(creds["ao"].bundle)
	if err != nil {
		t.Fatalf("read bundle: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(bundlePEM)

	untrustedClient := credFiles{cert: otherCA["ao-cli"].cert, key: otherCA["ao-cli"].key, bundle: creds["ao-cli"].bundle}
	untrustedServer := credFiles{cert: otherCA["ao"].cert, key: otherCA["ao"].key, bundle: creds["ao"].bundle}

	cases := []struct {
		name      string
		serverCfg *tls.Config
		clientCfg *tls.Config
		wantOK    bool
	}{
		{"authorized exact SPIFFE IDs", srvCfg, cliCfg, true},
		{
			"authorized trust domain",
			mustTLSConfig(t, spiffe.ServerTLSConfig, creds["ao"].opts(spiffe.TrustDomain)),
			mustTLSConfig(t, spiffe.ClientTLSConfig, creds["other"].opts(spiffe.TrustDomain)),
			true,
		},
		{"missing client cert", srvCfg, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: "ao"}, false},
		{"untrusted CA client", srvCfg, mustTLSConfig(t, spiffe.ClientTLSConfig, untrustedClient.opts("", serverID)), false},
		{"untrusted CA server", mustTLSConfig(t, spiffe.ServerTLSConfig, untrustedServer.opts("", clientID)), cliCfg, false},
		{"unauthorized client SPIFFE ID", srvCfg, mustTLSConfig(t, spiffe.ClientTLSConfig, creds["other"].opts("", serverID)), false},
		{"unauthorized server SPIFFE ID", srvCfg, mustTLSConfig(t, spiffe.ClientTLSConfig, creds["ao-cli"].opts("", otherID)), false},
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

	t.Run("reloads rotated SVIDs and bundle from disk", func(t *testing.T) {
		ss1, cs1, sErr, cErr := runMTLSHandshake(srvCfg, cliCfg)
		if sErr != nil || cErr != nil {
			t.Fatalf("initial handshake failed: server=%v client=%v", sErr, cErr)
		}
		for _, sa := range []string{"ao", "ao-cli"} {
			for _, pair := range [][2]string{
				{otherCA[sa].cert, creds[sa].cert},
				{otherCA[sa].key, creds[sa].key},
				{otherCA[sa].bundle, creds[sa].bundle},
			} {
				data, err := os.ReadFile(pair[0])
				if err != nil {
					t.Fatalf("read %s: %v", pair[0], err)
				}
				writeTestFile(t, pair[1], data)
			}
		}
		ss2, cs2, sErr, cErr := runMTLSHandshake(srvCfg, cliCfg)
		if sErr != nil || cErr != nil {
			t.Fatalf("post-rotation handshake failed: server=%v client=%v", sErr, cErr)
		}
		if ss2.PeerCertificates[0].SerialNumber.Cmp(ss1.PeerCertificates[0].SerialNumber) == 0 {
			t.Error("server did not observe rotated client SVID")
		}
		if cs2.PeerCertificates[0].SerialNumber.Cmp(cs1.PeerCertificates[0].SerialNumber) == 0 {
			t.Error("client did not observe rotated server SVID")
		}
	})

	t.Run("rejects invalid options", func(t *testing.T) {
		missing := credFiles{cert: filepath.Join(t.TempDir(), "missing.pem"), key: creds["ao"].key, bundle: creds["ao"].bundle}
		invalid := []spiffe.TLSOptions{
			creds["ao"].opts(""),
			creds["ao"].opts("", "spiffe://cluster.local"),
			creds["ao"].opts("other.local", clientID),
			missing.opts(spiffe.TrustDomain),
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
