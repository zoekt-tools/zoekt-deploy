// Command cloudrun deploys, verifies, and removes a disposable test stack.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

const (
	deployment = "deployments/cloudrun"
	fixtures   = "tests/e2e/cloudrun/fixtures"
)

var (
	roles      = []string{"shared", "private", "removed"}
	runName    = regexp.MustCompile(`^[a-z][a-z0-9-]{1,14}[a-z0-9]$`)
	orgName    = regexp.MustCompile(`^[A-Za-z0-9-]+-test$`)
	keyVersion = regexp.MustCompile(`^(projects/[a-zA-Z0-9][a-zA-Z0-9_.:-]*/locations/[a-z0-9-]+/keyRings/[a-zA-Z0-9_-]+/cryptoKeys/[a-zA-Z0-9_-]+)/cryptoKeyVersions/[1-9][0-9]*$`)
)

type target struct {
	Project string `json:"project_id"`
	Region  string `json:"region"`
	Name    string `json:"name"`
	Org     string `json:"github_org"`
	Reader  string `json:"reader"`
}

type config struct {
	target
	Disposable  bool   `json:"disposable"`
	OwnerEmail  string `json:"owner_email"`
	ReaderEmail string `json:"reader_email"`
	Owner       string `json:"owner,omitempty"`
	ZoektSource string `json:"zoekt_source"`
	MCPSource   string `json:"mcp_source"`
	IndexKey    string `json:"index_github_kms_key_version"`
	MCPKey      string `json:"mcp_github_kms_key_version"`
}

type fields = map[string]any

type baseline struct {
	Identity target `json:"identity"`
	Cloud    fields `json:"cloud"`
	KeyRing  string `json:"key_ring,omitempty"`
}

type outputs struct {
	PublicURL    string            `json:"public_url"`
	Registry     string            `json:"artifact_repository"`
	IndexBucket  string            `json:"index_bucket"`
	IndexJob     string            `json:"index_job"`
	ProbeAccount string            `json:"probe_account"`
	Repositories map[string]string `json:"repositories"`
}

