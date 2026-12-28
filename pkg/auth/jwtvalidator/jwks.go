/*
Copyright 2026 The Nuclio Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package jwtvalidator

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nuclio/nuclio/pkg/auth/configReloader"
	"github.com/nuclio/nuclio/pkg/common"

	gojose "github.com/go-jose/go-jose/v4"
	"github.com/nuclio/errors"
	"github.com/nuclio/logger"
	"golang.org/x/sync/singleflight"
)

const (
	downloadTimeout    = 5 * time.Second
	maxDownloadBody    = 1024 * 1024
	maxRedirects       = 3
	minRSAKeyBits      = 2048
	discoveryPath      = "/.well-known/openid-configuration"
	signingKeyUse      = "sig"
	verifyKeyOperation = "verify"
)

// JWKSDownloader is a KeyProvider that downloads the identity provider's key set when it has no fresh key
// for a key ID, makes concurrent callers share one download, and caches the keys and the key IDs that
// have no usable key.
type JWKSDownloader struct {
	logger       logger.Logger
	httpClient   *http.Client
	flight       singleflight.Group
	keyTTL       time.Duration
	keys         keyCache
	rejectedKids rejectedKidCache
	rateLimiter  *downloadRateLimiter
}

// NewJWKSDownloader creates a downloader that reaches the identity provider over https only.
func NewJWKSDownloader(parentLogger logger.Logger, cacheConfig *CacheConfig) *JWKSDownloader {
	return &JWKSDownloader{
		logger: parentLogger.GetChild("jwks-downloader"),
		httpClient: &http.Client{
			CheckRedirect: func(request *http.Request, via []*http.Request) error {
				if len(via) > maxRedirects {
					return errors.New("Too many redirects")
				}
				return common.ValidateHTTPSURL(request.URL)
			},
		},
		keyTTL: cacheConfig.KeyTTL,
		keys:   keyCache{entries: map[string]*keyEntry{}},
		rejectedKids: rejectedKidCache{
			ttl:       cacheConfig.RejectedKidTTL,
			size:      cacheConfig.RejectedKidCacheSize,
			expiresAt: map[string]time.Time{},
		},
		rateLimiter: newDownloadRateLimiter(cacheConfig.DownloadGap, cacheConfig.FailureBackoff, cacheConfig.MaxPendingRequests),
	}
}

// GetKey returns the usable key with the given key ID: from the cache while it is fresh, otherwise from
// a download of the issuer's key set.
func (d *JWKSDownloader) GetKey(ctx context.Context, issuer *configReloader.Config, kid string) (*Key, error) {
	if !kidPattern.MatchString(kid) {
		return nil, errors.Wrapf(ErrNoKey, "Invalid key ID (kid=%s)", kid)
	}

	if key, err := d.getFromCaches(issuer, kid); key != nil || err != nil {
		return key, err
	}

	// The issuer entry can change between requests, so only callers using the same key source share a flight
	// and a back-off.
	sourceKey := issuer.IssuerURL + "|" + issuer.JwksURL

	// An unknown key ID is held for the next download, since a real key ID that is new looks like a junk one
	// until the key set is downloaded. When too many requests are held, this one queues for a slot.
	if err := d.rateLimiter.acquirePendingSlot(ctx, sourceKey); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		d.logger.DebugWithCtx(ctx, "Request is not held for a key set download", "kid", kid, "reason", err.Error())
		return nil, errors.Wrapf(ErrNoKey, "No usable key for the key ID (kid=%s)", kid)
	}
	defer d.rateLimiter.releasePendingSlot()

	// one of key or err is non-nil if the caches already have an answer for the key ID, so the download is not needed
	if key, err := d.getFromCaches(issuer, kid); key != nil || err != nil {
		return key, err
	}

	resultChan := d.flight.DoChan(sourceKey, func() (interface{}, error) {
		// Detached ctx so one caller giving up doesn't fail every caller sharing the download.
		detachedCtx := context.WithoutCancel(ctx)

		// a download that failed after this caller got its slot started the back-off, and its flight is already gone
		if d.rateLimiter.isBackingOff(sourceKey) {
			return nil, errors.Wrap(ErrNoKey, "Key set download is backing off")
		}

		// every caller that arrives while the flight is delayed joins this download
		d.rateLimiter.delayForDownloadGap()

		keys, err := d.download(detachedCtx, issuer)
		d.rateLimiter.finishDownload(sourceKey, err)
		if err != nil {
			d.logger.WarnWithCtx(detachedCtx, "Key set download failed, backing off", "backoff", d.rateLimiter.backoff.String())
			return nil, err
		}
		d.storeKeys(issuer, keys)
		return keys, nil
	})

	select {
	case result := <-resultChan:
		if result.Err != nil {
			return nil, result.Err
		}

		// callers sharing the flight may ask for different key IDs, so each picks its own from the key set
		key := result.Val.(map[string]*Key)[kid]
		if key == nil {
			d.addRejectedKid(issuer, kid)
			return nil, errors.Wrapf(ErrNoKey, "Key set has no usable key for the key ID (kid=%s)", kid)
		}
		return key, nil
	case <-ctx.Done():
		return nil, errors.Wrap(ctx.Err(), "Failed to wait for key set download")
	}
}

// FlushKeys removes every cached key, so the next request downloads the key set again. It also clears the
// gap and the back-off, so a corrected key set location is tried at once.
func (d *JWKSDownloader) FlushKeys() {
	d.keys.Lock()
	defer d.keys.Unlock()
	d.keys.entries = map[string]*keyEntry{}

	d.rateLimiter.reset()
}

// getFromCaches returns the key, or the rejection, that the caches already have for the key ID. Both are nil when
// the caches know nothing about it.
func (d *JWKSDownloader) getFromCaches(issuer *configReloader.Config, kid string) (*Key, error) {
	if d.isRejectedKid(issuer, kid) {
		return nil, errors.Wrapf(ErrNoKey, "Key ID recently had no usable key (kid=%s)", kid)
	}
	return d.cachedKey(issuer, kid), nil
}

// cachedKey returns the key when it is cached and within the TTL.
func (d *JWKSDownloader) cachedKey(issuer *configReloader.Config, kid string) *Key {
	cacheKey := cacheKeyFor(issuer, kid)
	d.keys.RLock()
	entry, found := d.keys.entries[cacheKey]
	d.keys.RUnlock()

	if !found {
		return nil
	}

	if time.Since(entry.downloadedAt) >= d.getTTL(issuer) {
		// only this entry: a download may have replaced it with a fresh one in the meantime
		d.keys.Lock()
		if d.keys.entries[cacheKey] == entry {
			delete(d.keys.entries, cacheKey)
		}
		d.keys.Unlock()
		return nil
	}
	return entry.key
}

// storeKeys replaces the issuer's cached keys with the downloaded ones, which drops the keys the identity
// provider no longer has, so they are not used after their TTL. Other issuers' keys are kept unless they expired,
// so keys of removed key sources don't accumulate.
func (d *JWKSDownloader) storeKeys(issuer *configReloader.Config, keys map[string]*Key) {
	downloadedAt := time.Now()
	ttl := d.getTTL(issuer)
	prefix := cacheKeyFor(issuer, "")

	d.keys.Lock()
	defer d.keys.Unlock()
	for cacheKey, entry := range d.keys.entries {
		if strings.HasPrefix(cacheKey, prefix) || downloadedAt.Sub(entry.downloadedAt) >= entry.ttl {
			delete(d.keys.entries, cacheKey)
		}
	}
	for kid, key := range keys {
		d.keys.entries[cacheKeyFor(issuer, kid)] = &keyEntry{key: key, downloadedAt: downloadedAt, ttl: ttl}
	}
}

// getTTL returns how long the issuer's keys stay cached: its own TTL, or the platform default when it has none.
func (d *JWKSDownloader) getTTL(issuer *configReloader.Config) time.Duration {
	if issuer.JwksCacheTTL.Duration > 0 {
		return issuer.JwksCacheTTL.Duration
	}
	return d.keyTTL
}

// isRejectedKid reports whether the key ID is rejected, and removes its entry when it has expired.
func (d *JWKSDownloader) isRejectedKid(issuer *configReloader.Config, kid string) bool {
	cacheKey := cacheKeyFor(issuer, kid)
	d.rejectedKids.RLock()
	expiresAt, found := d.rejectedKids.expiresAt[cacheKey]
	d.rejectedKids.RUnlock()

	if !found {
		return false
	}
	if time.Now().Before(expiresAt) {
		return true
	}

	// the entry expired: release the read lock and take the write lock to remove it, unless it was
	// renewed in between
	d.rejectedKids.Lock()
	defer d.rejectedKids.Unlock()
	if expiresAt, found := d.rejectedKids.expiresAt[cacheKey]; found && !time.Now().Before(expiresAt) {
		delete(d.rejectedKids.expiresAt, cacheKey)
	}
	return false
}

// addRejectedKid remembers a key ID that has no usable key. When the cache is full, it drops the expired entries
// first, and the new key ID is not stored if there is still no room.
func (d *JWKSDownloader) addRejectedKid(issuer *configReloader.Config, kid string) {
	// the validator never asks for a key ID in another format, so storing it would only use memory
	if !kidPattern.MatchString(kid) {
		return
	}

	cacheKey := cacheKeyFor(issuer, kid)
	d.rejectedKids.Lock()
	defer d.rejectedKids.Unlock()

	now := time.Now()
	if _, exists := d.rejectedKids.expiresAt[cacheKey]; !exists && len(d.rejectedKids.expiresAt) >= d.rejectedKids.size {
		for rejectedKid, expiresAt := range d.rejectedKids.expiresAt {
			if !now.Before(expiresAt) {
				delete(d.rejectedKids.expiresAt, rejectedKid)
			}
		}
		if len(d.rejectedKids.expiresAt) >= d.rejectedKids.size {
			return
		}
	}
	d.rejectedKids.expiresAt[cacheKey] = now.Add(d.rejectedKids.ttl)
}

// cacheKeyFor scopes a key ID to the key source it came from, since two issuers can use the same key ID.
func cacheKeyFor(issuer *configReloader.Config, kid string) string {
	return issuer.IssuerURL + "|" + issuer.JwksURL + "|" + kid
}

// download downloads the key set of the issuer and returns its usable keys by key ID.
func (d *JWKSDownloader) download(ctx context.Context, issuer *configReloader.Config) (map[string]*Key, error) {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	jwksURL := issuer.JwksURL
	if jwksURL == "" {
		var err error
		jwksURL, err = d.discoverJWKSURL(ctx, issuer.IssuerURL)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to discover key set URL")
		}
	}

	d.logger.DebugWithCtx(ctx, "Downloading key set", "issuerURL", issuer.IssuerURL, "jwksURL", jwksURL)

	var downloaded keySet
	if err := d.getJSON(ctx, jwksURL, &downloaded); err != nil {
		return nil, errors.Wrap(err, "Failed to download key set")
	}

	keys, err := parseUsableKeys(downloaded.Keys)
	if err != nil {
		return nil, errors.Wrap(err, "Failed to parse key set")
	}
	d.logger.DebugWithCtx(ctx,
		"Downloaded key set",
		"jwksURL", jwksURL,
		"keyCount", len(downloaded.Keys),
		"usableKeyIDs", slices.Collect(maps.Keys(keys)))

	if len(keys) == 0 {
		return nil, errors.Wrap(ErrNoKey, "Key set has no usable key")
	}

	return keys, nil
}

func (d *JWKSDownloader) discoverJWKSURL(ctx context.Context, issuerURL string) (string, error) {
	var configuration openIDConfiguration
	if err := d.getJSON(ctx, strings.TrimSuffix(issuerURL, "/")+discoveryPath, &configuration); err != nil {
		return "", errors.Wrap(err, "Failed to download discovery document")
	}

	// the document must describe the configured issuer, or its keys would be trusted for another one
	if strings.TrimSuffix(configuration.Issuer, "/") != strings.TrimSuffix(issuerURL, "/") {
		return "", errors.Errorf("Discovery document issuer does not match the configured issuer (issuer=%s)", configuration.Issuer)
	}

	parsedURL, err := url.Parse(configuration.JwksURI)
	if err != nil {
		return "", errors.Wrap(err, "Failed to parse key set URL from discovery document")
	}
	if err := common.ValidateHTTPSURL(parsedURL); err != nil {
		return "", errors.Wrap(err, "Invalid key set URL in discovery document")
	}
	return configuration.JwksURI, nil
}

func (d *JWKSDownloader) getJSON(ctx context.Context, rawURL string, target interface{}) error {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return errors.Wrap(err, "Failed to parse URL")
	}
	if err := common.ValidateHTTPSURL(parsedURL); err != nil {
		return err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return errors.Wrap(err, "Failed to create request")
	}

	response, err := d.httpClient.Do(request)
	if err != nil {
		return errors.Wrap(err, "Failed to send request")
	}
	defer response.Body.Close() // nolint: errcheck

	if response.StatusCode != http.StatusOK {
		return errors.Errorf("Unexpected response status: %d", response.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxDownloadBody+1))
	if err != nil {
		return errors.Wrap(err, "Failed to read response body")
	}
	if len(body) > maxDownloadBody {
		return errors.New("Response body is too large")
	}

	if err := json.Unmarshal(body, target); err != nil {
		return errors.Wrap(err, "Failed to parse response body")
	}
	return nil
}

// parseUsableKeys returns the signing keys that are safe to verify with, by key ID. Each key is parsed on its
// own, so a key that is malformed or unusable is skipped without failing the rest of the set. It fails when
// two different keys share a key ID, since there is no telling which one signed a token.
func parseUsableKeys(rawKeys []json.RawMessage) (map[string]*Key, error) {
	keys := map[string]*Key{}
	for _, rawKey := range rawKeys {
		var webKey gojose.JSONWebKey
		if err := json.Unmarshal(rawKey, &webKey); err != nil {
			continue
		}

		var operations keyOperations
		if err := json.Unmarshal(rawKey, &operations); err != nil {
			continue
		}

		key, usable := toUsableKey(&webKey, operations.KeyOps)
		if !usable {
			continue
		}

		// the same key published twice is harmless
		if existingKeyID, exists := keys[webKey.KeyID]; exists && !existingKeyID.Equal(key) {
			return nil, errors.Errorf("Key set has different keys under the same key ID (kid=%s)", webKey.KeyID)
		}
		keys[webKey.KeyID] = key
	}
	return keys, nil
}

// toUsableKey returns the key when it is a public signing key that fits the allowed algorithms.
func toUsableKey(webKey *gojose.JSONWebKey, keyOps []string) (*Key, bool) {
	if !kidPattern.MatchString(webKey.KeyID) {
		return nil, false
	}
	if webKey.Use != "" && webKey.Use != signingKeyUse {
		return nil, false
	}
	if keyOps != nil && !slices.Contains(keyOps, verifyKeyOperation) {
		return nil, false
	}
	if webKey.Algorithm != "" && !isAllowedAlgorithm(webKey.Algorithm) {
		return nil, false
	}

	// anything but a public RSA or EC key (a private key, a symmetric key) is not accepted
	switch publicKey := webKey.Key.(type) {
	case *rsa.PublicKey:
		fitsAlgorithm := webKey.Algorithm == "" ||
			webKey.Algorithm == string(gojose.RS256) ||
			webKey.Algorithm == string(gojose.PS256)
		if !fitsAlgorithm || publicKey.N.BitLen() < minRSAKeyBits {
			return nil, false
		}
	case *ecdsa.PublicKey:
		fitsAlgorithm := webKey.Algorithm == "" || webKey.Algorithm == string(gojose.ES256)
		if !fitsAlgorithm || publicKey.Curve != elliptic.P256() {
			return nil, false
		}
	default:
		return nil, false
	}
	return &Key{PublicKey: webKey.Key, Algorithm: webKey.Algorithm}, true
}
