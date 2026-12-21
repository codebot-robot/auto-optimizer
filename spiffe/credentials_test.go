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
	"encoding/pem"
	"flag"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gke-labs/auto-optimizer/spiffe"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newFakeClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 to scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func mustGet(t *testing.T, c client.Client, ns, name string, obj client.Object) {
	t.Helper()
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: name}, obj); err != nil {
		t.Fatalf("get %s/%s: %v", ns, name, err)
	}
}

func parseCert(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatalf("failed to decode certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return cert
}

func verifySVID(t *testing.T, secret *corev1.Secret, bundlePEM, wantURI string, wantDNS []string, at time.Time) *x509.Certificate {
	t.Helper()
	certPEM := secret.Data[spiffe.SVIDCertDataKey]
	keyPEM := secret.Data[spiffe.SVIDKeyDataKey]
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatalf("invalid SVID keypair: %v", err)
	}
	cert := parseCert(t, certPEM)
	if cert.IsCA || cert.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		t.Fatalf("expected non-CA leaf cert with digitalSignature, got IsCA=%v KeyUsage=%v", cert.IsCA, cert.KeyUsage)
	}
	if len(cert.URIs) != 1 || cert.URIs[0].String() != wantURI {
		t.Errorf("SVID URIs = %v, want [%s]", cert.URIs, wantURI)
	}
	if !slices.Equal(cert.DNSNames, wantDNS) {
		t.Errorf("SVID DNSNames = %v, want %v", cert.DNSNames, wantDNS)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(bundlePEM)) {
		t.Fatalf("append bundle cert to root pool")
	}
	if _, err := cert.Verify(x509.VerifyOptions{
		Roots:       roots,
		CurrentTime: at,
		DNSName:     wantDNS[len(wantDNS)-1],
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}); err != nil {
		t.Fatalf("verify SVID against trust bundle: %v", err)
	}
	return cert
}

func TestEnsureCredentials_IssuanceAndReuse(t *testing.T) {
	ctx := t.Context()
	c := newFakeClient(t)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	opts := spiffe.Options{
		AuthorityNamespace: "ao-system",
		Now:                func() time.Time { return now },
		Identities: []spiffe.Identity{
			{Namespace: "ao-system", ServiceAccount: "ao"},
			{
				Namespace:           "ao-clients",
				ServiceAccount:      "cli",
				SecretName:          "cli-tls",
				BundleConfigMapName: "custom-bundle",
				ServiceName:         "cli-svc",
			},
		},
	}

	if err := spiffe.EnsureCredentials(ctx, c, opts); err != nil {
		t.Fatalf("initial EnsureCredentials: %v", err)
	}

	// Authority Secret exists only in AuthorityNamespace.
	var authSecret corev1.Secret
	mustGet(t, c, "ao-system", spiffe.AuthoritySecretName, &authSecret)
	caCert := parseCert(t, authSecret.Data[spiffe.AuthorityCertDataKey])
	if !caCert.IsCA || len(caCert.URIs) != 1 || caCert.URIs[0].String() != "spiffe://cluster.local" {
		t.Fatalf("unexpected CA cert: IsCA=%v URIs=%v", caCert.IsCA, caCert.URIs)
	}
	var leaked corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "ao-clients", Name: spiffe.AuthoritySecretName}, &leaked); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no authority secret in workload namespace, got err=%v", err)
	}

	// Both workload namespaces receive the same trust bundle ConfigMap.
	var aoBundle, cliBundle corev1.ConfigMap
	mustGet(t, c, "ao-system", spiffe.BundleConfigMapName, &aoBundle)
	mustGet(t, c, "ao-clients", "custom-bundle", &cliBundle)
	bundlePEM := aoBundle.Data[spiffe.BundleDataKey]
	if bundlePEM == "" || bundlePEM != cliBundle.Data[spiffe.BundleDataKey] {
		t.Fatalf("trust bundles missing or mismatched")
	}

	// Both workload SVIDs have expected SPIFFE URIs, Service DNS SANs, and chain to the bundle.
	var aoSVID, cliSVID corev1.Secret
	mustGet(t, c, "ao-system", "ao-svid", &aoSVID)
	mustGet(t, c, "ao-clients", "cli-tls", &cliSVID)
	verifySVID(t, &aoSVID, bundlePEM, "spiffe://cluster.local/ns/ao-system/sa/ao",
		[]string{"ao", "ao.ao-system", "ao.ao-system.svc", "ao.ao-system.svc.cluster.local"}, now)
	verifySVID(t, &cliSVID, bundlePEM, "spiffe://cluster.local/ns/ao-clients/sa/cli",
		[]string{"cli-svc", "cli-svc.ao-clients", "cli-svc.ao-clients.svc", "cli-svc.ao-clients.svc.cluster.local"}, now)

	// Re-running leaves all existing objects untouched.
	authRV, bundleRV, aoRV, cliRV := authSecret.ResourceVersion, aoBundle.ResourceVersion, aoSVID.ResourceVersion, cliSVID.ResourceVersion
	if err := spiffe.EnsureCredentials(ctx, c, opts); err != nil {
		t.Fatalf("second EnsureCredentials: %v", err)
	}
	mustGet(t, c, "ao-system", spiffe.AuthoritySecretName, &authSecret)
	mustGet(t, c, "ao-system", spiffe.BundleConfigMapName, &aoBundle)
	mustGet(t, c, "ao-system", "ao-svid", &aoSVID)
	mustGet(t, c, "ao-clients", "cli-tls", &cliSVID)
	if authSecret.ResourceVersion != authRV || aoBundle.ResourceVersion != bundleRV ||
		aoSVID.ResourceVersion != aoRV || cliSVID.ResourceVersion != cliRV {
		t.Fatalf("objects changed on idempotent re-run")
	}

	// Deleting one SVID reissues it with the existing authority.
	oldCertPEM := string(aoSVID.Data[spiffe.SVIDCertDataKey])
	if err := c.Delete(ctx, &aoSVID); err != nil {
		t.Fatalf("delete ao SVID: %v", err)
	}
	if err := spiffe.EnsureCredentials(ctx, c, opts); err != nil {
		t.Fatalf("reissue EnsureCredentials: %v", err)
	}
	var reissued corev1.Secret
	mustGet(t, c, "ao-system", "ao-svid", &reissued)
	if string(reissued.Data[spiffe.SVIDCertDataKey]) == oldCertPEM {
		t.Fatalf("expected newly issued SVID certificate")
	}
	verifySVID(t, &reissued, bundlePEM, "spiffe://cluster.local/ns/ao-system/sa/ao",
		[]string{"ao", "ao.ao-system", "ao.ao-system.svc", "ao.ao-system.svc.cluster.local"}, now)
}

