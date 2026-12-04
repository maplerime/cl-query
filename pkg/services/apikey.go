/*
Copyright <holder> All Rights Reserved.

SPDX-License-Identifier: Apache-2.0

*/

package services

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/netip"
	"strings"
	"time"
	"web/src/model"

	"github.com/google/uuid"

	. "github.com/maplerime/cl-query/pkg/common"
)

var (
	apiKeyCIDREncoder = strings.NewReplacer(".", "-", "/", "-")
)

type APIKeyAdmin struct{}

// GenerateAPIKey returns a cidr.random.signature key, its random UUID lookup
// value, and the public key used to verify the Ed25519 signature.
func GenerateAPIKey(cidr string) (fullKey, uuidKey, verifier string, err error) {
	cidr = strings.TrimSpace(cidr)
	if _, err := netip.ParsePrefix(cidr); err != nil {
		return "", "", "", NewCLError(ErrInvalidCIDR, "A valid CIDR is required", err)
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return "", "", "", NewCLError(ErrAPIKeyCreationFailed, "Failed to generate API key UUID", err)
	}
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", "", NewCLError(ErrAPIKeyCreationFailed, "Failed to generate API key signing key", err)
	}
	uuidKey = id.String()
	message := apiKeyCIDREncoder.Replace(cidr) + "." + uuidKey
	signature := ed25519.Sign(privateKey, []byte(message))
	return message + "." + base64.RawURLEncoding.EncodeToString(signature), uuidKey,
		base64.RawURLEncoding.EncodeToString(publicKey), nil
}

type parsedAPIKey struct {
	uuid      string
	prefix    netip.Prefix
	message   string
	signature []byte
}

func parseAPIKey(fullKey string) (parsedAPIKey, error) {
	cidr, rest, _ := strings.Cut(fullKey, ".")
	id, encodedSignature, _ := strings.Cut(rest, ".")
	maskIndex := strings.LastIndexByte(cidr, '-')
	if len(id) != 36 || uuid.Validate(id) != nil || len(encodedSignature) != base64.RawURLEncoding.EncodedLen(ed25519.SignatureSize) || maskIndex < 0 {
		return parsedAPIKey{}, NewCLError(ErrAPIKeyInvalid, "Invalid signed API key format", nil)
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(encodedSignature)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return parsedAPIKey{}, NewCLError(ErrAPIKeyInvalid, "Invalid API key signature encoding", nil)
	}
	address := strings.ReplaceAll(cidr[:maskIndex], "-", ".")
	prefix, err := netip.ParsePrefix(address + "/" + cidr[maskIndex+1:])
	if err != nil {
		return parsedAPIKey{}, NewCLError(ErrAPIKeyInvalid, "Invalid signed API key CIDR", nil)
	}
	return parsedAPIKey{uuid: id, prefix: prefix, message: cidr + "." + id, signature: signature}, nil
}

func (k parsedAPIKey) verifySignature(verifier string) bool {
	publicKey, err := base64.RawURLEncoding.DecodeString(verifier)
	return err == nil && len(publicKey) == ed25519.PublicKeySize &&
		ed25519.Verify(ed25519.PublicKey(publicKey), []byte(k.message), k.signature)
}

// isAPIKeyExpired reports whether the given expiry time is in the past.
// A nil expiry means the key never expires.
func isAPIKeyExpired(expiresAt *time.Time) bool {
	if expiresAt == nil {
		return false
	}
	return expiresAt.Before(time.Now())
}

// ValidateAPIKey authenticates a full plain-text key. It parses the key, looks
// it up by its UUID portion using a raw DB query (no membership scope, since the
// caller is not yet authenticated), checks its status and expiry, verifies
// the signature, and requires the request source IP to match the signed CIDR.
// It returns the matching record, or one of ErrAPIKeyInvalid / ErrAPIKeyNotFound /
// ErrAPIKeyDisabled / ErrAPIKeyExpired describing why validation failed.
func (a *APIKeyAdmin) ValidateAPIKey(fullKey string, sourceIP netip.Addr) (apiKey *model.APIKey, err error) {
	// Note: never log fullKey or the secret — only the non-sensitive uuid below.
	key, err := parseAPIKey(fullKey)
	if err != nil {
		// Error handling: malformed key.
		logger.Errorf("Failed to parse API key: %v", err)
		return
	}
	uuidKey := key.uuid
	logger.Debugf("Validating API key, uuid: %s", uuidKey)
	db := DB()
	apiKey = &model.APIKey{}
	if err = db.Where("api_key = ?", uuidKey).Take(apiKey).Error; err != nil {
		// Error handling: no key with this uuid.
		logger.Errorf("API key not found, uuid: %s: %v", uuidKey, err)
		err = NewCLError(ErrAPIKeyNotFound, "API key not found", err)
		return
	}
	// Branch: reject disabled keys.
	if apiKey.Disabled {
		logger.Errorf("API key is disabled, uuid: %s", uuidKey)
		err = NewCLError(ErrAPIKeyDisabled, "API key is disabled", nil)
		return
	}
	// Branch: reject expired keys.
	if isAPIKeyExpired(apiKey.ExpiresAt) {
		logger.Errorf("API key has expired, uuid: %s", uuidKey)
		err = NewCLError(ErrAPIKeyExpired, "API key has expired", nil)
		return
	}
	if !key.verifySignature(apiKey.APIKeyHash) {
		logger.Errorf("API key verification failed, uuid: %s", uuidKey)
		err = NewCLError(ErrAPIKeyInvalid, "Invalid API key signature", nil)
		return
	}
	sourceIP = sourceIP.WithZone("").Unmap()
	// Match mapped IPv4 CIDRs even when the proxy reports a plain IPv4 address.
	if key.prefix.Addr().Is4In6() && sourceIP.Is4() {
		sourceIP = netip.AddrFrom16(sourceIP.As16())
	}
	if !key.prefix.Contains(sourceIP) {
		err = NewCLError(ErrAPIKeyInvalid, "API key source IP is outside the allowed CIDR", nil)
		return
	}
	logger.Debugf("Validated API key, uuid: %s", uuidKey)
	return
}
