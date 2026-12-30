package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type appSigner func(context.Context, [sha256.Size]byte) ([]byte, error)

type githubTokenGrant struct {
	Token     string
	ExpiresAt time.Time
}

func mintGitHubToken(ctx context.Context, appID uint64, kmsKeyVersion, org string, repos []string) (githubTokenGrant, error) {
	signCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	sign, err := googleKMSSigner(signCtx, kmsKeyVersion)
	if err != nil {
		return githubTokenGrant{}, err
	}
	jwt, err := appJWT(signCtx, sign, appID, time.Now())
	if err != nil {
		return githubTokenGrant{}, err
	}
	client := &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return installationToken(ctx, client, "https://api.github.com", jwt, org, repos)
}

func appJWT(ctx context.Context, sign appSigner, appID uint64, now time.Time) (string, error) {
	claims := fmt.Sprintf(`{"iss":%q,"iat":%d,"exp":%d}`,
		strconv.FormatUint(appID, 10), now.Add(-time.Minute).Unix(), now.Add(9*time.Minute).Unix())
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode([]byte(claims))
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := sign(ctx, sum)
	if err != nil {
		return "", fmt.Errorf("sign the GitHub App JWT: %w", err)
	}
	return unsigned + "." + encode(sig), nil
}

func installationToken(ctx context.Context, client *http.Client, api, jwt, org string, repos []string) (githubTokenGrant, error) {
	var install struct {
		ID int64 `json:"id"`
	}
	err := githubJSON(ctx, client, http.MethodGet, api+"/orgs/"+url.PathEscape(org)+"/installation", jwt, nil, &install)
	if err != nil {
		return githubTokenGrant{}, fmt.Errorf("find the index App installation for %s: %w", org, err)
	}
	if install.ID <= 0 {
		return githubTokenGrant{}, errors.New("GitHub did not return an index App installation ID")
	}

	payload := struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}{repos, map[string]string{"contents": "read"}}
	body, err := json.Marshal(payload)
	if err != nil {
		return githubTokenGrant{}, err
	}
	var grant struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("%s/app/installations/%d/access_tokens", api, install.ID)
	if err := githubJSON(ctx, client, http.MethodPost, path, jwt, body, &grant); err != nil {
		return githubTokenGrant{}, fmt.Errorf("request read access to the configured repositories: %w", err)
	}
	if grant.Token == "" || strings.IndexFunc(grant.Token, func(r rune) bool {
		return r <= ' ' || r == 127
	}) >= 0 {
		return githubTokenGrant{}, errors.New("GitHub did not return a valid installation token")
	}
	expiresAt := grant.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = time.Now().Add(50 * time.Minute)
	}
	return githubTokenGrant{Token: grant.Token, ExpiresAt: expiresAt}, nil
}

func githubJSON(ctx context.Context, client *http.Client, method, endpoint, jwt string, body []byte, dst any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	status := http.StatusOK
	if method == http.MethodPost {
		status = http.StatusCreated
	}
	if res.StatusCode != status {
		return fmt.Errorf("GitHub returned HTTP %d", res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(dst); err != nil {
		return errors.New("GitHub returned an invalid response")
	}
	return nil
}
