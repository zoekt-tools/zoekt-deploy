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

const (
	address  = "127.0.0.1:8765"
	callback = "http://" + address + "/callback"

	roleMCP   = "mcp"
	roleIndex = "index"

	dirPerm          = 0o700
	privateFileMode  = 0o600
	maxResponseBytes = 64 << 10

	registrationFormHTML = `<form method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button>Register the GitHub App</button></form>`

	completePageHTML = `<h1>{{.Name}} is registered</h1>
<p><a href="{{.URL}}">Install the GitHub App</a> in {{.Org}}.</p>
{{if .Repositories}}<p>Select Only select repositories. Select these repositories:</p>
<ul>{{range .Repositories}}<li>{{.}}</li>{{end}}</ul>{{end}}`
)

var (
	errBadConfig          = errors.New("bad configuration")
	errUnexpectedResponse = errors.New("unexpected response")

	loginName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)
	repoName  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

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

type options struct {
	role, org, name, origin string
	outputPath, keyPath     string
	repos                   []string
}

func main() {
	err := execute()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func execute() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return run(ctx)
}

func isHTTPSOrigin(origin string) bool {
	u, err := url.Parse(origin)

	return err == nil && u.Host != "" && origin == "https://"+u.Hostname()
}

func parseOptions() (options, error) {
	var opts options

	role := flag.String("role", roleMCP, "use mcp or index")
	org := flag.String("org", "", "owning GitHub organization")
	name := flag.String("name", "", "GitHub App name")
	origin := flag.String("url", "", "public URL from Terraform")
	output := flag.String("output", "", "path for the App credentials JSON")
	key := flag.String("key-output", "", "path for the separate PEM file")

	flag.Func("repository", "repository to select during installation, repeat as needed", func(repo string) error {
		if !repoName.MatchString(repo) || repo == "." || repo == ".." {
			return fmt.Errorf("%w: invalid repository name %q", errBadConfig, repo)
		}

		opts.repos = append(opts.repos, repo)

		return nil
	})
	flag.Parse()

	if flag.NArg() != 0 || (*role != roleMCP && *role != roleIndex) || !loginName.MatchString(*org) ||
		*name == "" || *output == "" || *key == "" {
		return opts, fmt.Errorf("%w: set --org, --name, --url, --output and --key-output; use --role mcp or index",
			errBadConfig)
	}

	if !isHTTPSOrigin(*origin) {
		return opts, fmt.Errorf("%w: --url must be an HTTPS origin", errBadConfig)
	}

	outputPath, err := filepath.Abs(*output)
	if err != nil {
		return opts, fmt.Errorf("resolve --output: %w", err)
	}

	keyPath, err := filepath.Abs(*key)
	if err != nil {
		return opts, fmt.Errorf("resolve --key-output: %w", err)
	}

	if outputPath == keyPath {
		return opts, fmt.Errorf("%w: the credentials and PEM paths must differ", errBadConfig)
	}

	opts.role, opts.org, opts.name, opts.origin = *role, *org, *name, *origin
	opts.outputPath, opts.keyPath = outputPath, keyPath

	return opts, nil
}