func TestEnsureCredentials_Renewal(t *testing.T) {
	ctx := t.Context()
	c := newFakeClient(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	alpha := spiffe.Identity{Namespace: "ns-a", ServiceAccount: "alpha"}
	beta := spiffe.Identity{Namespace: "ns-b", ServiceAccount: "beta"}

	if err := spiffe.EnsureCredentials(ctx, c, spiffe.Options{
		AuthorityNamespace: "ao-system",
		Now:                func() time.Time { return start },
		Identities:         []spiffe.Identity{alpha},
	}); err != nil {
		t.Fatalf("issue alpha: %v", err)
	}
	if err := spiffe.EnsureCredentials(ctx, c, spiffe.Options{
		AuthorityNamespace: "ao-system",
		Now:                func() time.Time { return start.Add(180 * 24 * time.Hour) },
		Identities:         []spiffe.Identity{alpha, beta},
	}); err != nil {
		t.Fatalf("issue beta: %v", err)
	}

	var authBefore, alphaBefore, betaBefore corev1.Secret
	var bundleBefore corev1.ConfigMap
	mustGet(t, c, "ao-system", spiffe.AuthoritySecretName, &authBefore)
	mustGet(t, c, "ns-a", spiffe.BundleConfigMapName, &bundleBefore)
	mustGet(t, c, "ns-a", "alpha-svid", &alphaBefore)
	mustGet(t, c, "ns-b", "beta-svid", &betaBefore)

	// At T0 + 350d, alpha has 15d remaining (<= 30d) while beta has 195d remaining.
	renewTime := start.Add(350 * 24 * time.Hour)
	renewOpts := spiffe.Options{
		AuthorityNamespace: "ao-system",
		RenewBefore:        30 * 24 * time.Hour,
		Now:                func() time.Time { return renewTime },
		Identities:         []spiffe.Identity{alpha, beta},
	}
	if err := spiffe.EnsureCredentials(ctx, c, renewOpts); err != nil {
		t.Fatalf("renewal run: %v", err)
	}

	var authAfter, alphaAfter, betaAfter corev1.Secret
	mustGet(t, c, "ao-system", spiffe.AuthoritySecretName, &authAfter)
	mustGet(t, c, "ns-a", "alpha-svid", &alphaAfter)
	mustGet(t, c, "ns-b", "beta-svid", &betaAfter)

	if authAfter.ResourceVersion != authBefore.ResourceVersion {
		t.Errorf("authority secret modified during SVID renewal")
	}
	if betaAfter.ResourceVersion != betaBefore.ResourceVersion {
		t.Errorf("valid beta SVID modified during alpha renewal")
	}
	if alphaAfter.ResourceVersion == alphaBefore.ResourceVersion {
		t.Fatalf("near-expiry alpha SVID was not renewed")
	}
	renewed := verifySVID(t, &alphaAfter, bundleBefore.Data[spiffe.BundleDataKey],
		"spiffe://cluster.local/ns/ns-a/sa/alpha",
		[]string{"alpha", "alpha.ns-a", "alpha.ns-a.svc", "alpha.ns-a.svc.cluster.local"}, renewTime)
	if !renewed.NotAfter.After(renewTime.Add(300 * 24 * time.Hour)) {
		t.Errorf("renewed NotAfter = %v, want > %v", renewed.NotAfter, renewTime.Add(300*24*time.Hour))
	}

	// Re-running immediately after renewal is idempotent.
	renewedRV := alphaAfter.ResourceVersion
	if err := spiffe.EnsureCredentials(ctx, c, renewOpts); err != nil {
		t.Fatalf("post-renewal run: %v", err)
	}
	mustGet(t, c, "ns-a", "alpha-svid", &alphaAfter)
	if alphaAfter.ResourceVersion != renewedRV {
		t.Errorf("renewed alpha SVID modified on immediate re-run")
	}
}

func TestEnsureCredentials_Errors(t *testing.T) {
	ctx := t.Context()

	validationCases := []struct {
		name string
		opts spiffe.Options
	}{
		{
			name: "missing authority namespace",
			opts: spiffe.Options{Identities: []spiffe.Identity{{Namespace: "ns", ServiceAccount: "sa"}}},
		},
		{
			name: "missing identities",
			opts: spiffe.Options{AuthorityNamespace: "ao-system"},
		},
		{
			name: "negative renew-before",
			opts: spiffe.Options{
				AuthorityNamespace: "ao-system",
				RenewBefore:        -time.Hour,
				Identities:         []spiffe.Identity{{Namespace: "ns", ServiceAccount: "sa"}},
			},
		},
		{
			name: "duplicate target secret",
			opts: spiffe.Options{
				AuthorityNamespace: "ao-system",
				Identities: []spiffe.Identity{
					{Namespace: "ns", ServiceAccount: "sa-1", SecretName: "shared"},
					{Namespace: "ns", ServiceAccount: "sa-2", SecretName: "shared"},
				},
			},
		},
	}
	for _, tc := range validationCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := spiffe.EnsureCredentials(ctx, nil, tc.opts); err == nil {
				t.Fatalf("expected error, got nil")
			}
		})
	}

	t.Run("corrupt authority secret", func(t *testing.T) {
		corrupt := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: spiffe.AuthoritySecretName, Namespace: "ao-system"},
			Data: map[string][]byte{
				spiffe.AuthorityKeyDataKey:  []byte("bad-key"),
				spiffe.AuthorityCertDataKey: []byte("bad-cert"),
			},
		}
		err := spiffe.EnsureCredentials(ctx, newFakeClient(t, corrupt), spiffe.Options{
			AuthorityNamespace: "ao-system",
			Identities:         []spiffe.Identity{{Namespace: "ao-system", ServiceAccount: "ao"}},
		})
		if err == nil || !strings.Contains(err.Error(), spiffe.AuthoritySecretName) {
			t.Fatalf("expected error naming %q, got %v", spiffe.AuthoritySecretName, err)
		}
	})
}

