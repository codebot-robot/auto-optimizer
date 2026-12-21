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

// Package spiffe provisions Secret-backed SPIFFE trust authorities and X.509-SVID credentials.
package spiffe

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// TrustDomain is the SPIFFE trust domain shared by workloads in this cluster.
	TrustDomain = "cluster.local"

	// ClusterDNSDomain is the DNS suffix of the Kubernetes cluster.
	ClusterDNSDomain = "cluster.local"

	// AuthorityLifetime is the validity period of the self-signed trust domain CA certificate.
	AuthorityLifetime = 10 * 365 * 24 * time.Hour

	// SVIDLifetime is the validity period of an issued X.509-SVID certificate.
	SVIDLifetime = 365 * 24 * time.Hour

	// DefaultRenewBefore is the remaining validity threshold at or below which EnsureCredentials renews an SVID.
	DefaultRenewBefore = 30 * 24 * time.Hour

	// AuthoritySecretName is the Secret name holding the trust domain CA certificate and private key.
	AuthoritySecretName = "spiffe-authority"

	// AuthorityKeyDataKey is the Secret data key holding the PEM-encoded CA private key.
	AuthorityKeyDataKey = "ca.key"

	// AuthorityCertDataKey is the Secret data key holding the PEM-encoded CA certificate.
	AuthorityCertDataKey = "ca.crt"

	// BundleConfigMapName is the default ConfigMap name holding the trust bundle.
	BundleConfigMapName = "spiffe-bundle"

	// BundleDataKey is the ConfigMap data key holding the PEM-encoded trust bundle.
	BundleDataKey = "bundle.pem"

	// SVIDCertDataKey is the Secret data key holding the PEM-encoded X.509-SVID certificate.
	SVIDCertDataKey = "svid.pem"

	// SVIDKeyDataKey is the Secret data key holding the PEM-encoded X.509-SVID private key.
	SVIDKeyDataKey = "svid_key.pem"
)

// Identity defines a workload identity whose X.509-SVID and trust bundle EnsureCredentials manages.
type Identity struct {
	// Namespace is the Kubernetes namespace of the workload.
	Namespace string
	// ServiceAccount is the Kubernetes ServiceAccount name for the workload.
	ServiceAccount string
	// SecretName is the target SVID Secret name. Defaults to "<ServiceAccount>-svid".
	SecretName string
	// BundleConfigMapName is the target trust bundle ConfigMap name in Namespace. Defaults to BundleConfigMapName.
	BundleConfigMapName string
	// ServiceName is the Kubernetes Service name used for DNS SANs. Defaults to ServiceAccount.
	ServiceName string
}

// Options configures EnsureCredentials.
type Options struct {
	// AuthorityNamespace is the namespace that holds the trust domain CA Secret.
	AuthorityNamespace string
	// RenewBefore renews existing SVIDs whose remaining validity is at or below this duration.
	// Defaults to DefaultRenewBefore when zero.
	RenewBefore time.Duration
	// Now returns the current time. Defaults to time.Now when nil.
	Now func() time.Time
	// Identities lists the workload identities to issue.
	Identities []Identity
}

// SPIFFEID returns the SPIFFE ID URI for a ServiceAccount in the given trust domain and namespace.
func SPIFFEID(trustDomain, namespace, serviceAccount string) (*url.URL, error) {
	if err := validateTrustDomain(trustDomain); err != nil {
		return nil, err
	}
	if err := validateDNS1123Label("namespace", namespace); err != nil {
		return nil, err
	}
	if err := validateDNS1123Subdomain("serviceAccount", serviceAccount); err != nil {
		return nil, err
	}
	expectedPath := fmt.Sprintf("/ns/%s/sa/%s", namespace, serviceAccount)
	u, err := url.Parse(fmt.Sprintf("spiffe://%s%s", trustDomain, expectedPath))
	if err != nil {
		return nil, err
	}
	if u.Scheme != "spiffe" || u.User != nil || u.Host != trustDomain || u.Port() != "" ||
		u.Path != expectedPath || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" {
		return nil, fmt.Errorf("invalid SPIFFE ID %q", u.String())
	}
	return u, nil
}

