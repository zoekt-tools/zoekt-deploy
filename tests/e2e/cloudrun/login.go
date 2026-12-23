package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zoekt-tools/zoekt-deploy/internal/loopback"
)

const (
	loginAddress = "127.0.0.1:8766"
	redirectURI  = "http://" + loginAddress + "/callback"

	loginTimeout     = 10 * time.Minute
	maxGoogleReplies = 64 << 10
)

type loginFlow struct {
	dir, account, email, state, verifier string
	oauth                                oauthFile
	expiry                               time.Time
	done                                 chan struct{}
	lock                                 sync.Mutex
}

func loginEmail(cfg config, account string) (string, error) {
	var email string

	switch account {
	case accountOwner:
		email = cfg.OwnerEmail
	case accountReader:
		email = cfg.ReaderEmail
	default:
		return "", fmt.Errorf("%w: choose owner or reader", errUsage)
	}

	if email == "" {
		return "", fmt.Errorf("%w: set the test account email in config.json", errBadConfig)
	}

	return email, nil
}

func login(ctx context.Context, dir string, cfg config, account string) error {
	email, err := loginEmail(cfg, account)
	if err != nil {
		return err
	}

	oauth, err := readJSON[oauthFile](filepath.Join(dir, mcpOAuthFile))
	if err != nil {
		return err
	}

	if !slices.Contains(oauth.Web.Redirects, redirectURI) {
		return fmt.Errorf("%w: register %s as a redirect URI in the MCP OAuth client", errBadConfig, redirectURI)
	}

	flow := &loginFlow{
		dir: dir, account: account, email: email, oauth: oauth,
		state: rand.Text(), verifier: rand.Text() + rand.Text(),
		expiry: time.Now().Add(loginTimeout), done: make(chan struct{}),
	}
	sum := sha256.Sum256([]byte(flow.verifier))
	query := url.Values{
		"response_type": {"code"}, "client_id": {oauth.Web.ClientID}, "redirect_uri": {redirectURI},
		"scope": {"openid email"}, "state": {flow.state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"login_hint": {email}, "prompt": {"select_account"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://accounts.google.com/o/oauth2/v2/auth?"+query.Encode(), http.StatusFound)
	})
	mux.HandleFunc("GET /callback", flow.callback)
	fmt.Println("Sign in as", email)

	err = loopback.Serve(ctx, loginAddress, flow.done, mux)
	if err != nil {
		return fmt.Errorf("serve the sign-in page: %w", err)
	}

	return nil
}

func (f *loginFlow) callback(w http.ResponseWriter, r *http.Request) {
	f.lock.Lock()
	defer f.lock.Unlock()

	select {
	case <-f.done:
		http.Error(w, "Sign-in already completed.", http.StatusConflict)

		return
	default:
	}

	query := r.URL.Query()
	if query.Get("state") != f.state || len(query["code"]) != 1 || query.Get("code") == "" || time.Now().After(f.expiry) {
		http.Error(w, "Start a new sign-in from the local address.", http.StatusBadRequest)

		return
	}

	token, err := exchangeLogin(r.Context(), f.oauth, query.Get("code"), f.verifier, f.email)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	err = writePrivate(filepath.Join(f.dir, f.account+".token"), []byte(token+"\n"))
	if err != nil {
		http.Error(w, "Could not save the local token.", http.StatusInternalServerError)

		return
	}

	_, _ = fmt.Fprintln(w, "Sign-in complete. You can close this page.")

	close(f.done)
}

func exchangeLogin(ctx context.Context, oauth oauthFile, code, verifier, email string) (string, error) {
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"client_id": {oauth.Web.ClientID}, "client_secret": {oauth.Web.ClientSecret},
		"redirect_uri": {redirectURI}, "code_verifier": {verifier},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("build the token request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	var token struct {
		AccessToken string `json:"access_token"`
	}

	err = googleJSON(req, &token)
	if err != nil || token.AccessToken == "" {
		return "", fmt.Errorf("%w: google did not issue a usable token, so check the OAuth client", errUnexpectedResponse)
	}

	req, err = http.NewRequestWithContext(ctx, http.MethodGet, "https://openidconnect.googleapis.com/v1/userinfo", nil)
	if err != nil {
		return "", fmt.Errorf("build the userinfo request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token.AccessToken)

	var user struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
	}

	err = googleJSON(req, &user)
	if err != nil {
		return "", fmt.Errorf("%w: google could not verify the test account", errUnexpectedResponse)
	}

	if user.Email != email || !user.Verified {
		return "", fmt.Errorf("%w: use the test Google account shown in the terminal", errCheckFailed)
	}

	return token.AccessToken, nil
}

func googleJSON(req *http.Request, dst any) error {
	res, err := loopback.NewClient().Do(req)
	if err != nil {
		return fmt.Errorf("call Google: %w", err)
	}

	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: the Google endpoint returned HTTP %d", errUnexpectedResponse, res.StatusCode)
	}

	err = json.NewDecoder(io.LimitReader(res.Body, maxGoogleReplies)).Decode(dst)
	if err != nil {
		return fmt.Errorf("decode the Google reply: %w", err)
	}

	return nil
}
