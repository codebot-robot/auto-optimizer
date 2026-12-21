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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newFakeClient(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 to scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(funcs).WithObjects(objects...).Build()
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

func makeSelfSignedCA(t *testing.T, notBefore, notAfter time.Time, isCA bool) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	keyUsage := x509.KeyUsageDigitalSignature
	if isCA {
		keyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	}
	tmpl := &x509.Certificate{
		Subject:               pkix.Name{CommonName: spiffe.AuthoritySecretName},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  isCA,
		KeyUsage:              keyUsage,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyBytes, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
}

func verifySVID(t *testing.T, secret *corev1.Secret, bundlePEM, wantURI string, wantDNS []string, at time.Time) *x509.Certificate {
	t.Helper()
	certPEM := secret.Data[spiffe.SVIDCertDataKey]
	keyPEM := secret.Data[spiffe.SVIDKeyDataKey]
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatalf("invalid SVID keypair: %v", err)
	}
	cert := parseCert(t, certPEM)
	if cert.SerialNumber == nil || cert.SerialNumber.Sign() <= 0 {
		t.Errorf("expected positive serial number, got %v", cert.SerialNumber)
	}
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
	c := newFakeClient(t, interceptor.Funcs{})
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

	// Authority Secret exists only in AuthorityNamespace with a valid keypair.
	var authSecret corev1.Secret
	mustGet(t, c, "ao-system", spiffe.AuthoritySecretName, &authSecret)
	if _, err := tls.X509KeyPair(authSecret.Data[spiffe.AuthorityCertDataKey], authSecret.Data[spiffe.AuthorityKeyDataKey]); err != nil {
		t.Fatalf("invalid authority keypair: %v", err)
	}
	caCert := parseCert(t, authSecret.Data[spiffe.AuthorityCertDataKey])
	if !caCert.IsCA || len(caCert.URIs) != 1 || caCert.URIs[0].String() != "spiffe://cluster.local" || caCert.SerialNumber.Sign() <= 0 {
		t.Fatalf("unexpected CA cert: IsCA=%v URIs=%v Serial=%v", caCert.IsCA, caCert.URIs, caCert.SerialNumber)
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

func TestEnsureCredentials_RenewalAndClamping(t *testing.T) {
	ctx := t.Context()
	c := newFakeClient(t, interceptor.Funcs{})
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
	if authAfter.ResourceVersion != authBefore.ResourceVersion || betaAfter.ResourceVersion != betaBefore.ResourceVersion {
		t.Errorf("authority or valid beta SVID modified during alpha renewal")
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

	// Short-lived CA clamps issued SVID NotAfter to the CA's NotAfter.
	caExpiry := start.Add(15 * 24 * time.Hour)
	shortCert, shortKey := makeSelfSignedCA(t, start, caExpiry, true)
	shortCA := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: spiffe.AuthoritySecretName, Namespace: "short-ca"},
		Data:       map[string][]byte{spiffe.AuthorityCertDataKey: shortCert, spiffe.AuthorityKeyDataKey: shortKey},
	}
	sc := newFakeClient(t, interceptor.Funcs{}, shortCA)
	shortOpts := spiffe.Options{
		AuthorityNamespace: "short-ca",
		Now:                func() time.Time { return start },
		Identities:         []spiffe.Identity{{Namespace: "short-ca", ServiceAccount: "ao"}},
	}
	if err := spiffe.EnsureCredentials(ctx, sc, shortOpts); err != nil {
		t.Fatalf("short CA EnsureCredentials: %v", err)
	}
	var clampedSVID corev1.Secret
	mustGet(t, sc, "short-ca", "ao-svid", &clampedSVID)
	clampedCert := verifySVID(t, &clampedSVID, string(shortCert), "spiffe://cluster.local/ns/short-ca/sa/ao",
		[]string{"ao", "ao.short-ca", "ao.short-ca.svc", "ao.short-ca.svc.cluster.local"}, start)
	if !clampedCert.NotAfter.Equal(caExpiry) {
		t.Fatalf("clamped NotAfter = %v, want %v", clampedCert.NotAfter, caExpiry)
	}
}

func TestEnsureCredentials_DriftHealing(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c := newFakeClient(t, interceptor.Funcs{})
	opts := spiffe.Options{
		AuthorityNamespace: "ao-system",
		Now:                func() time.Time { return now },
		Identities:         []spiffe.Identity{{Namespace: "ao-system", ServiceAccount: "ao"}},
	}
	if err := spiffe.EnsureCredentials(ctx, c, opts); err != nil {
		t.Fatalf("initial run: %v", err)
	}

	// Drift 1: ServiceName changes -> SVID reissued with new DNS SANs.
	opts.Identities[0].ServiceName = "ao-api"
	if err := spiffe.EnsureCredentials(ctx, c, opts); err != nil {
		t.Fatalf("service drift run: %v", err)
	}
	var bundle corev1.ConfigMap
	var svid corev1.Secret
	mustGet(t, c, "ao-system", spiffe.BundleConfigMapName, &bundle)
	mustGet(t, c, "ao-system", "ao-svid", &svid)
	verifySVID(t, &svid, bundle.Data[spiffe.BundleDataKey], "spiffe://cluster.local/ns/ao-system/sa/ao",
		[]string{"ao-api", "ao-api.ao-system", "ao-api.ao-system.svc", "ao-api.ao-system.svc.cluster.local"}, now)

	// Drift 2: SVID key/cert mismatch and stale bundle are both healed.
	otherCert, otherKey := makeSelfSignedCA(t, now.Add(-time.Hour), now.Add(24*time.Hour), true)
	bundle.Data[spiffe.BundleDataKey] = string(otherCert)
	if err := c.Update(ctx, &bundle); err != nil {
		t.Fatalf("corrupt bundle: %v", err)
	}
	svid.Data[spiffe.SVIDKeyDataKey] = otherKey
	if err := c.Update(ctx, &svid); err != nil {
		t.Fatalf("mismatched SVID key: %v", err)
	}
	if err := spiffe.EnsureCredentials(ctx, c, opts); err != nil {
		t.Fatalf("heal drift run: %v", err)
	}
	mustGet(t, c, "ao-system", spiffe.BundleConfigMapName, &bundle)
	mustGet(t, c, "ao-system", "ao-svid", &svid)
	verifySVID(t, &svid, bundle.Data[spiffe.BundleDataKey], "spiffe://cluster.local/ns/ao-system/sa/ao",
		[]string{"ao-api", "ao-api.ao-system", "ao-api.ao-system.svc", "ao-api.ao-system.svc.cluster.local"}, now)

	// Drift 3: CA rotation replaces authority Secret -> bundle and SVID both reconcile to the new CA.
	var auth corev1.Secret
	mustGet(t, c, "ao-system", spiffe.AuthoritySecretName, &auth)
	auth.Data = map[string][]byte{spiffe.AuthorityCertDataKey: otherCert, spiffe.AuthorityKeyDataKey: otherKey}
	if err := c.Update(ctx, &auth); err != nil {
		t.Fatalf("rotate authority: %v", err)
	}
	if err := spiffe.EnsureCredentials(ctx, c, opts); err != nil {
		t.Fatalf("post-rotation run: %v", err)
	}
	mustGet(t, c, "ao-system", spiffe.BundleConfigMapName, &bundle)
	mustGet(t, c, "ao-system", "ao-svid", &svid)
	if bundle.Data[spiffe.BundleDataKey] != string(otherCert) {
		t.Fatalf("bundle was not updated to rotated CA")
	}
	verifySVID(t, &svid, string(otherCert), "spiffe://cluster.local/ns/ao-system/sa/ao",
		[]string{"ao-api", "ao-api.ao-system", "ao-api.ao-system.svc", "ao-api.ao-system.svc.cluster.local"}, now)
}

func TestEnsureCredentials_AlreadyExistsConvergence(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	opts := spiffe.Options{
		AuthorityNamespace: "ao-system",
		Now:                func() time.Time { return now },
		Identities:         []spiffe.Identity{{Namespace: "ao-system", ServiceAccount: "ao"}},
	}

	// Pre-generate winning credentials in a separate fake client.
	winner := newFakeClient(t, interceptor.Funcs{})
	if err := spiffe.EnsureCredentials(ctx, winner, opts); err != nil {
		t.Fatalf("winner EnsureCredentials: %v", err)
	}
	var winAuth, winSVID corev1.Secret
	var winBundle corev1.ConfigMap
	mustGet(t, winner, "ao-system", spiffe.AuthoritySecretName, &winAuth)
	mustGet(t, winner, "ao-system", spiffe.BundleConfigMapName, &winBundle)
	mustGet(t, winner, "ao-system", "ao-svid", &winSVID)
	winAuth.ResourceVersion, winBundle.ResourceVersion, winSVID.ResourceVersion = "", "", ""

	// Intercept every first Create to race-insert the winner's object before letting Create fail with AlreadyExists.
	raced := map[string]bool{}
	c := newFakeClient(t, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, createOpts ...client.CreateOption) error {
			key := obj.GetName()
			if !raced[key] {
				raced[key] = true
				switch key {
				case spiffe.AuthoritySecretName:
					_ = cl.Create(ctx, winAuth.DeepCopy())
				case spiffe.BundleConfigMapName:
					_ = cl.Create(ctx, winBundle.DeepCopy())
				case "ao-svid":
					_ = cl.Create(ctx, winSVID.DeepCopy())
				}
			}
			return cl.Create(ctx, obj, createOpts...)
		},
	})

	if err := spiffe.EnsureCredentials(ctx, c, opts); err != nil {
		t.Fatalf("EnsureCredentials failed to converge on AlreadyExists: %v", err)
	}
	for _, name := range []string{spiffe.AuthoritySecretName, spiffe.BundleConfigMapName, "ao-svid"} {
		if !raced[name] {
			t.Fatalf("expected AlreadyExists race for %q", name)
		}
	}
	var gotAuth, gotSVID corev1.Secret
	var gotBundle corev1.ConfigMap
	mustGet(t, c, "ao-system", spiffe.AuthoritySecretName, &gotAuth)
	mustGet(t, c, "ao-system", spiffe.BundleConfigMapName, &gotBundle)
	mustGet(t, c, "ao-system", "ao-svid", &gotSVID)
	if string(gotAuth.Data[spiffe.AuthorityCertDataKey]) != string(winAuth.Data[spiffe.AuthorityCertDataKey]) {
		t.Fatalf("expected convergence onto winning authority cert")
	}
	verifySVID(t, &gotSVID, gotBundle.Data[spiffe.BundleDataKey], "spiffe://cluster.local/ns/ao-system/sa/ao",
		[]string{"ao", "ao.ao-system", "ao.ao-system.svc", "ao.ao-system.svc.cluster.local"}, now)
}