// ServiceClusterDNSName returns the cluster-qualified DNS name for a Kubernetes Service.
func ServiceClusterDNSName(serviceName, namespace string) (string, error) {
	if err := validateDNS1123Label("namespace", namespace); err != nil {
		return "", err
	}
	if err := validateDNS1123Label("serviceName", serviceName); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s.%s.svc.%s", serviceName, namespace, ClusterDNSDomain), nil
}

// ServiceDNSNames returns the Kubernetes Service DNS names for serviceName in namespace.
func ServiceDNSNames(serviceName, namespace string) ([]string, error) {
	clusterDNS, err := ServiceClusterDNSName(serviceName, namespace)
	if err != nil {
		return nil, err
	}
	return []string{
		serviceName,
		fmt.Sprintf("%s.%s", serviceName, namespace),
		fmt.Sprintf("%s.%s.svc", serviceName, namespace),
		clusterDNS,
	}, nil
}

type authorityMaterial struct {
	key     *ecdsa.PrivateKey
	cert    *x509.Certificate
	certPEM []byte
}

// EnsureCredentials reconciles the trust domain CA Secret, per-namespace trust bundle ConfigMaps,
// and per-workload X.509-SVID Secrets described by options.
//
// EnsureCredentials writes the CA signing key Secret only in options.AuthorityNamespace and never
// copies the private key into workload namespaces. Re-running EnsureCredentials validates the CA
// Secret, leaves valid existing bundles and SVIDs untouched, creates missing objects, updates
// drifted bundles or SVIDs, and renews SVIDs whose remaining validity is at or below
// options.RenewBefore.
func EnsureCredentials(ctx context.Context, kubeClient client.Client, options Options) error {
	resolved, err := resolveOptions(options)
	if err != nil {
		return err
	}
	now := resolved.Now()

	authority, err := ensureAuthority(ctx, kubeClient, resolved.AuthorityNamespace, now)
	if err != nil {
		return err
	}
	if err := ensureBundles(ctx, kubeClient, resolved.Identities, authority); err != nil {
		return err
	}
	return ensureSVIDs(ctx, kubeClient, resolved.Identities, authority, now, resolved.RenewBefore)
}

func ensureAuthority(ctx context.Context, kubeClient client.Client, namespace string, now time.Time) (*authorityMaterial, error) {
	authKey := client.ObjectKey{Namespace: namespace, Name: AuthoritySecretName}
	var existing corev1.Secret
	if err := kubeClient.Get(ctx, authKey, &existing); err == nil {
		return parseAndValidateAuthority(namespace, &existing, now)
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("reading authority secret %s/%s: %w", namespace, AuthoritySecretName, err)
	}

	authority, keyPEM, err := generateAuthority(now)
	if err != nil {
		return nil, fmt.Errorf("generating authority: %w", err)
	}
	newSecret := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: AuthoritySecretName, Namespace: namespace},
		Type:       corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			AuthorityKeyDataKey:  keyPEM,
			AuthorityCertDataKey: authority.certPEM,
		},
	}
	if err := kubeClient.Create(ctx, &newSecret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			if getErr := kubeClient.Get(ctx, authKey, &existing); getErr != nil {
				return nil, fmt.Errorf("re-reading authority secret %s/%s: %w", namespace, AuthoritySecretName, getErr)
			}
			return parseAndValidateAuthority(namespace, &existing, now)
		}
		return nil, fmt.Errorf("creating authority secret %s/%s: %w", namespace, AuthoritySecretName, err)
	}
	return authority, nil
}

