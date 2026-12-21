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

package spiffe

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// TLSOptions configures file-backed SPIFFE mTLS credentials and peer
// authorization.
type TLSOptions struct {
	// CertFile is the path to the PEM-encoded X.509-SVID certificate chain.
	CertFile string
	// KeyFile is the path to the PEM-encoded X.509-SVID private key.
	KeyFile string
	// BundleFile is the path to the PEM-encoded trust bundle.
	BundleFile string
	// AllowedIDs restricts peers to exact workload SPIFFE ID URIs. When empty,
	// TrustDomain authorizes any valid workload SPIFFE ID in that trust domain.
	AllowedIDs []string
	// TrustDomain authorizes any peer with a valid workload SPIFFE ID in this
	// trust domain when AllowedIDs is empty. When both AllowedIDs and
	// TrustDomain are set, every allowed ID must belong to TrustDomain.
	TrustDomain string
}

// ServerTLSConfig returns a TLS 1.3 server configuration that requires and
// verifies client X.509-SVID certificates against the trust bundle and peer
// policy in opts. It validates the credential files immediately and reloads the
// server SVID and trust bundle from disk on each handshake.
func ServerTLSConfig(opts TLSOptions) (*tls.Config, error) {
	policy, err := prepareTLS(opts)
	if err != nil {
		return nil, err
	}

	base := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAndVerifyClientCert,
	}
	base.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		cert, roots, err := loadMaterial(opts.CertFile, opts.KeyFile, opts.BundleFile)
		if err != nil {
			return nil, err
		}
		cfg := base.Clone()
		cfg.GetConfigForClient = nil
		cfg.Certificates = []tls.Certificate{cert}
		cfg.ClientCAs = roots
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			return verifyPeer(cs.PeerCertificates, roots, x509.ExtKeyUsageClientAuth, policy)
		}
		return cfg, nil
	}
	return base, nil
}

// ClientTLSConfig returns a TLS 1.3 client configuration that presents the
// client X.509-SVID and verifies the server certificate chain against the trust
// bundle and peer policy in opts. It validates the credential files immediately
// and reloads the client SVID and trust bundle from disk on each handshake.
func ClientTLSConfig(opts TLSOptions) (*tls.Config, error) {
	policy, err := prepareTLS(opts)
	if err != nil {
		return nil, err
	}

	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		// SPIFFE verifies peers against the reloaded trust bundle and SPIFFE URI
		// SAN in VerifyConnection rather than matching DNS hostnames against
		// static RootCAs.
		InsecureSkipVerify: true,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
			if err != nil {
				return nil, fmt.Errorf("loading client SVID: %w", err)
			}
			return &cert, nil
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			roots, err := loadTrustBundle(opts.BundleFile)
			if err != nil {
				return err
			}
			return verifyPeer(cs.PeerCertificates, roots, x509.ExtKeyUsageServerAuth, policy)
		},
	}, nil
}

type peerPolicy struct {
	trustDomain string
	allowedIDs  map[string]struct{}
}

func prepareTLS(opts TLSOptions) (peerPolicy, error) {
	if opts.CertFile == "" || opts.KeyFile == "" || opts.BundleFile == "" {
		return peerPolicy{}, errors.New("cert, key, and bundle file paths are required")
	}
	if opts.TrustDomain != "" {
		if err := validateTrustDomain(opts.TrustDomain); err != nil {
			return peerPolicy{}, err
		}
	}
	if len(opts.AllowedIDs) == 0 && opts.TrustDomain == "" {
		return peerPolicy{}, errors.New("at least one allowed SPIFFE ID or a trust domain is required")
	}

	var allowed map[string]struct{}
	if len(opts.AllowedIDs) > 0 {
		allowed = make(map[string]struct{}, len(opts.AllowedIDs))
		for _, raw := range opts.AllowedIDs {
			u, err := url.Parse(raw)
			if err != nil || validateWorkloadSPIFFEID(u) != nil || u.String() != raw {
				return peerPolicy{}, fmt.Errorf("invalid allowed SPIFFE ID %q", raw)
			}
			if opts.TrustDomain != "" && u.Host != opts.TrustDomain {
				return peerPolicy{}, fmt.Errorf("allowed SPIFFE ID %q does not belong to trust domain %q", raw, opts.TrustDomain)
			}
			allowed[raw] = struct{}{}
		}
	}
	if _, _, err := loadMaterial(opts.CertFile, opts.KeyFile, opts.BundleFile); err != nil {
		return peerPolicy{}, err
	}
	return peerPolicy{trustDomain: opts.TrustDomain, allowedIDs: allowed}, nil
}

func (p peerPolicy) authorize(id *url.URL) error {
	if len(p.allowedIDs) > 0 {
		if _, ok := p.allowedIDs[id.String()]; !ok {
			return fmt.Errorf("peer SPIFFE ID %q is not allowed", id.String())
		}
		return nil
	}
	if id.Host != p.trustDomain {
		return fmt.Errorf("peer SPIFFE ID %q is not in trust domain %q", id.String(), p.trustDomain)
	}
	return nil
}

func verifyPeer(peerCerts []*x509.Certificate, roots *x509.CertPool, keyUsage x509.ExtKeyUsage, policy peerPolicy) error {
	if len(peerCerts) == 0 {
		return errors.New("peer presented no certificate")
	}
	leaf := peerCerts[0]
	if leaf.IsCA {
		return errors.New("peer certificate must not be a CA")
	}
	intermediates := x509.NewCertPool()
	for _, cert := range peerCerts[1:] {
		intermediates.AddCert(cert)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{keyUsage},
	}); err != nil {
		return fmt.Errorf("verifying peer certificate: %w", err)
	}
	if len(leaf.URIs) != 1 {
		return fmt.Errorf("peer certificate must have exactly one URI SAN, got %d", len(leaf.URIs))
	}
	if err := validateWorkloadSPIFFEID(leaf.URIs[0]); err != nil {
		return fmt.Errorf("invalid peer SPIFFE ID: %w", err)
	}
	return policy.authorize(leaf.URIs[0])
}

func validateWorkloadSPIFFEID(u *url.URL) error {
	if u == nil {
		return errors.New("SPIFFE ID is nil")
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if !strings.HasPrefix(u.Path, "/") || len(parts) != 4 || parts[0] != "ns" || parts[2] != "sa" {
		return fmt.Errorf("SPIFFE ID %q must match spiffe://<trust-domain>/ns/<namespace>/sa/<service-account>", u.String())
	}
	canonical, err := SPIFFEID(u.Host, parts[1], parts[3])
	if err != nil {
		return err
	}
	if u.String() != canonical.String() {
		return fmt.Errorf("invalid SPIFFE ID %q", u.String())
	}
	return nil
}

func loadMaterial(certFile, keyFile, bundleFile string) (tls.Certificate, *x509.CertPool, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("loading SVID keypair: %w", err)
	}
	roots, err := loadTrustBundle(bundleFile)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return cert, roots, nil
}

func loadTrustBundle(path string) (*x509.CertPool, error) {
	bundlePEM, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading trust bundle %q: %w", path, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundlePEM) {
		return nil, fmt.Errorf("trust bundle %q contains no valid PEM certificates", path)
	}
	return roots, nil
}