type app struct {
	ID           int64  `json:"id"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

type oauthFile struct {
	Web struct {
		ClientID     string   `json:"client_id"`
		ClientSecret string   `json:"client_secret"`
		Redirects    []string `json:"redirect_uris"`
	} `json:"web"`
}

func main() {
	syscall.Umask(0o077)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New("usage: go run ./tests/e2e/cloudrun RUN_DIR {preflight|bootstrap|oauth|keys|deploy|login|link|verify|grant|revoke|reindex|destroy}")
	}
	dir, err := filepath.Abs(args[0])
	if err != nil {
		return err
	}
	action := args[1]
	var phase string
	switch action {
	case "login", "link", "verify":
		if len(args) != 3 {
			return fmt.Errorf("specify an account or phase for %s", action)
		}
		phase = args[2]
	case "preflight", "bootstrap", "oauth", "keys", "deploy", "reindex", "grant", "revoke", "destroy":
		if len(args) != 2 {
			return errors.New("unexpected trailing arguments")
		}
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	cfg, err := readJSON[config](filepath.Join(dir, "config.json"))
	if err != nil {
		return err
	}
	if !cfg.Disposable || !runName.MatchString(cfg.Name) || !orgName.MatchString(cfg.Org) {
		return errors.New("use disposable=true, a separate resource name, and a GitHub org that ends in -test")
	}
	if action == "login" {
		return login(ctx, dir, cfg, phase)
	}

	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another command owns this run: %w", err)
	}
	if action == "preflight" || action == "bootstrap" {
		if err := preflight(ctx, dir, cfg); err != nil || action == "preflight" {
			return err
		}
	}
	base, err := loadBaseline(ctx, dir, cfg, action == "bootstrap")
	if action == "destroy" && errors.Is(err, os.ErrNotExist) {
		for _, name := range []string{"cloud.tfstate", "github.tfstate", "kms.tfstate"} {
			if _, stateErr := os.Stat(filepath.Join(dir, name)); !errors.Is(stateErr, os.ErrNotExist) {
				return fmt.Errorf("restore baseline.json before you remove the resources in %s", name)
			}
		}
		return printCleanup(dir, cfg)
	}
	if err != nil {
		return err
	}
	env, err := terraformEnv(ctx)
	if err != nil {
		return err
	}
	g := newRoot(fixtures, dir, "github", env)
	c := newRoot(deployment, dir, "cloud", env)
	kms := newRoot(kmsRoot, dir, "kms", env)
	githubVars := fields{"github_org": cfg.Org, "name": cfg.Name, "reader": cfg.Reader, "grant_reader": false}

	switch action {
	case "bootstrap":
		return bootstrap(ctx, dir, cfg, c, g, base.Cloud, githubVars)
	case "destroy":
		return destroy(ctx, dir, cfg, c, g, kms, base, githubVars)
	case "keys":
		return prepareKeys(ctx, dir, cfg, kms, base)
	case "oauth", "link":
		service, err := c.output(ctx)
		if err != nil {
			return err
		}
		if action == "oauth" {
			return printOAuth(dir, cfg, service)
		}
		return printLink(ctx, dir, cfg, service, phase)
	case "grant", "revoke":
		grant := action == "grant"
		githubVars["grant_reader"] = grant
		op := "delete"
		if grant {
			op = "create"
		}
		if err := g.apply(ctx, githubVars, false, func(changes []change) bool {
			return scopedReaderChange(changes, op)
		}); err != nil || grant {
			return err
		}
		phase = "revoked"
	}

	repos, err := g.output(ctx)
	if err != nil {
		return err
	}
	if action == "deploy" || action == "reindex" {
		return deploy(ctx, dir, cfg, c, kms, base, repos.Repositories, action == "reindex")
	}
	service, err := c.output(ctx)
	if err != nil {
		return err
	}
	return verify(ctx, dir, cfg, service, repos.Repositories, phase)
}

func readJSON[T any](path string) (T, error) {
	var value T
	data, err := os.ReadFile(path)
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return value, fmt.Errorf("read %s: %w", path, err)
	}
	return value, nil
}

func writeJSON(path string, value any) error {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(path, append(body, '\n'))
}

func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".zoekt-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = os.Stderr
	return cmd
}

func capture(ctx context.Context, name string, args ...string) (string, error) {
	out, err := command(ctx, name, args...).Output()
	return strings.TrimSpace(string(out)), err
}

func stream(ctx context.Context, name string, args ...string) error {
	cmd := command(ctx, name, args...)
	cmd.Stdout = os.Stdout
	return cmd.Run()
}

func loadBaseline(ctx context.Context, dir string, cfg config, create bool) (baseline, error) {
	path := filepath.Join(dir, "baseline.json")
	saved, err := readJSON[baseline](path)
	if errors.Is(err, os.ErrNotExist) && create {
		apis, err := apiBaseline(ctx, cfg.Project)
		if err != nil {
			return saved, err
		}
		var suffix [6]byte
		rand.Read(suffix[:])
		saved = baseline{
			Identity: cfg.target,
			Cloud: fields{"project_id": cfg.Project, "region": cfg.Region, "name": cfg.Name,
				"github_org": cfg.Org, "existing_apis": apis, "disposable": true, "index": nil, "http": nil, "secret_version": 1},
			KeyRing: fmt.Sprintf("%s-%x", cfg.Name, suffix),
		}
		return saved, writeJSON(path, saved)
	}
	if err != nil {
		return saved, err
	}
	if saved.Identity != cfg.target {
		return saved, errors.New("the configured targets differ from this run's baseline")
	}
	return saved, nil
}

func apiBaseline(ctx context.Context, project string) ([]string, error) {
	out, err := capture(ctx, "gcloud", "services", "list", "--enabled", "--project="+project, "--format=value(config.name)", "--quiet")
	apis := strings.Fields(out)
	slices.Sort(apis)
	return apis, err
}

func (b baseline) enabledAPIs() ([]string, error) {
	raw, err := json.Marshal(b.Cloud["existing_apis"])
	if err != nil {
		return nil, err
	}
	var apis []string
	err = json.Unmarshal(raw, &apis)
	return apis, err
}

func readGitHub[T any](ctx context.Context, path string, allowMissing bool) (*T, error) {
	header, body, err := githubResponse(ctx, path)
	if err != nil {
		parts := bytes.Fields(header)
		if allowMissing && len(parts) >= 2 && bytes.HasPrefix(parts[0], []byte("HTTP/")) && string(parts[1]) == "404" {
			return nil, nil
		}
		return nil, fmt.Errorf("GitHub could not read %s: %w", path, err)
	}
	var result T
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode GitHub response for %s: %w", path, err)
	}
	return &result, nil
}

func githubResponse(ctx context.Context, path string) (header, body []byte, err error) {
	cmd := exec.CommandContext(ctx, "gh", "api", "--include", path)
	data, err := cmd.Output()
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	header, body, _ = bytes.Cut(data, []byte("\n\n"))
	return header, body, err
}

func githubIdentity(ctx context.Context) (string, map[string]bool, error) {
	header, body, err := githubResponse(ctx, "user")
	if err != nil {
		return "", nil, fmt.Errorf("check GitHub CLI authentication: %w", err)
	}
	var user struct{ Login string }
	if err := json.Unmarshal(body, &user); err != nil || user.Login == "" {
		return "", nil, errors.New("GitHub did not return the authenticated login")
	}
	scopes := make(map[string]bool)
	for line := range strings.SplitSeq(string(header), "\n") {
		name, value, _ := strings.Cut(line, ":")
		if strings.EqualFold(name, "X-OAuth-Scopes") {
			for scope := range strings.SplitSeq(value, ",") {
				if scope = strings.TrimSpace(scope); scope != "" {
					scopes[scope] = true
				}
			}
		}
	}
	return user.Login, scopes, nil
}

type orgDetails struct {
	Base string `json:"default_repository_permission"`
}

func bootstrap(ctx context.Context, dir string, cfg config, cloud, github *root, base, vars fields) error {
	if _, err := os.Stat(filepath.Join(dir, "deployment.json")); err == nil {
		return errors.New("this run has a deployment; use deploy or destroy")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, stack := range []struct {
		root *root
		vars fields
	}{{github, vars}, {cloud, base}} {
		if err := stack.root.init(ctx); err != nil {
			return err
		}
		if err := stack.root.apply(ctx, stack.vars, false, noReplace); err != nil {
			return err
		}
	}
	g, err := github.output(ctx)
	if err != nil {
		return err
	}
	for _, role := range roles {
		if err := seed(ctx, cfg.Org, role, g.Repositories[role]); err != nil {
			return err
		}
	}
	c, err := cloud.output(ctx)
	if err != nil {
		return err
	}
	fmt.Println("Public URL:", c.PublicURL)
	fmt.Println("Artifact registry:", c.Registry)
	return nil
}

func fixtureSymbol(role string) string { return "ZoektFixture" + strings.ToUpper(role[:1]) + role[1:] }

func seed(ctx context.Context, org, role, repo string) error {
	path := "repos/" + org + "/" + repo
	info, err := readGitHub[struct{ Private bool }](ctx, path, false)
	if err != nil {
		return err
	}
	actions, err := readGitHub[struct{ Enabled bool }](ctx, path+"/actions/permissions", false)
	if err != nil {
		return err
	}
	if !info.Private || actions.Enabled {
		return fmt.Errorf("check fixture scope before writing to %s/%s", org, repo)
	}
	content := fmt.Sprintf("package fixture\n\nfunc %s() string {\n\treturn %q\n}\n", fixtureSymbol(role), "ZOEKTFIXTURE_"+strings.ToUpper(role))
	target := path + "/contents/fixture.go"
	file, err := readGitHub[struct{ Content string }](ctx, target, true)
	if err != nil {
		return err
	}
	if file == nil {
		if _, err := capture(ctx, "gh", "api", "--method", "PUT", target, "-f", "content="+base64.StdEncoding.EncodeToString([]byte(content)), "-f", "message=Add fixture"); err != nil {
			return err
		}
	} else if current, err := base64.StdEncoding.DecodeString(file.Content); err != nil || string(current) != content {
		return fmt.Errorf("unexpected contents in %s/%s/fixture.go", org, repo)
	}
	fmt.Printf("Fixture ready: %s/%s\n", org, repo)
	return nil
}

func destroy(ctx context.Context, dir string, cfg config, cloud, github, kms *root, base baseline, vars fields) error {
	var errs []error
	for _, stack := range []struct {
		root *root
		vars fields
	}{{cloud, base.Cloud}, {github, vars}} {
		if _, err := os.Stat(stack.root.state); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := stack.root.init(ctx); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := stack.root.apply(ctx, stack.vars, true, nil); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("some resources remain; run destroy again after checking the errors: %w", err)
	}
	if err := destroyKeys(ctx, dir, cfg, kms, base); err != nil {
		return fmt.Errorf("KMS cleanup is incomplete. Run destroy again after checking the error: %w", err)
	}
	org, err := readGitHub[orgDetails](ctx, "orgs/"+cfg.Org, false)
	if err != nil {
		return err
	}
	if org.Base == "" {
		return errors.New("use the test organization owner to check fixture removal")
	}
	for _, role := range roles {
		repo := cfg.Name + "-" + role
		found, err := readGitHub[fields](ctx, "repos/"+cfg.Org+"/"+repo, true)
		if err != nil {
			return err
		}
		if found != nil {
			return fmt.Errorf("the fixture %s still exists", repo)
		}
	}
	actual, err := apiBaseline(ctx, cfg.Project)
	if err != nil {
		return err
	}
	expected, err := base.enabledAPIs()
	if err != nil {
		return err
	}
	slices.Sort(expected)
	if !slices.Equal(actual, expected) {
		return fmt.Errorf("enabled APIs differ from the baseline: got %v, want %v", actual, expected)
	}
	fmt.Println("Terraform cleanup is complete. The enabled APIs match the baseline.")
	return printCleanup(dir, cfg)
}

func deploy(ctx context.Context, dir string, cfg config, cloud, kms *root, base baseline, repos map[string]string, reduced bool) error {
	if cfg.IndexKey == "" && cfg.MCPKey == "" {
		var err error
		cfg.IndexKey, cfg.MCPKey, err = preparedVersions(ctx, cfg, kms, base)
		if err != nil {
			return err
		}
	}
	indexKey, mcpKey := keyVersion.FindStringSubmatch(cfg.IndexKey), keyVersion.FindStringSubmatch(cfg.MCPKey)
	if len(indexKey) == 0 || len(mcpKey) == 0 {
		return errors.New("set both GitHub App KMS key versions in config.json")
	}
	if indexKey[1] == mcpKey[1] {
		return errors.New("use distinct Cloud KMS keys for indexing and MCP access")
	}
	priorPath := filepath.Join(dir, "deployment.json")
	_, priorErr := os.Stat(priorPath)
	hasPrior := priorErr == nil
	if errors.Is(priorErr, os.ErrNotExist) && reduced {
		return errors.New("deploy the full index before reindex")
	} else if priorErr != nil && !errors.Is(priorErr, os.ErrNotExist) {
		return priorErr
	}
	indexApp, err := readJSON[app](filepath.Join(dir, "github-index-app.json"))
	if err != nil {
		return err
	}
	mcpApp, err := readJSON[app](filepath.Join(dir, "github-app.json"))
	if err != nil {
		return err
	}
	if indexApp.ID == mcpApp.ID {
		return errors.New("use distinct GitHub Apps for indexing and MCP access")
	}
	for _, email := range []string{cfg.OwnerEmail, cfg.ReaderEmail} {
		if left, right, ok := strings.Cut(email, "@"); !ok || left == "" || right == "" {
			return errors.New("set both test Google email addresses")
		}
	}
	var names []string
	for _, role := range roles {
		if !reduced || role != "removed" {
			names = append(names, repos[role])
		}
	}
	out, err := cloud.output(ctx)
	if err != nil {
		return err
	}
	mcpOAuth, iapOAuth, err := readOAuthClients(dir, out.PublicURL)
	if err != nil {
		return err
	}
	images, err := registryImages(ctx, dir, cfg, out.Registry)
	if err != nil {
		return err
	}
	index := indexSettings{Image: images.Zoekt, Repositories: names, AppID: indexApp.ID, Key: cfg.IndexKey}
	httpSettings := fields{
		"image": images.MCP, "github_app_id": mcpApp.ID, "github_client_id": mcpApp.ClientID, "github_kms_key_version": cfg.MCPKey,
		"google_client_id": mcpOAuth.Web.ClientID, "google_web_client_id": mcpOAuth.Web.ClientID, "iap_client_id": iapOAuth.Web.ClientID,
		"allowed_domains": []string{strings.SplitN(cfg.OwnerEmail, "@", 2)[1], strings.SplitN(cfg.ReaderEmail, "@", 2)[1]},
		"iap_members":     []string{"user:" + cfg.OwnerEmail, "user:" + cfg.ReaderEmail}, "probe_operator": "user:" + cfg.OwnerEmail,
	}
	secrets, err := json.Marshal(map[string]string{"github-app-secret": mcpApp.ClientSecret, "google-web-secret": mcpOAuth.Web.ClientSecret})
	if err != nil {
		return err
	}
	cloud.env["TF_VAR_secrets"] = string(secrets)
	cloud.env["TF_VAR_iap_client_secret"] = iapOAuth.Web.ClientSecret

	if !reduced && !hasPrior {
		// Create the index job first so CURRENT.json exists before the server starts.
		indexOnly := maps.Clone(base.Cloud)
		indexOnly["index"] = index
		indexOnly["http"] = nil
		if err := cloud.apply(ctx, indexOnly, false, deployChanges); err != nil {
			return err
		}
		out, err = cloud.output(ctx)
		if err != nil {
			return err
		}
		if err := executeIndexJob(ctx, cfg.Project, cfg.Region, out.IndexJob); err != nil {
			return err
		}
		if err := indexPublished(ctx, out.IndexBucket, len(names)); err != nil {
			return err
		}
	}

	settings := maps.Clone(base.Cloud)
	settings["index"] = index
	settings["http"] = httpSettings
	if err := writeJSON(priorPath, settings); err != nil {
		return err
	}
	if err := cloud.apply(ctx, settings, false, deployChanges); err != nil {
		return err
	}
	if reduced || hasPrior {
		out, err = cloud.output(ctx)
		if err != nil {
			return err
		}
		if err := executeIndexJob(ctx, cfg.Project, cfg.Region, out.IndexJob); err != nil {
			return err
		}
		return indexPublished(ctx, out.IndexBucket, len(names))
	}
	return nil
}

type indexSettings struct {
	Image        string   `json:"image"`
	Repositories []string `json:"repositories"`
	AppID        int64    `json:"github_app_id"`
	Key          string   `json:"github_kms_key_version"`
}

func executeIndexJob(ctx context.Context, project, region, job string) error {
	if job == "" {
		return errors.New("missing index_job output from Terraform")
	}
	return stream(ctx, "gcloud", "run", "jobs", "execute", job, "--region="+region, "--project="+project, "--wait", "--quiet")
}

func indexPublished(ctx context.Context, bucket string, count int) error {
	raw, err := capture(ctx, "gcloud", "storage", "cat", "gs://"+bucket+"/CURRENT.json")
	if err != nil {
		return err
	}
	var current struct {
		ID    string `json:"id"`
		Repos []struct {
			Shards []struct {
				Object string `json:"object"`
			} `json:"shards"`
		} `json:"repos"`
	}
	if err := json.Unmarshal([]byte(raw), &current); err != nil {
		return fmt.Errorf("decode CURRENT.json: %w", err)
	}
	if current.ID == "" || len(current.Repos) != count {
		return fmt.Errorf("CURRENT.json does not contain the expected %d repositories (got %d)", count, len(current.Repos))
	}
	var shards int
	for _, repo := range current.Repos {
		shards += len(repo.Shards)
	}
	if shards < count {
		return fmt.Errorf("CURRENT.json contains %d shards for %d repositories", shards, count)
	}
	fmt.Printf("Manifest ready: %s (%d repos, %d shards)\n", current.ID, len(current.Repos), shards)
	return nil
}
