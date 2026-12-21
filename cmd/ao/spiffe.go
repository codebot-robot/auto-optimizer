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

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gke-labs/auto-optimizer/pkg/session"
	"github.com/gke-labs/auto-optimizer/spiffe"
)

type spiffeTLSOptions struct {
	spiffe.TLSOptions
}

func envOr(current, key string) string {
	if current != "" {
		return current
	}
	return os.Getenv(key)
}

func (o *spiffeTLSOptions) initDefaults() {
	o.CertFile = envOr(o.CertFile, "AO_SPIFFE_CERT_FILE")
	o.KeyFile = envOr(o.KeyFile, "AO_SPIFFE_KEY_FILE")
	o.BundleFile = envOr(o.BundleFile, "AO_SPIFFE_BUNDLE_FILE")
	o.TrustDomain = envOr(o.TrustDomain, "AO_SPIFFE_TRUST_DOMAIN")
	if len(o.AllowedIDs) == 0 {
		for id := range strings.SplitSeq(os.Getenv("AO_SPIFFE_ALLOWED_IDS"), ",") {
			if id = strings.TrimSpace(id); id != "" {
				o.AllowedIDs = append(o.AllowedIDs, id)
			}
		}
	}
}

func (o *spiffeTLSOptions) addFlags(fs *pflag.FlagSet, peer string) {
	o.initDefaults()
	fs.StringVar(&o.CertFile, "spiffe-cert-file", o.CertFile, "Path to PEM-encoded SPIFFE X.509-SVID certificate file")
	fs.StringVar(&o.KeyFile, "spiffe-key-file", o.KeyFile, "Path to PEM-encoded SPIFFE X.509-SVID private key file")
	fs.StringVar(&o.BundleFile, "spiffe-bundle-file", o.BundleFile, "Path to PEM-encoded SPIFFE trust bundle file")
	fs.StringVar(&o.TrustDomain, "spiffe-trust-domain", o.TrustDomain, "SPIFFE trust domain for peer verification (defaults to cluster.local when mTLS is configured without allowed IDs)")
	fs.StringSliceVar(&o.AllowedIDs, "spiffe-allowed-id", o.AllowedIDs, fmt.Sprintf("Allowed %s SPIFFE ID URI (repeatable, comma-separated)", peer))
}

func (o spiffeTLSOptions) enabled() bool {
	return o.CertFile != "" || o.KeyFile != "" || o.BundleFile != "" || o.TrustDomain != "" || len(o.AllowedIDs) > 0
}

func (o spiffeTLSOptions) resolved() spiffe.TLSOptions {
	opts := o.TLSOptions
	if opts.TrustDomain == "" && len(opts.AllowedIDs) == 0 {
		opts.TrustDomain = spiffe.TrustDomain
	}
	return opts
}

func (o spiffeTLSOptions) serverTLSConfig() (*tls.Config, error) {
	return spiffe.ServerTLSConfig(o.resolved())
}

func newSessionGRPCServer(tlsOpts spiffeTLSOptions) (*grpc.Server, error) {
	if !tlsOpts.enabled() {
		return grpc.NewServer(), nil
	}
	tlsCfg, err := tlsOpts.serverTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("configuring gRPC SPIFFE mTLS: %w", err)
	}
	return grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsCfg))), nil
}

type serverClientOptions struct {
	serverAddr string
	spiffeTLS  spiffeTLSOptions
}

func (o *serverClientOptions) addFlags(fs *pflag.FlagSet) {
	fs.StringVar(&o.serverAddr, "server", defaultServerAddress(), "gRPC server address")
	o.spiffeTLS.addFlags(fs, "server")
}

func (o serverClientOptions) dial() (*grpc.ClientConn, error) {
	creds := insecure.NewCredentials()
	if o.spiffeTLS.enabled() {
		tlsCfg, err := spiffe.ClientTLSConfig(o.spiffeTLS.resolved())
		if err != nil {
			return nil, fmt.Errorf("configuring gRPC SPIFFE mTLS: %w", err)
		}
		creds = credentials.NewTLS(tlsCfg)
	}
	conn, err := grpc.NewClient(o.serverAddr, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("connecting to server %s: %w", o.serverAddr, err)
	}
	return conn, nil
}

func newSPIFFECredentialsCommand() *cobra.Command {
	opts := spiffe.DefaultOptions()
	return newSPIFFECredentialsCommandWithOptions(&opts)
}

func newSPIFFECredentialsCommandWithOptions(opts *spiffe.Options) *cobra.Command {
	flagSet := flag.NewFlagSet("spiffe-credentials", flag.ContinueOnError)
	spiffe.BindFlags(flagSet, opts)

	cmd := &cobra.Command{
		Use:   "spiffe-credentials",
		Short: "Provision or renew Secret-backed SPIFFE credentials",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if opts.AuthorityNamespace == "" {
				return errors.New("--authority-namespace flag or POD_NAMESPACE environment variable is required")
			}
			if len(opts.Identities) == 0 {
				return errors.New("at least one --identity flag is required")
			}
			restConfig, err := session.GetRESTConfig()
			if err != nil {
				return fmt.Errorf("getting Kubernetes configuration: %w", err)
			}
			return ensureSPIFFECredentials(cmd.Context(), restConfig, *opts)
		},
	}

	cmd.Flags().AddGoFlagSet(flagSet)
	return cmd
}

func ensureSPIFFECredentials(ctx context.Context, restConfig *rest.Config, opts spiffe.Options) error {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("adding corev1 to scheme: %w", err)
	}
	kubeClient, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("creating Kubernetes client: %w", err)
	}
	return spiffe.EnsureCredentials(ctx, kubeClient, opts)
}