func parseAndValidateAuthority(namespace string, secret *corev1.Secret, now time.Time) (*authorityMaterial, error) {
	keyPEM := secret.Data[AuthorityKeyDataKey]
	if len(keyPEM) == 0 {
		return nil, fmt.Errorf("authority secret %s/%s: missing required key %q", namespace, AuthoritySecretName, AuthorityKeyDataKey)
	}
	key, err := parseECPrivateKeyPEM(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("authority secret %s/%s: failed to parse private key: %w", namespace, AuthoritySecretName, err)
	}
	certPEM := secret.Data[AuthorityCertDataKey]
	if len(certPEM) == 0 {
		return nil, fmt.Errorf("authority secret %s/%s: missing required certificate %q", namespace, AuthoritySecretName, AuthorityCertDataKey)
	}
	cert, err := parseCertificatePEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("authority secret %s/%s: failed to parse certificate: %w", namespace, AuthoritySecretName, err)
	}
	if !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, fmt.Errorf("authority secret %s/%s: certificate is not a signing CA", namespace, AuthoritySecretName)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("authority secret %s/%s: private key does not match certificate", namespace, AuthoritySecretName)
	}
	if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return nil, fmt.Errorf("authority secret %s/%s: certificate is not valid at %s (valid %s to %s)",
			namespace, AuthoritySecretName, now.UTC().Format(time.RFC3339), cert.NotBefore.UTC().Format(time.RFC3339), cert.NotAfter.UTC().Format(time.RFC3339))
	}
	return &authorityMaterial{key: key, cert: cert, certPEM: certPEM}, nil
}

func ensureBundles(ctx context.Context, kubeClient client.Client, identities []Identity, authority *authorityMaterial) error {
	seen := make(map[client.ObjectKey]bool, len(identities))
	for _, identity := range identities {
		bundleKey := client.ObjectKey{Namespace: identity.Namespace, Name: identity.BundleConfigMapName}
		if seen[bundleKey] {
			continue
		}
		seen[bundleKey] = true
		if err := ensureBundle(ctx, kubeClient, bundleKey, authority); err != nil {
			return err
		}
	}
	return nil
}

func ensureBundle(ctx context.Context, kubeClient client.Client, bundleKey client.ObjectKey, authority *authorityMaterial) error {
	var existing corev1.ConfigMap
	err := kubeClient.Get(ctx, bundleKey, &existing)
	if err == nil {
		if bundleContainsCert(existing.Data[BundleDataKey], authority.cert) {
			return nil
		}
		return updateBundle(ctx, kubeClient, &existing, authority.certPEM)
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("reading bundle configmap %s/%s: %w", bundleKey.Namespace, bundleKey.Name, err)
	}

	configMap := corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: bundleKey.Name, Namespace: bundleKey.Namespace},
		Data:       map[string]string{BundleDataKey: string(authority.certPEM)},
	}
	if err := kubeClient.Create(ctx, &configMap); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating bundle configmap %s/%s: %w", bundleKey.Namespace, bundleKey.Name, err)
		}
		if getErr := kubeClient.Get(ctx, bundleKey, &existing); getErr != nil {
			return fmt.Errorf("re-reading bundle configmap %s/%s: %w", bundleKey.Namespace, bundleKey.Name, getErr)
		}
		if bundleContainsCert(existing.Data[BundleDataKey], authority.cert) {
			return nil
		}
		return updateBundle(ctx, kubeClient, &existing, authority.certPEM)
	}
	return nil
}

func updateBundle(ctx context.Context, kubeClient client.Client, configMap *corev1.ConfigMap, certPEM []byte) error {
	if configMap.Data == nil {
		configMap.Data = make(map[string]string, 1)
	}
	configMap.Data[BundleDataKey] = string(certPEM)
	if err := kubeClient.Update(ctx, configMap); err != nil {
		return fmt.Errorf("updating bundle configmap %s/%s: %w", configMap.Namespace, configMap.Name, err)
	}
	return nil
}

func ensureSVIDs(ctx context.Context, kubeClient client.Client, identities []Identity, authority *authorityMaterial, now time.Time, renewBefore time.Duration) error {
	for _, identity := range identities {
		if err := ensureSVID(ctx, kubeClient, identity, authority, now, renewBefore); err != nil {
			return err
		}
	}
	return nil
}

