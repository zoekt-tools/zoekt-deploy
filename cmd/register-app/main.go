// Command register-app registers a GitHub App with browser approval.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"github.com/zoekt-tools/zoekt-deploy/internal/loopback"
)

const address = "127.0.0.1:8765"
const callback = "http://" + address + "/callback"

var registrationForm = template.Must(template.New("register").Parse(`<form method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button>Register the GitHub App</button></form>`))
var loginName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)
var repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
var completePage = template.Must(template.New("complete").Parse(`<h1>{{.Name}} is registered</h1>
<p><a href="{{.URL}}">Install the GitHub App</a> in {{.Org}}.</p>
{{if .Repositories}}<p>Select Only select repositories. Select these repositories:</p>
<ul>{{range .Repositories}}<li>{{.}}</li>{{end}}</ul>{{end}}`))

type registration struct {
	ID           int64  `json:"id"`
	Slug         string `json:"slug"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	PEM          string `json:"pem,omitempty"`
	Name         string `json:"name,omitempty"`
	Org          string `json:"org,omitempty"`
	Role         string `json:"role,omitempty"`
	Origin       string `json:"origin,omitempty"`
}

type installation struct {
	Name, URL, Org string
	Repositories   []string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	role := flag.String("role", "mcp", "use mcp or index")
	org := flag.String("org", "", "owning GitHub organization")
	name := flag.String("name", "", "GitHub App name")
	origin := flag.String("url", "", "public URL from Terraform")
	output := flag.String("output", "", "path for the App credentials JSON")
	key := flag.String("key-output", "", "path for the separate PEM file")
	var repos []string
	flag.Func("repository", "repository to select during installation, repeat as needed", func(name string) error {
		if !repoName.MatchString(name) || name == "." || name == ".." {
			return fmt.Errorf("invalid repository name %q", name)
		}
		repos = append(repos, name)
		return nil
	})
	flag.Parse()
	if flag.NArg() != 0 || (*role != "mcp" && *role != "index") || !loginName.MatchString(*org) || *name == "" || *output == "" || *key == "" {
		return errors.New("set --org, --name, --url, --output and --key-output; use --role mcp or index")
	}
	u, err := url.Parse(*origin)
	if err != nil || u.Host == "" || *origin != "https://"+u.Hostname() {
		return errors.New("--url must be an HTTPS origin")
	}
	outputPath, err := filepath.Abs(*output)
	if err != nil {
		return err
	}
	keyPath, err := filepath.Abs(*key)
	if err != nil {
		return err
	}
	if outputPath == keyPath {
		return errors.New("the credentials and PEM paths must differ")
	}
	if data, err := os.ReadFile(outputPath); err == nil {
		var saved registration
		if err := json.Unmarshal(data, &saved); err != nil || saved.ID <= 0 || !loginName.MatchString(saved.Slug) ||
			saved.Name != *name || saved.Org != *org || saved.Role != *role || saved.Origin != *origin {
			return fmt.Errorf("the file at %s belongs to a different or incomplete registration", outputPath)
		}
		if info, err := os.Lstat(keyPath); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("restore the PEM for %s at %s before you continue", saved.Name, keyPath)
		}
		printInstallation(installation{saved.Name, installationURL(saved.Slug), saved.Org, repos})
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, path := range []string{outputPath, keyPath} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("a file already exists at %s", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
	}
	manifest, err := buildManifest(*role, *name, *origin)
	if err != nil {
		return err
	}
	state := rand.Text()
	action := "https://github.com/organizations/" + *org + "/settings/apps/new?state=" + url.QueryEscape(state)
	done := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = registrationForm.Execute(w, struct{ Action, Manifest string }{action, string(manifest)})
	})
	var lock sync.Mutex
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		select {
		case <-done:
			http.Error(w, "Registration already completed.", http.StatusConflict)
			return
		default:
		}
		query := r.URL.Query()
		if query.Get("state") != state || len(query["code"]) != 1 || query.Get("code") == "" {
			http.Error(w, "Start registration from the local page.", http.StatusBadRequest)
			return
		}
		app, err := convert(r.Context(), query.Get("code"))
		if err != nil {
			http.Error(w, "GitHub could not exchange the registration code.", http.StatusBadGateway)
			return
		}
		if *role == "index" {
			app.ClientID = ""
			app.ClientSecret = ""
		}
		app.Name, app.Org, app.Role, app.Origin = *name, *org, *role, *origin
		if err := saveRegistration(outputPath, keyPath, app); err != nil {
			http.Error(w, "Could not save the App credentials. Check the output paths.", http.StatusInternalServerError)
			return
		}
		next := installation{app.Name, installationURL(app.Slug), app.Org, repos}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = completePage.Execute(w, next)
		printInstallation(next)
		close(done)
	})
	fmt.Printf("Use the %s organization owner account.\n", *org)
	return loopback.Serve(ctx, address, done, mux)
}

func installationURL(slug string) string {
	return "https://github.com/apps/" + slug + "/installations/new"
}

func printInstallation(next installation) {
	fmt.Printf("%s is registered. Install it in %s: %s\n", next.Name, next.Org, next.URL)
	if len(next.Repositories) != 0 {
		fmt.Println("Use Only select repositories. Select:", strings.Join(next.Repositories, ", "))
	}
}

func buildManifest(role, name, origin string) ([]byte, error) {
	file := "app-manifest.json"
	if role == "index" {
		file = "index-app-manifest.json"
	}
	data, err := os.ReadFile(filepath.Join("deployments/cloudrun", file))
	if err != nil {
		return nil, err
	}
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	manifest["name"] = name
	manifest["url"] = origin
	manifest["redirect_url"] = callback
	manifest["hook_attributes"] = map[string]any{"active": false, "url": origin}
	if role == "mcp" {
		manifest["callback_urls"] = []string{origin + "/link/callback/github"}
	}
	return json.Marshal(manifest)
}

func convert(ctx context.Context, code string) (registration, error) {
	var app registration
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.github.com/app-manifests/"+url.PathEscape(code)+"/conversions", nil)
	if err != nil {
		return app, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err := loopback.Client.Do(req)
	if err != nil {
		return app, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return app, fmt.Errorf("GitHub returned HTTP %d", res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&app); err != nil {
		return app, err
	}
	if app.ID <= 0 || !loginName.MatchString(app.Slug) || !strings.HasPrefix(app.PEM, "-----BEGIN ") {
		return app, errors.New("GitHub returned incomplete App credentials")
	}
	return app, nil
}

func saveRegistration(output, key string, app registration) error {
	pem := app.PEM
	app.PEM = ""
	data, err := json.Marshal(app)
	if err != nil {
		return err
	}
	if err := writeNew(key, []byte(pem)); err != nil {
		return err
	}
	if err := writeNew(output, data); err != nil {
		return errors.Join(err, os.Remove(key))
	}
	return nil
}

func writeNew(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err := errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}