func TestEnsureCredentials_AuthorityErrors(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	certA, _ := makeSelfSignedCA(t, now.Add(-time.Hour), now.Add(24*time.Hour), true)
	_, keyB := makeSelfSignedCA(t, now.Add(-time.Hour), now.Add(24*time.Hour), true)
	nonCACert, nonCAKey := makeSelfSignedCA(t, now.Add(-time.Hour), now.Add(24*time.Hour), false)
	expiredCert, expiredKey := makeSelfSignedCA(t, now.Add(-48*time.Hour), now.Add(-time.Hour), true)

	cases := []struct {
		name string
		data map[string][]byte
	}{
		{
			name: "corrupt authority even with existing bundle and SVID",
			data: map[string][]byte{spiffe.AuthorityKeyDataKey: []byte("bad"), spiffe.AuthorityCertDataKey: []byte("bad")},
		},
		{
			name: "mismatched key and cert",
			data: map[string][]byte{spiffe.AuthorityCertDataKey: certA, spiffe.AuthorityKeyDataKey: keyB},
		},
		{
			name: "non-CA certificate",
			data: map[string][]byte{spiffe.AuthorityCertDataKey: nonCACert, spiffe.AuthorityKeyDataKey: nonCAKey},
		},
		{
			name: "expired CA",
			data: map[string][]byte{spiffe.AuthorityCertDataKey: expiredCert, spiffe.AuthorityKeyDataKey: expiredKey},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newFakeClient(t, interceptor.Funcs{})
			opts := spiffe.Options{
				AuthorityNamespace: "ao-system",
				Now:                func() time.Time { return now },
				Identities:         []spiffe.Identity{{Namespace: "ao-system", ServiceAccount: "ao"}},
			}
			// Seed valid bundle and SVID first to prove the fast path cannot bypass authority validation.
			if err := spiffe.EnsureCredentials(ctx, c, opts); err != nil {
				t.Fatalf("seed credentials: %v", err)
			}
			var auth corev1.Secret
			mustGet(t, c, "ao-system", spiffe.AuthoritySecretName, &auth)
			auth.Data = tc.data
			if err := c.Update(ctx, &auth); err != nil {
				t.Fatalf("replace authority secret: %v", err)
			}
			err := spiffe.EnsureCredentials(ctx, c, opts)
			if err == nil || !strings.Contains(err.Error(), spiffe.AuthoritySecretName) {
				t.Fatalf("expected error naming %q, got %v", spiffe.AuthoritySecretName, err)
			}
		})
	}
}