func ensureSVID(ctx context.Context, kubeClient client.Client, identity Identity, authority *authorityMaterial, now time.Time, renewBefore time.Duration) error {
	spiffeID, err := SPIFFEID(TrustDomain, identity.Namespace, identity.ServiceAccount)
	if err != nil {
		return fmt.Errorf("building SPIFFE ID for %s/%s: %w", identity.Namespace, identity.ServiceAccount, err)
	}
	dnsNames, err := ServiceDNSNames(identity.ServiceName, identity.Namespace)
	if err != nil {
		return fmt.Errorf("building service DNS names for %s/%s: %w", identity.Namespace, identity.ServiceName, err)
	}

	secretKey := client.ObjectKey{Namespace: identity.Namespace, Name: identity.SecretName}
	var existing corev1.Secret
	err = kubeClient.Get(ctx, secretKey, &existing)
	if err == nil {
		if !svidNeedsReissue(&existing, authority, spiffeID, dnsNames, now, renewBefore) {
			return nil
		}
		certPEM, keyPEM, genErr := generateSVIDCertificate(authority.cert, authority.key, spiffeID, dnsNames, now)
		if genErr != nil {
			return fmt.Errorf("generating SVID certificate for %s/%s: %w", identity.Namespace, identity.SecretName, genErr)
		}
		return updateSVIDSecret(ctx, kubeClient, &existing, certPEM, keyPEM)
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("reading SVID secret %s/%s: %w", identity.Namespace, identity.SecretName, err)
	}

	certPEM, keyPEM, err := generateSVIDCertificate(authority.cert, authority.key, spiffeID, dnsNames, now)
	if err != nil {
		return fmt.Errorf("generating SVID certificate for %s/%s: %w", identity.Namespace, identity.SecretName, err)
	}
	newSecret := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: identity.SecretName, Namespace: identity.Namespace},
		Type:       corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			SVIDCertDataKey: certPEM,
			SVIDKeyDataKey:  keyPEM,
		},
	}
	if err := kubeClient.Create(ctx, &newSecret); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating SVID secret %s/%s: %w", identity.Namespace, identity.SecretName, err)
		}
		if getErr := kubeClient.Get(ctx, secretKey, &existing); getErr != nil {
			return fmt.Errorf("re-reading SVID secret %s/%s: %w", identity.Namespace, identity.SecretName, getErr)
		}
		if !svidNeedsReissue(&existing, authority, spiffeID, dnsNames, now, renewBefore) {
			return nil
		}
		return updateSVIDSecret(ctx, kubeClient, &existing, certPEM, keyPEM)
	}
	return nil
}

func updateSVIDSecret(ctx context.Context, kubeClient client.Client, secret *corev1.Secret, certPEM, keyPEM []byte) error {
	if secret.Data == nil {
		secret.Data = make(map[string][]byte, 2)
	}
	secret.Data[SVIDCertDataKey] = certPEM
	secret.Data[SVIDKeyDataKey] = keyPEM
	if err := kubeClient.Update(ctx, secret); err != nil {
		return fmt.Errorf("updating SVID secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return nil
}

func svidNeedsReissue(secret *corev1.Secret, authority *authorityMaterial, spiffeID *url.URL, dnsNames []string, now time.Time, renewBefore time.Duration) bool {
	certPEM := secret.Data[SVIDCertDataKey]
	keyPEM := secret.Data[SVIDKeyDataKey]
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return true
	}
	cert, err := parseCertificatePEM(certPEM)
	if err != nil {
		return true
	}
	key, err := parseECPrivateKeyPEM(keyPEM)
	if err != nil {
		return true
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return true
	}
	if cert.IsCA || cert.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return true
	}
	if !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth) ||
		!slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return true
	}
	if now.Before(cert.NotBefore) || !cert.NotAfter.After(now) {
		return true
	}
	if !cert.NotAfter.After(now.Add(renewBefore)) && cert.NotAfter.Before(authority.cert.NotAfter) {
		return true
	}
	if len(cert.URIs) != 1 || cert.URIs[0].String() != spiffeID.String() {
		return true
	}
	if !slices.Equal(cert.DNSNames, dnsNames) {
		return true
	}
	roots := x509.NewCertPool()
	roots.AddCert(authority.cert)
	_, err = cert.Verify(x509.VerifyOptions{
		Roots:       roots,
		CurrentTime: now,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err != nil
}

func bundleContainsCert(bundlePEM string, want *x509.Certificate) bool {
	rest := []byte(bundlePEM)
	found := false
	for {
		rest = bytes.TrimSpace(rest)
		if len(rest) == 0 {
			return found
		}
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return false
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return false
		}
		if cert.Equal(want) {
			found = true
		}
	}
}

