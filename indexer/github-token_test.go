package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testKeyVersion = "projects/example-test/locations/global/keyRings/github/cryptoKeys/index/cryptoKeyVersions/1"

func TestAppJWT(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	kms := googleKMSKey{version: testKeyVersion, hc: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.String() != "https://cloudkms.googleapis.com/v1/"+testKeyVersion+":asymmetricSign" {
			t.Fatal("expected a signing request for the index key version")
		}
		var payload struct {
			Digest   map[string][]byte `json:"digest"`
			Checksum uint32            `json:"digestCrc32c,string"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		digest := payload.Digest["sha256"]
		if payload.Checksum != crc32.Checksum(digest, crc32c) {
			t.Fatal("unexpected digest checksum")
		}
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest)
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(map[string]any{
			"signature":            signature,
			"signatureCrc32c":      fmt.Sprint(crc32.Checksum(signature, crc32c)),
			"verifiedDigestCrc32c": true,
			"name":                 testKeyVersion,
		})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}}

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
	if err := json.Unmarshal(claims, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "123" || got.Issued != now.Add(-time.Minute).Unix() || got.Expires != now.Add(9*time.Minute).Unix() {
		t.Fatalf("unexpected claims: %+v", got)
	}
	digest := sha256.Sum256([]byte(strings.Join(parts[:2], ".")))
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature); err != nil {
		t.Fatal(err)
	}
}

func TestKMSRejectsAnUnverifiedSignature(t *testing.T) {
	kms := googleKMSKey{version: testKeyVersion, hc: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"name":"` + testKeyVersion + `","signature":"YQ==","signatureCrc32c":"1","verifiedDigestCrc32c":true}`))}, nil
	})}}
	got, err := kms.sign(t.Context(), sha256.Sum256([]byte("test")))
	if got != nil || err == nil || !strings.Contains(err.Error(), "integrity check failed") {
		t.Fatalf("expected a signing integrity error and no signature: %v", err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestInstallationTokenScope(t *testing.T) {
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
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":456}`))}, nil
		case "POST /app/installations/456/access_tokens":
			var input struct {
				Repositories []string
				Permissions  map[string]string
			}
			if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(input.Repositories, repos) ||
				!reflect.DeepEqual(input.Permissions, map[string]string{"contents": "read"}) {
				t.Fatalf("unexpected token scope: %+v", input)
			}
			return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{"token":"test-token"}`))}, nil
		default:
			t.Fatalf("unexpected API call: %s", path)
			return nil, nil
		}
	})}
	grant, err := installationToken(t.Context(), client, "https://api.github.com", "test-jwt", "example-org", repos)
	if err != nil || grant.Token != "test-token" || len(calls) != 2 {
		t.Fatalf("installation lookup and scoped issuance failed: %v, %v", calls, err)
	}
}

func TestInstallationLookupErrorStopsIssuance(t *testing.T) {
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			t.Fatal("a failed lookup must not request a token")
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("private-response"))}, nil
	})}
	grant, err := installationToken(t.Context(), client, "https://api.github.com", "test-jwt", "example-org", []string{"shared"})
	if grant.Token != "" || err == nil || !strings.Contains(err.Error(), "HTTP 404") ||
		strings.Contains(err.Error(), "private-response") {
		t.Fatal("expected a sanitized GitHub status and no token")
	}
}