func TestValidationAndInjection(t *testing.T) {
	spiffeCases := []struct {
		td, ns, sa string
	}{
		{"", "ns", "sa"},
		{"CLUSTER.LOCAL", "ns", "sa"},
		{"user@cluster.local", "ns", "sa"},
		{"cluster.local:8443", "ns", "sa"},
		{"cluster.local/evil", "ns", "sa"},
		{"cluster.local", "a/sa/admin#", "ignored"},
		{"cluster.local", "ns?q=1", "sa"},
		{"cluster.local", "ns", "sa/extra"},
		{"cluster.local", "ns", "sa#frag"},
		{"cluster.local", "Upper", "sa"},
	}
	for _, tc := range spiffeCases {
		if u, err := spiffe.SPIFFEID(tc.td, tc.ns, tc.sa); err == nil {
			t.Errorf("SPIFFEID(%q, %q, %q) = %q, want error", tc.td, tc.ns, tc.sa, u)
		}
	}

	if _, err := spiffe.ServiceDNSNames("a.b", "ns"); err == nil {
		t.Errorf("ServiceDNSNames accepted dotted service name")
	}
	if _, err := spiffe.ServiceDNSNames("svc", "ns/bad"); err == nil {
		t.Errorf("ServiceDNSNames accepted slash in namespace")
	}

	ctx := t.Context()
	optionCases := []spiffe.Options{
		{Identities: []spiffe.Identity{{Namespace: "ns", ServiceAccount: "sa"}}},
		{AuthorityNamespace: "ao-system"},
		{AuthorityNamespace: "ao-system", RenewBefore: -time.Hour, Identities: []spiffe.Identity{{Namespace: "ns", ServiceAccount: "sa"}}},
		{
			AuthorityNamespace: "ao-system",
			Identities: []spiffe.Identity{
				{Namespace: "ns", ServiceAccount: "sa-1", SecretName: "shared"},
				{Namespace: "ns", ServiceAccount: "sa-2", SecretName: "shared"},
			},
		},
	}
	for _, opts := range optionCases {
		if err := spiffe.EnsureCredentials(ctx, nil, opts); err == nil {
			t.Errorf("EnsureCredentials(%+v) succeeded, want error", opts)
		}
	}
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
	want := []spiffe.Identity{
		{Namespace: "ns-a", ServiceAccount: "app-a"},
		{Namespace: "ns-b", ServiceAccount: "app-b", SecretName: "custom-svid", BundleConfigMapName: "custom-bundle", ServiceName: "app-b-svc"},
	}
	if opts.AuthorityNamespace != "ao-system" || opts.RenewBefore != 24*time.Hour || !slices.Equal(opts.Identities, want) {
		t.Fatalf("unexpected options: %+v", opts)
	}

	// Verify identity flag String() includes optional fields and round-trips through Set().
	serialized := fs.Lookup("identity").Value.String()
	var roundTripped spiffe.Options
	fs2 := flag.NewFlagSet("roundtrip", flag.ContinueOnError)
	spiffe.BindFlags(fs2, &roundTripped)
	if err := fs2.Parse([]string{"--identity=" + serialized}); err != nil {
		t.Fatalf("round-trip parse %q: %v", serialized, err)
	}
	if !slices.Equal(roundTripped.Identities, want) {
		t.Fatalf("round-tripped Identities = %+v, want %+v", roundTripped.Identities, want)
	}

	invalid := []string{
		"",
		"namespace=ns-a",
		"service-account=app-a",
		"namespace=ns-a,service-account=app-a,unknown=val",
		"namespace=ns-a,namespace=ns-b,service-account=app-a",
		"namespace=,service-account=app-a",
		"namespace=a/sa/admin#,service-account=app-a",
		"namespace=ns-a,service-account=app-a,service=bad.svc",
		"not-a-key-value",
	}
	for _, spec := range invalid {
		if _, err := spiffe.ParseIdentity(spec); err == nil {
			t.Errorf("ParseIdentity(%q) succeeded, want error", spec)
		}
	}
}