// resumeRegistration reports whether the output file already holds a matching registration.
func resumeRegistration(opts options) (bool, error) {
	data, err := os.ReadFile(opts.outputPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	var saved registration

	err = json.Unmarshal(data, &saved)
	if err != nil || saved.ID <= 0 || !loginName.MatchString(saved.Slug) ||
		saved.Name != opts.name || saved.Org != opts.org || saved.Role != opts.role || saved.Origin != opts.origin {
		return false, fmt.Errorf("%w: the file at %s belongs to a different or incomplete registration",
			errBadConfig, opts.outputPath)
	}

	info, err := os.Lstat(opts.keyPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return false, fmt.Errorf("%w: restore the PEM for %s at %s before you continue",
			errBadConfig, saved.Name, opts.keyPath)
	}

	printInstallation(installation{saved.Name, installationURL(saved.Slug), saved.Org, opts.repos})

	return true, nil
}

func prepareOutputs(opts options) error {
	for _, path := range []string{opts.outputPath, opts.keyPath} {
		_, err := os.Lstat(path)
		if err == nil {
			return fmt.Errorf("%w: a file already exists at %s", errBadConfig, path)
		}

		if !errors.Is(err, os.ErrNotExist) {
			return err
		}

		err = os.MkdirAll(filepath.Dir(path), dirPerm)
		if err != nil {
			return err
		}
	}

	return nil
}

func run(ctx context.Context) error {
	opts, err := parseOptions()
	if err != nil {
		return err
	}

	resumed, err := resumeRegistration(opts)
	if err != nil || resumed {
		return err
	}

	err = prepareOutputs(opts)
	if err != nil {
		return err
	}

	manifest, err := buildManifest(opts.role, opts.name, opts.origin)
	if err != nil {
		return err
	}

	return serveRegistration(ctx, opts, manifest)
}

type registrar struct {
	opts  options
	state string
	page  *template.Template
	done  chan struct{}
	lock  sync.Mutex
}

func (g *registrar) callback(w http.ResponseWriter, r *http.Request) {
	g.lock.Lock()
	defer g.lock.Unlock()

	select {
	case <-g.done:
		http.Error(w, "Registration already completed.", http.StatusConflict)

		return
	default:
	}

	query := r.URL.Query()
	if query.Get("state") != g.state || len(query["code"]) != 1 || query.Get("code") == "" {
		http.Error(w, "Start registration from the local page.", http.StatusBadRequest)

		return
	}

	app, err := convert(r.Context(), query.Get("code"))
	if err != nil {
		http.Error(w, "GitHub could not exchange the registration code.", http.StatusBadGateway)

		return
	}

	opts := g.opts
	if opts.role == roleIndex {
		app.ClientID = ""
		app.ClientSecret = ""
	}

	app.Name, app.Org, app.Role, app.Origin = opts.name, opts.org, opts.role, opts.origin

	err = saveRegistration(opts.outputPath, opts.keyPath, app)
	if err != nil {
		http.Error(w, "Could not save the App credentials. Check the output paths.", http.StatusInternalServerError)

		return
	}

	next := installation{app.Name, installationURL(app.Slug), app.Org, opts.repos}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = g.page.Execute(w, next)
	printInstallation(next)
	close(g.done)
}

func serveRegistration(ctx context.Context, opts options, manifest []byte) error {
	form := template.Must(template.New("register").Parse(registrationFormHTML))
	flow := &registrar{
		opts:  opts,
		state: rand.Text(),
		page:  template.Must(template.New("complete").Parse(completePageHTML)),
		done:  make(chan struct{}),
	}
	action := "https://github.com/organizations/" + opts.org + "/settings/apps/new?state=" + url.QueryEscape(flow.state)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = form.Execute(w, struct{ Action, Manifest string }{action, string(manifest)})
	})
	mux.HandleFunc("GET /callback", flow.callback)
	fmt.Printf("Use the %s organization owner account.\n", opts.org)

	err := loopback.Serve(ctx, address, flow.done, mux)
	if err != nil {
		return fmt.Errorf("serve the registration page: %w", err)
	}

	return nil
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
	if role == roleIndex {
		file = "index-app-manifest.json"
	}

	data, err := os.ReadFile(filepath.Join("deployments/cloudrun", file))
	if err != nil {
		return nil, err
	}

	var manifest map[string]any

	err = json.Unmarshal(data, &manifest)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", file, err)
	}

	manifest["name"] = name
	manifest["url"] = origin
	manifest["redirect_url"] = callback

	manifest["hook_attributes"] = map[string]any{"active": false, "url": origin}
	if role == roleMCP {
		manifest["callback_urls"] = []string{origin + "/link/callback/github"}
	}

	encoded, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("encode the manifest: %w", err)
	}

	return encoded, nil
}

func convert(ctx context.Context, code string) (registration, error) {
	var app registration

	endpoint := "https://api.github.com/app-manifests/" + url.PathEscape(code) + "/conversions"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return app, fmt.Errorf("build the conversion request: %w", err)
	}

	req.Header.Set("Accept", "application/vnd.github+json")

	res, err := loopback.NewClient().Do(req)
	if err != nil {
		return app, fmt.Errorf("convert the registration code: %w", err)
	}

	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusCreated {
		return app, fmt.Errorf("%w: GitHub returned HTTP %d", errUnexpectedResponse, res.StatusCode)
	}

	err = json.NewDecoder(io.LimitReader(res.Body, maxResponseBytes)).Decode(&app)
	if err != nil {
		return app, fmt.Errorf("decode the conversion response: %w", err)
	}

	if app.ID <= 0 || !loginName.MatchString(app.Slug) || !strings.HasPrefix(app.PEM, "-----BEGIN ") {
		return app, fmt.Errorf("%w: GitHub returned incomplete App credentials", errUnexpectedResponse)
	}

	return app, nil
}

func saveRegistration(output, key string, app registration) error {
	pem := app.PEM
	app.PEM = ""

	//nolint:gosec // The registration file stores the App credentials by design.
	data, err := json.Marshal(app)
	if err != nil {
		return fmt.Errorf("encode the registration: %w", err)
	}

	err = writeNew(key, []byte(pem))
	if err != nil {
		return err
	}

	err = writeNew(output, data)
	if err != nil {
		return errors.Join(err, os.Remove(key))
	}

	return nil
}

func writeNew(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		return err
	}

	_, err = file.Write(data)

	err = errors.Join(err, file.Close())
	if err != nil {
		return errors.Join(err, os.Remove(path))
	}

	return nil
}