func resolveOptions(options Options) (Options, error) {
	if err := validateDNS1123Label("authority namespace", options.AuthorityNamespace); err != nil {
		return Options{}, err
	}
	if len(options.Identities) == 0 {
		return Options{}, errors.New("at least one identity is required")
	}
	if options.RenewBefore < 0 {
		return Options{}, errors.New("renew-before duration must not be negative")
	}
	if options.RenewBefore == 0 {
		options.RenewBefore = DefaultRenewBefore
	}
	if options.Now == nil {
		options.Now = time.Now
	}

	seenSecrets := make(map[client.ObjectKey]bool, len(options.Identities))
	resolvedIdentities := make([]Identity, len(options.Identities))
	for i, identity := range options.Identities {
		if err := validateIdentity(identity); err != nil {
			return Options{}, fmt.Errorf("identity %d: %w", i, err)
		}
		if identity.SecretName == "" {
			identity.SecretName = identity.ServiceAccount + "-svid"
		}
		if identity.BundleConfigMapName == "" {
			identity.BundleConfigMapName = BundleConfigMapName
		}
		if identity.ServiceName == "" {
			identity.ServiceName = identity.ServiceAccount
		}
		if err := validateDNS1123Subdomain("secretName", identity.SecretName); err != nil {
			return Options{}, fmt.Errorf("identity %d: %w", i, err)
		}
		if err := validateDNS1123Subdomain("bundleConfigMapName", identity.BundleConfigMapName); err != nil {
			return Options{}, fmt.Errorf("identity %d: %w", i, err)
		}
		if err := validateDNS1123Label("serviceName", identity.ServiceName); err != nil {
			return Options{}, fmt.Errorf("identity %d: %w", i, err)
		}
		secretKey := client.ObjectKey{Namespace: identity.Namespace, Name: identity.SecretName}
		if seenSecrets[secretKey] {
			return Options{}, fmt.Errorf("duplicate SVID secret target %s/%s", identity.Namespace, identity.SecretName)
		}
		seenSecrets[secretKey] = true
		resolvedIdentities[i] = identity
	}
	options.Identities = resolvedIdentities
	return options, nil
}

func validateIdentity(identity Identity) error {
	if err := validateDNS1123Label("namespace", identity.Namespace); err != nil {
		return err
	}
	if err := validateDNS1123Subdomain("serviceAccount", identity.ServiceAccount); err != nil {
		return err
	}
	if identity.SecretName != "" {
		if err := validateDNS1123Subdomain("secret", identity.SecretName); err != nil {
			return err
		}
	}
	if identity.BundleConfigMapName != "" {
		if err := validateDNS1123Subdomain("bundle-configmap", identity.BundleConfigMapName); err != nil {
			return err
		}
	}
	if identity.ServiceName != "" {
		if err := validateDNS1123Label("service", identity.ServiceName); err != nil {
			return err
		}
	}
	return nil
}

