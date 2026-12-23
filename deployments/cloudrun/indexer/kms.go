package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	kmsScope         = "https://www.googleapis.com/auth/cloudkms"
	kmsTimeout       = 10 * time.Second
	kmsRetryInterval = 5 * time.Second
	maxKMSReplyBytes = 4096
)

var errSigningPermission = errors.New("sign with Cloud KMS: HTTP 403")

func crc32c() *crc32.Table { return crc32.MakeTable(crc32.Castagnoli) }

type googleKMSKey struct {
	hc      *http.Client
	version string
}

func googleKMSSigner(ctx context.Context, version string) (appSigner, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{
		Timeout:       kmsTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})

	hc, err := google.DefaultClient(ctx, kmsScope)
	if err != nil {
		return nil, fmt.Errorf("find Cloud KMS credentials: %w", err)
	}

	key := googleKMSKey{hc: hc, version: version}

	return key.signWhenAuthorized, nil
}

// The first job can start while the new IAM grant is still propagating.
func (k googleKMSKey) signWhenAuthorized(ctx context.Context, digest [sha256.Size]byte) ([]byte, error) {
	for {
		signature, err := k.sign(ctx, digest)
		if !errors.Is(err, errSigningPermission) {
			return signature, err
		}

		timer := time.NewTimer(kmsRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, err
		case <-timer.C:
		}
	}
}

func (k googleKMSKey) sign(ctx context.Context, digest [sha256.Size]byte) ([]byte, error) {
	payload := struct {
		Digest       map[string][]byte `json:"digest"`
		DigestCRC32C uint32            `json:"digestCrc32c,string"`
	}{
		Digest:       map[string][]byte{"sha256": digest[:]},
		DigestCRC32C: crc32.Checksum(digest[:], crc32c()),
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode the Cloud KMS request: %w", err)
	}

	endpoint := "https://cloudkms.googleapis.com/v1/" + k.version + ":asymmetricSign"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("request Cloud KMS signature: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := k.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request Cloud KMS signature: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusForbidden {
		return nil, errSigningPermission
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: sign with Cloud KMS: HTTP %d", errUnexpectedResponse, resp.StatusCode)
	}

	var signed struct {
		Signature            []byte  `json:"signature"`
		SignatureCRC32C      *uint32 `json:"signatureCrc32c,string"`
		VerifiedDigestCRC32C bool    `json:"verifiedDigestCrc32c"`
		Name                 string  `json:"name"`
	}

	err = json.NewDecoder(io.LimitReader(resp.Body, maxKMSReplyBytes)).Decode(&signed)
	if err != nil {
		return nil, fmt.Errorf("decode Cloud KMS signing response: %w", err)
	}

	if signed.Name != k.version || !signed.VerifiedDigestCRC32C || len(signed.Signature) == 0 ||
		signed.SignatureCRC32C == nil || *signed.SignatureCRC32C != crc32.Checksum(signed.Signature, crc32c()) {
		return nil, fmt.Errorf("%w: verify Cloud KMS signing response: integrity check failed", errUnexpectedResponse)
	}

	return signed.Signature, nil
}
