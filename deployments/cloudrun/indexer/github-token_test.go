package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testKeyVersion = "projects/example-test/locations/global/keyRings/github/cryptoKeys/index/cryptoKeyVersions/1"

var errUnexpectedCall = errors.New("unexpected API call")

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func fakeKMSKey(handler roundTrip) googleKMSKey {
	return googleKMSKey{version: testKeyVersion, hc: &http.Client{Transport: handler}}
}

func fakeKMS(t *testing.T, key *rsa.PrivateKey) googleKMSKey {
	t.Helper()

	return fakeKMSKey(func(req *http.Request) (*http.Response, error) {
		wantURL := "https://cloudkms.googleapis.com/v1/" + testKeyVersion + ":asymmetricSign"
		if req.Method != http.MethodPost || req.URL.String() != wantURL {
			t.Fatal("expected a signing request for the index key version")
		}

		var payload struct {
			Digest   map[string][]byte `json:"digest"`
			Checksum uint32            `json:"digestCrc32c,string"`
		}

		err := json.NewDecoder(req.Body).Decode(&payload)
		if err != nil {
			t.Fatal(err)
		}

		digest := payload.Digest["sha256"]
		if payload.Checksum != crc32.Checksum(digest, crc32c()) {
			t.Fatal("unexpected digest checksum")
		}

		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest)
		if err != nil {
			t.Fatal(err)
		}

		body, err := json.Marshal(map[string]any{
			"signature":            signature,
			"signatureCrc32c":      strconv.FormatUint(uint64(crc32.Checksum(signature, crc32c())), 10),
			"verifiedDigestCrc32c": true,
			"name":                 testKeyVersion,
		})
		if err != nil {
			t.Fatal(err)
		}

		return response(http.StatusOK, string(body)), nil
	})
}

func TestAppJWT(t *testing.T) {
	t.Parallel()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	kms := fakeKMS(t, key)
	now := time.Unix(1800000000, 0)

	jwt, err := appJWT(t.Context(), kms.sign, 123, now)
	if err != nil {
		t.Fatal(err)
	}

	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatal("expected three JWT segments")
	}

	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}

	var got struct {
		ID      string `json:"iss"`
		Issued  int64  `json:"iat"`
		Expires int64  `json:"exp"`
	}

	err = json.Unmarshal(claims, &got)
	if err != nil {
		t.Fatal(err)
	}

	if got.ID != "123" || got.Issued != now.Add(-time.Minute).Unix() || got.Expires != now.Add(jwtLifetime).Unix() {
		t.Fatalf("unexpected claims: %+v", got)
	}

	digest := sha256.Sum256([]byte(strings.Join(parts[:2], ".")))

	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}

	err = rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature)
	if err != nil {
		t.Fatal(err)
	}
}

func TestKMSRejectsAnUnverifiedSignature(t *testing.T) {
	t.Parallel()

	reply := `{"name":"` + testKeyVersion + `","signature":"YQ==","signatureCrc32c":"1","verifiedDigestCrc32c":true}`
	kms := fakeKMSKey(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, reply), nil
	})

	got, err := kms.sign(t.Context(), sha256.Sum256([]byte("test")))
	if got != nil || err == nil || !strings.Contains(err.Error(), "integrity check failed") {
		t.Fatalf("expected a signing integrity error and no signature: %v", err)
	}
}

func TestInstallationTokenScope(t *testing.T) {
	t.Parallel()

	repos := []string{"shared", "private"}

	var calls []string

	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		path := req.Method + " " + req.URL.Path
		calls = append(calls, path)

		if req.Header.Get("Authorization") != "Bearer test-jwt" {
			t.Fatal("expected the App JWT")
		}

		switch path {
		case "GET /orgs/example-org/installation":
			return response(http.StatusOK, `{"id":456}`), nil
		case "POST /app/installations/456/access_tokens":
			var input struct {
				Repositories []string          `json:"repositories"`
				Permissions  map[string]string `json:"permissions"`
			}

			err := json.NewDecoder(req.Body).Decode(&input)
			if err != nil {
				t.Fatal(err)
			}

			if !reflect.DeepEqual(input.Repositories, repos) ||
				!reflect.DeepEqual(input.Permissions, map[string]string{"contents": "read"}) {
				t.Fatalf("unexpected token scope: %+v", input)
			}

			return response(http.StatusCreated, `{"token":"test-token"}`), nil
		default:
			t.Fatalf("unexpected API call: %s", path)

			return nil, errUnexpectedCall
		}
	})}

	token, err := installationToken(t.Context(), client, "https://api.github.com", "test-jwt", "example-org", repos)
	if err != nil || token != "test-token" || len(calls) != 2 {
		t.Fatalf("installation lookup and scoped issuance failed: %v, %v", calls, err)
	}
}

func TestInstallationLookupErrorStopsIssuance(t *testing.T) {
	t.Parallel()

	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatal("a failed lookup must not request a token")
		}

		return response(http.StatusNotFound, "private-response"), nil
	})}

	token, err := installationToken(
		t.Context(), client, "https://api.github.com", "test-jwt", "example-org", []string{"shared"})
	if token != "" || err == nil || !strings.Contains(err.Error(), "HTTP 404") ||
		strings.Contains(err.Error(), "private-response") {
		t.Fatal("expected a sanitized GitHub status and no token")
	}
}