func validateTrustDomain(trustDomain string) error {
	if trustDomain == "" {
		return errors.New("trustDomain is required")
	}
	if len(trustDomain) > 255 {
		return fmt.Errorf("trustDomain %q exceeds 255 characters", trustDomain)
	}
	if strings.HasPrefix(trustDomain, ".") || strings.HasSuffix(trustDomain, ".") || strings.Contains(trustDomain, "..") {
		return fmt.Errorf("invalid trustDomain %q", trustDomain)
	}
	for i := range len(trustDomain) {
		c := trustDomain[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_') {
			return fmt.Errorf("invalid trustDomain %q: disallowed character %q", trustDomain, c)
		}
	}
	return nil
}

func validateDNS1123Label(field, value string) error {
	if value == "" {
		return fmt.Errorf("%s is required", field)
	}
	if errs := validation.IsDNS1123Label(value); len(errs) > 0 {
		return fmt.Errorf("invalid %s %q: %s", field, value, strings.Join(errs, "; "))
	}
	return nil
}

func validateDNS1123Subdomain(field, value string) error {
	if value == "" {
		return fmt.Errorf("%s is required", field)
	}
	if errs := validation.IsDNS1123Subdomain(value); len(errs) > 0 {
		return fmt.Errorf("invalid %s %q: %s", field, value, strings.Join(errs, "; "))
	}
	return nil
}

func generateAuthority(now time.Time) (*authorityMaterial, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating ECDSA key: %w", err)
	}
	trustDomainURI, err := url.Parse(fmt.Sprintf("spiffe://%s", TrustDomain))
	if err != nil {
		return nil, nil, fmt.Errorf("parsing trust domain URI: %w", err)
	}

	notBefore := now.Add(-5 * time.Minute)
	template := &x509.Certificate{
		Subject:               pkix.Name{CommonName: AuthoritySecretName},
		URIs:                  []*url.URL{trustDomainURI},
		NotBefore:             notBefore,
		NotAfter:              notBefore.Add(AuthorityLifetime),
		IsCA:                  true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("creating authority certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing generated authority certificate: %w", err)
	}
	certPEM, keyPEM, err := encodeCertAndKeyPEM(certDER, key)
	if err != nil {
		return nil, nil, err
	}
	return &authorityMaterial{key: key, cert: cert, certPEM: certPEM}, keyPEM, nil
}

func generateSVIDCertificate(authorityCert *x509.Certificate, authorityKey *ecdsa.PrivateKey, spiffeID *url.URL, dnsNames []string, now time.Time) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating ECDSA key: %w", err)
	}

	notBefore := now.Add(-5 * time.Minute)
	if notBefore.Before(authorityCert.NotBefore) {
		notBefore = authorityCert.NotBefore
	}
	notAfter := notBefore.Add(SVIDLifetime)
	if notAfter.After(authorityCert.NotAfter) {
		notAfter = authorityCert.NotAfter
	}
	if !notAfter.After(notBefore) {
		return nil, nil, errors.New("authority certificate has insufficient remaining validity")
	}

	template := &x509.Certificate{
		Subject:               pkix.Name{CommonName: dnsNames[0]},
		URIs:                  []*url.URL{spiffeID},
		DNSNames:              dnsNames,
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, authorityCert, &key.PublicKey, authorityKey)
	if err != nil {
		return nil, nil, fmt.Errorf("signing SVID certificate: %w", err)
	}
	return encodeCertAndKeyPEM(certDER, key)
}

func encodeCertAndKeyPEM(certDER []byte, key *ecdsa.PrivateKey) ([]byte, []byte, error) {
	keyBytes, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("marshaling EC private key: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	return certPEM, keyPEM, nil
}

func parseCertificatePEM(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("missing CERTIFICATE PEM block")
	}
	return x509.ParseCertificate(block.Bytes)
}

func parseECPrivateKeyPEM(keyPEM []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("missing private key PEM block")
	}
	switch block.Type {
	case "EC PRIVATE KEY":
		return x509.ParseECPrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsedKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		ecKey, ok := parsedKey.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("parsed key is not ECDSA")
		}
		return ecKey, nil
	default:
		return nil, fmt.Errorf("unexpected private key PEM block type %q", block.Type)
	}
}