func TestBindFlagsAndParseIdentity(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "ao-system")
	opts := spiffe.DefaultOptions()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	spiffe.BindFlags(fs, &opts)

	err := fs.Parse([]string{
		"--renew-before=24h",
		"--identity=namespace=ns-a,service-account=app-a",
		"--identity=namespace=ns-b,service-account=app-b,secret=custom-svid,bundle-configmap=custom-bundle,service=app-b-svc",
	})
	if err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	if opts.AuthorityNamespace != "ao-system" || opts.RenewBefore != 24*time.Hour {
		t.Fatalf("unexpected options: %+v", opts)
	}
	want := []spiffe.Identity{
		{Namespace: "ns-a", ServiceAccount: "app-a"},
		{Namespace: "ns-b", ServiceAccount: "app-b", SecretName: "custom-svid", BundleConfigMapName: "custom-bundle", ServiceName: "app-b-svc"},
	}
	if !slices.Equal(opts.Identities, want) {
		t.Fatalf("Identities = %+v, want %+v", opts.Identities, want)
	}

	invalid := []string{
		"",
		"namespace=ns-a",
		"service-account=app-a",
		"namespace=ns-a,service-account=app-a,unknown=val",
		"namespace=ns-a,namespace=ns-b,service-account=app-a",
		"namespace=,service-account=app-a",
		"not-a-key-value",
	}
	for _, spec := range invalid {
		if _, err := spiffe.ParseIdentity(spec); err == nil {
			t.Errorf("ParseIdentity(%q) succeeded, want error", spec)
		}
	}
}
