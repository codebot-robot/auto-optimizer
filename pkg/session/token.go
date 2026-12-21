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

package session

import (
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// DefaultTokenTTL sets the default lifetime for signed sandboxd bearer tokens
// when a caller passes a non-positive duration.
const DefaultTokenTTL = 5 * time.Minute

// SignedTokenPayload holds the JSON claims signed inside a sandboxd bearer
// token.
type SignedTokenPayload struct {
	// Aud identifies the intended sandbox audience, typically formatted as
	// "<namespace>/<name>".
	Aud string `json:"aud"`

	// Iat records the token issuance time in Unix seconds.
	Iat int64 `json:"iat"`

	// Exp records the token expiration time in Unix seconds.
	Exp int64 `json:"exp"`

	// Nonce holds 16 random bytes encoded as lowercase hex so each token is
	// unique.
	Nonce string `json:"nonce"`
}

// MintSandboxToken signs a fresh v1 bearer token for sandboxd at the current
// time. It calls [MintSandboxTokenAt] with [time.Now].
func MintSandboxToken(priv ed25519.PrivateKey, aud string, ttl time.Duration) (string, error) {
	return MintSandboxTokenAt(priv, aud, ttl, time.Now())
}

// MintSandboxTokenAt signs a v1 bearer token for sandboxd using now as the
// issuance timestamp. It marshals a [SignedTokenPayload], signs the raw JSON
// bytes with priv, and encodes the payload and signature with unpadded
// base64url as "v1.<payload>.<signature>". When ttl is zero or negative, it
// defaults to [DefaultTokenTTL]. It returns an error when priv is not
// [ed25519.PrivateKeySize] bytes long.
func MintSandboxTokenAt(priv ed25519.PrivateKey, aud string, ttl time.Duration, now time.Time) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("private key must be %d bytes, got %d", ed25519.PrivateKeySize, len(priv))
	}
	if ttl <= 0 {
		ttl = DefaultTokenTTL
	}

	nonceBytes := make([]byte, 16)
	if _, err := cryptorand.Read(nonceBytes); err != nil {
		return "", fmt.Errorf("generating nonce: %w", err)
	}

	payload := SignedTokenPayload{
		Aud:   aud,
		Iat:   now.Unix(),
		Exp:   now.Add(ttl).Unix(),
		Nonce: hex.EncodeToString(nonceBytes),
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshaling token payload: %w", err)
	}

	sig := ed25519.Sign(priv, payloadBytes)
	if len(sig) != ed25519.SignatureSize {
		return "", errors.New("failed to generate ed25519 signature")
	}

	encodedPayload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	encodedSig := base64.RawURLEncoding.EncodeToString(sig)

	return fmt.Sprintf("v1.%s.%s", encodedPayload, encodedSig), nil
}

// LoadOrGenerateSigningKey reads a raw Ed25519 private key from path. When path
// does not exist, it generates a new keypair, creates missing parent
// directories, and publishes the private key at path through a synced mode-0600
// temporary file and hard link. If another caller publishes path first,
// LoadOrGenerateSigningKey reads and returns that key instead of overwriting
// it. It returns an error when an existing file is not [ed25519.PrivateKeySize]
// bytes long.
func LoadOrGenerateSigningKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		return parseSigningKey(path, data)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading signing key from %s: %w", path, err)
	}

	_, priv, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating ed25519 key: %w", err)
	}

	if err := writeFileExclusive(path, priv); err != nil {
		if errors.Is(err, os.ErrExist) {
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return nil, fmt.Errorf("reading concurrent signing key: %w", readErr)
			}
			return parseSigningKey(path, data)
		}
		return nil, fmt.Errorf("publishing signing key to %s: %w", path, err)
	}

	return priv, nil
}

// writeFileExclusive writes data to a mode-0600 temporary file in the parent
// directory of path, syncs the file to disk, and publishes it at path with
// os.Link. Unlike os.Rename, os.Link fails with os.ErrExist without
// overwriting an existing file at path.
func writeFileExclusive(path string, data []byte) (retErr error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("creating directory %s: %w", dir, err)
	}

	tmpFile, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("creating temporary file in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	tmpClosed := false
	defer func() {
		if !tmpClosed {
			if closeErr := tmpFile.Close(); closeErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("closing temporary file %s: %w", tmpPath, closeErr))
			}
		}
		if removeErr := os.Remove(tmpPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			retErr = errors.Join(retErr, fmt.Errorf("removing temporary file %s: %w", tmpPath, removeErr))
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		return fmt.Errorf("writing temporary file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("syncing temporary file %s: %w", tmpPath, err)
	}
	tmpClosed = true
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("closing temporary file %s: %w", tmpPath, err)
	}

	// Publish with os.Link instead of os.Rename so a concurrent caller cannot
	// overwrite an already-published file.
	if err := os.Link(tmpPath, path); err != nil {
		return fmt.Errorf("linking %s to %s: %w", tmpPath, path, err)
	}
	return nil
}

func parseSigningKey(path string, data []byte) (ed25519.PrivateKey, error) {
	if len(data) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid ed25519 private key in %s: length %d, want %d", path, len(data), ed25519.PrivateKeySize)
	}
	return ed25519.PrivateKey(data), nil
}
