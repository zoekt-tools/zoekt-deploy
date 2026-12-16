package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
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

const loginAddress = "127.0.0.1:8766"
const redirectURI = "http://" + loginAddress + "/callback"

func login(ctx context.Context, dir string, cfg config, account string) error {
	var email string
	switch account {
	case "owner":
		email = cfg.OwnerEmail
	case "reader":
		email = cfg.ReaderEmail
	default:
		return errors.New("choose owner or reader")
	}
	if email == "" {
		return errors.New("set the test account email in config.json")
	}
	oauth, err := readJSON[oauthFile](filepath.Join(dir, mcpOAuthFile))
	if err != nil {
		return err
	}
	if !slices.Contains(oauth.Web.Redirects, redirectURI) {
		return fmt.Errorf("register %s as a redirect URI in the MCP OAuth client", redirectURI)
	}
	done := make(chan struct{})
	state := rand.Text()
	verifier := rand.Text() + rand.Text()
	sum := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"response_type": {"code"}, "client_id": {oauth.Web.ClientID}, "redirect_uri": {redirectURI},
		"scope": {"openid email"}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"login_hint": {email}, "prompt": {"select_account"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://accounts.google.com/o/oauth2/v2/auth?"+query.Encode(), http.StatusFound)
	})
	var lock sync.Mutex
	expiry := time.Now().Add(10 * time.Minute)
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		select {
		case <-done:
			http.Error(w, "Sign-in already completed.", http.StatusConflict)
			return
		default:
		}
		if q := r.URL.Query(); q.Get("state") != state || len(q["code"]) != 1 || q.Get("code") == "" || time.Now().After(expiry) {
			http.Error(w, "Start a new sign-in from the local address.", http.StatusBadRequest)
			return
		}
		token, err := exchangeLogin(r.Context(), oauth, r.URL.Query().Get("code"), verifier, email)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := writePrivate(filepath.Join(dir, account+".token"), []byte(token+"\n")); err != nil {
			http.Error(w, "Could not save the local token.", http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, "Sign-in complete. You can close this page.")
		close(done)
	})
	fmt.Println("Sign in as", email)
	return loopback.Serve(ctx, loginAddress, done, mux)
}

func exchangeLogin(ctx context.Context, oauth oauthFile, code, verifier, email string) (string, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"client_id": {oauth.Web.ClientID}, "client_secret": {oauth.Web.ClientSecret},
		"redirect_uri": {redirectURI}, "code_verifier": {verifier}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token struct {
		AccessToken string `json:"access_token"`
	}
	if err := googleJSON(req, &token); err != nil || token.AccessToken == "" {
		return "", errors.New("Google did not issue a usable token. Check the OAuth client.")
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, "https://openidconnect.googleapis.com/v1/userinfo", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	var user struct {
		Email    string
		Verified bool `json:"email_verified"`
	}
	if err := googleJSON(req, &user); err != nil {
		return "", errors.New("Google could not verify the test account.")
	}
	if user.Email != email || !user.Verified {
		return "", errors.New("Use the test Google account shown in the terminal.")
	}
	return token.AccessToken, nil
}

func googleJSON(req *http.Request, dst any) error {
	res, err := loopback.Client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("Google returned HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(dst)
}
