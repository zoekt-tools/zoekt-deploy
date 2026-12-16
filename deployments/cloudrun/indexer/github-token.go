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
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type appSigner func(context.Context, [sha256.Size]byte) ([]byte, error)

func run(ctx context.Context) error {
	if len(os.Args) != 1 {
		return errors.New("usage: github-app-token")
	}
	appID, err := strconv.ParseUint(os.Getenv("INDEX_GITHUB_APP_ID"), 10, 64)
	if err != nil || appID == 0 {
		return errors.New("set INDEX_GITHUB_APP_ID to a positive GitHub App ID")
	}
	repos := strings.Fields(os.Getenv("REPOSITORIES"))
	if len(repos) == 0 || len(repos) > 500 {
		return errors.New("set REPOSITORIES to between 1 and 500 repository names")
	}
	org := os.Getenv("GITHUB_ORG")
	if org == "" {
		return errors.New("set GITHUB_ORG to the GitHub organization login")
	}

	version := os.Getenv("INDEX_GITHUB_KMS_KEY_VERSION")
	if version == "" {
		return errors.New("set INDEX_GITHUB_KMS_KEY_VERSION to the index App's Cloud KMS key version")
	}
	signCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	sign, err := googleKMSSigner(signCtx, version)
	if err != nil {
		return err
	}
	jwt, err := appJWT(signCtx, sign, appID, time.Now())
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	token, err := installationToken(ctx, client, "https://api.github.com", jwt, org, repos)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, token)
	return err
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

func installationToken(ctx context.Context, client *http.Client, api, jwt, org string, repos []string) (string, error) {
	var install struct {
		ID int64 `json:"id"`
	}
	err := githubJSON(ctx, client, http.MethodGet, api+"/orgs/"+url.PathEscape(org)+"/installation", jwt, nil, &install)
	if err != nil {
		return "", fmt.Errorf("find the index App installation for %s: %w", org, err)
	}
	if install.ID <= 0 {
		return "", errors.New("GitHub did not return an index App installation ID")
	}

	payload := struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}{repos, map[string]string{"contents": "read"}}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	var grant struct {
		Token string `json:"token"`
	}
	path := fmt.Sprintf("%s/app/installations/%d/access_tokens", api, install.ID)
	if err := githubJSON(ctx, client, http.MethodPost, path, jwt, body, &grant); err != nil {
		return "", fmt.Errorf("request read access to the configured repositories: %w", err)
	}
	if grant.Token == "" || strings.IndexFunc(grant.Token, func(r rune) bool {
		return r <= ' ' || r == 127
	}) >= 0 {
		return "", errors.New("GitHub did not return a valid installation token")
	}
	return grant.Token, nil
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
