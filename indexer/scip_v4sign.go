package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	iamScope              = "https://www.googleapis.com/auth/iam"
	iamCredentialsBaseURL = "https://iamcredentials.googleapis.com"
	gcsSigningHost        = "storage.googleapis.com"
	gcsV4Algorithm        = "GOOG4-RSA-SHA256"
	gcsV4DefaultTTL       = 30 * time.Minute
	gcsV4MaxTTL           = 7 * 24 * time.Hour
	iamSignBlobTimeout    = 15 * time.Second
)

type blobSigner func(ctx context.Context, payload []byte) ([]byte, error)

type v4SignRequest struct {
	Method              string
	Bucket              string
	Object              string
	ContentType         string
	Expires             time.Duration
	Now                 time.Time
	ServiceAccountEmail string
	Host                string
}

func iamBlobSigner(ctx context.Context, serviceAccountEmail string) (blobSigner, error) {
	if strings.TrimSpace(serviceAccountEmail) == "" {
		return nil, errors.New("service account email is required for V4 URL signing")
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{
		Timeout:       iamSignBlobTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
	hc, err := google.DefaultClient(ctx, iamScope)
	if err != nil {
		return nil, fmt.Errorf("find IAM Credentials client: %w", err)
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return func(callCtx context.Context, payload []byte) ([]byte, error) {
		return signBlobWithClient(callCtx, hc, iamCredentialsBaseURL, serviceAccountEmail, payload)
	}, nil
}

func signBlobWithClient(ctx context.Context, hc *http.Client, baseURL, serviceAccountEmail string, payload []byte) ([]byte, error) {
	body, err := json.Marshal(struct {
		Payload []byte `json:"payload"`
	}{Payload: payload})
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/v1/projects/-/serviceAccounts/%s:signBlob",
		strings.TrimRight(baseURL, "/"),
		url.PathEscape(serviceAccountEmail),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create signBlob request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call IAM signBlob: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("IAM signBlob returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		SignedBlob []byte `json:"signedBlob"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode IAM signBlob response: %w", err)
	}
	if len(out.SignedBlob) == 0 {
		return nil, errors.New("IAM signBlob returned empty signature")
	}
	return out.SignedBlob, nil
}

func signGCSURLV4(ctx context.Context, sign blobSigner, req v4SignRequest) (string, error) {
	if sign == nil {
		return "", errors.New("blob signer is nil")
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method != http.MethodGet && method != http.MethodPut {
		return "", fmt.Errorf("unsupported HTTP method %q for V4 signed URL", req.Method)
	}
	if strings.TrimSpace(req.Bucket) == "" {
		return "", errors.New("bucket is required for V4 signed URL")
	}
	if strings.TrimSpace(req.Object) == "" {
		return "", errors.New("object is required for V4 signed URL")
	}
	if strings.TrimSpace(req.ServiceAccountEmail) == "" {
		return "", errors.New("service account email is required for V4 signed URL")
	}
	expires := req.Expires
	if expires == 0 {
		expires = gcsV4DefaultTTL
	}
	expiresSec := int64(expires / time.Second)
	if expiresSec <= 0 || expires > gcsV4MaxTTL {
		return "", fmt.Errorf("V4 signed URL expiration %s must be between 1s and 7d", expires)
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	host := strings.TrimSpace(req.Host)
	if host == "" {
		host = gcsSigningHost
	}

	canonicalURI, canonicalQuery, stringToSign := buildV4StringToSign(
		method, host, req.Bucket, req.Object, req.ContentType, req.ServiceAccountEmail, now, expiresSec,
	)
	sig, err := sign(ctx, []byte(stringToSign))
	if err != nil {
		return "", fmt.Errorf("sign GCS V4 URL: %w", err)
	}
	if len(sig) == 0 {
		return "", errors.New("sign GCS V4 URL: empty signature")
	}
	return fmt.Sprintf("https://%s%s?%s&X-Goog-Signature=%s",
		host, canonicalURI, canonicalQuery, hex.EncodeToString(sig),
	), nil
}

func buildV4StringToSign(method, host, bucket, object, contentType, email string, now time.Time, expiresSec int64) (canonicalURI, canonicalQuery, stringToSign string) {
	datestamp := now.Format("20060102")
	timestamp := now.Format("20060102T150405Z")
	credentialScope := datestamp + "/auto/storage/goog4_request"
	credential := email + "/" + credentialScope

	headers := map[string]string{
		"host": host,
	}
	if ct := strings.TrimSpace(contentType); ct != "" {
		headers["content-type"] = ct
	}
	headerNames := make([]string, 0, len(headers))
	for k := range headers {
		headerNames = append(headerNames, k)
	}
	slices.Sort(headerNames)

	var canonicalHeaders strings.Builder
	for _, k := range headerNames {
		canonicalHeaders.WriteString(k)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(headers[k])
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerNames, ";")

	canonicalURI = "/" + gcsPercentEncode(bucket) + "/" + gcsPercentEncodePath(object)

	type kv struct{ k, v string }
	queryParams := []kv{
		{"X-Goog-Algorithm", gcsV4Algorithm},
		{"X-Goog-Credential", credential},
		{"X-Goog-Date", timestamp},
		{"X-Goog-Expires", strconv.FormatInt(expiresSec, 10)},
		{"X-Goog-SignedHeaders", signedHeaders},
	}
	var queryBuf strings.Builder
	for i, p := range queryParams {
		if i > 0 {
			queryBuf.WriteByte('&')
		}
		queryBuf.WriteString(gcsPercentEncode(p.k))
		queryBuf.WriteByte('=')
		queryBuf.WriteString(gcsPercentEncode(p.v))
	}
	canonicalQuery = queryBuf.String()

	canonicalRequest := method + "\n" +
		canonicalURI + "\n" +
		canonicalQuery + "\n" +
		canonicalHeaders.String() + "\n" +
		signedHeaders + "\n" +
		"UNSIGNED-PAYLOAD"

	hash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign = gcsV4Algorithm + "\n" +
		timestamp + "\n" +
		credentialScope + "\n" +
		hex.EncodeToString(hash[:])

	return canonicalURI, canonicalQuery, stringToSign
}

func gcsPercentEncodePath(object string) string {
	parts := strings.Split(object, "/")
	for i, p := range parts {
		parts[i] = gcsPercentEncode(p)
	}
	return strings.Join(parts, "/")
}

func gcsPercentEncode(s string) string {
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0x0F])
		}
	}
	return b.String()
}
