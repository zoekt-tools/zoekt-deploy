// Command cloudrun deploys, verifies, and removes a disposable test stack.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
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

	privateUmask    = 0o077
	privateFileMode = 0o600
	minArgs         = 2
	argsWithPhase   = 3

	actionPreflight = "preflight"
	actionBootstrap = "bootstrap"
	actionOAuth     = "oauth"
	actionKeys      = "keys"
	actionDeploy    = "deploy"
	actionLogin     = "login"
	actionLink      = "link"
	actionVerify    = "verify"
	actionGrant     = "grant"
	actionRevoke    = "revoke"
	actionReindex   = "reindex"
	actionDestroy   = "destroy"

	accountOwner  = "owner"
	accountReader = "reader"

	roleShared  = "shared"
	rolePrivate = "private"
	roleRemoved = "removed"

	phaseRevoked  = "revoked"
	phaseReduced  = "reduced"
	phaseUnlinked = "unlinked"

	keyName = "name"
)

var (
	errUsage              = errors.New("usage")
	errBadConfig          = errors.New("bad configuration")
	errUnexpectedResponse = errors.New("unexpected response")
	errCheckFailed        = errors.New("check failed")

	runName    = regexp.MustCompile(`^[a-z][a-z0-9-]{1,14}[a-z0-9]$`)
	orgName    = regexp.MustCompile(`^[A-Za-z0-9-]+-test$`)
	keyVersion = regexp.MustCompile(
		`^(projects/[a-zA-Z0-9][a-zA-Z0-9_.:-]*/locations/[a-z0-9-]+/keyRings/[a-zA-Z0-9_-]+/cryptoKeys/[a-zA-Z0-9_-]+)` +
			`/cryptoKeyVersions/[1-9][0-9]*$`)
)

func fixtureRoles() []string { return []string{roleShared, rolePrivate, roleRemoved} }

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

type invocation struct {
	dir, action, snapshot, phase string
}

type stacks struct {
	github, cloud, kms *root
}

func main() {
	syscall.Umask(privateUmask)

	err := execute()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func execute() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return run(ctx, os.Args[1:])
}

func parseInvocation(args []string) (invocation, error) {
	if len(args) < minArgs {
		return invocation{}, fmt.Errorf("%w: go run ./tests/e2e/cloudrun RUN_DIR "+
			"{preflight|bootstrap|oauth|keys|deploy|login|link|verify|grant|revoke|reindex|destroy}", errUsage)
	}

	dir, err := filepath.Abs(args[0])
	if err != nil {
		return invocation{}, err
	}

	inv := invocation{dir: dir, action: args[1]}

	switch inv.action {
	case actionLogin, actionLink, actionVerify:
		if len(args) != argsWithPhase {
			return inv, fmt.Errorf("%w: specify an account or phase for %s", errUsage, inv.action)
		}

		inv.phase = args[2]
	case actionDeploy, actionReindex:
		flags := flag.NewFlagSet(inv.action, flag.ContinueOnError)
		flags.StringVar(&inv.snapshot, "snapshot", "", "new snapshot name")

		err := flags.Parse(args[2:])
		if err != nil {
			return inv, fmt.Errorf("parse the %s arguments: %w", inv.action, err)
		}

		if flags.NArg() != 0 {
			return inv, fmt.Errorf("%w: unexpected deployment arguments", errUsage)
		}
	case actionPreflight, actionBootstrap, actionOAuth, actionKeys, actionGrant, actionRevoke, actionDestroy:
		if len(args) != minArgs {
			return inv, fmt.Errorf("%w: unexpected trailing arguments", errUsage)
		}
	default:
		return inv, fmt.Errorf("%w: unknown action %q", errUsage, inv.action)
	}

	return inv, nil
}

func loadConfig(dir string) (config, error) {
	cfg, err := readJSON[config](filepath.Join(dir, "config.json"))
	if err != nil {
		return cfg, err
	}

	if !cfg.Disposable || !runName.MatchString(cfg.Name) || !orgName.MatchString(cfg.Org) {
		return cfg, fmt.Errorf("%w: use disposable=true, a separate resource name, and a GitHub org that ends in -test",
			errBadConfig)
	}

	return cfg, nil
}

func lockRun(dir string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, privateFileMode)
	if err != nil {
		return nil, err
	}

	err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("another command owns this run: %w", err), lock.Close())
	}

	return lock, nil
}

func cleanupWithoutBaseline(dir string, cfg config) error {
	for _, name := range []string{"cloud.tfstate", "github.tfstate", "kms.tfstate"} {
		_, err := os.Stat(filepath.Join(dir, name))
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: restore baseline.json before you remove the resources in %s", errBadConfig, name)
		}
	}

	return printCleanup(dir, cfg)
}

func run(ctx context.Context, args []string) error {
	inv, err := parseInvocation(args)
	if err != nil {
		return err
	}

	cfg, err := loadConfig(inv.dir)
	if err != nil {
		return err
	}

	if inv.action == actionLogin {
		return login(ctx, inv.dir, cfg, inv.phase)
	}

	lock, err := lockRun(inv.dir)
	if err != nil {
		return err
	}

	defer func() { _ = lock.Close() }()

	if inv.action == actionPreflight || inv.action == actionBootstrap {
		err := preflight(ctx, inv.dir, cfg)
		if err != nil || inv.action == actionPreflight {
			return err
		}
	}

	base, err := loadBaseline(ctx, inv.dir, cfg, inv.action == actionBootstrap)
	if inv.action == actionDestroy && errors.Is(err, os.ErrNotExist) {
		return cleanupWithoutBaseline(inv.dir, cfg)
	}

	if err != nil {
		return err
	}

	env, err := terraformEnv(ctx)
	if err != nil {
		return err
	}

	return dispatch(ctx, inv, cfg, base, stacks{
		github: newRoot(fixtures, inv.dir, "github", env),
		cloud:  newRoot(deployment, inv.dir, "cloud", env),
		kms:    newRoot(kmsRoot, inv.dir, "kms", env),
	})
}

func dispatch(ctx context.Context, inv invocation, cfg config, base baseline, st stacks) error {
	githubVars := fields{keyName: cfg.Name, "github_org": cfg.Org, "reader": cfg.Reader, "grant_reader": false}

	switch inv.action {
	case actionBootstrap:
		return bootstrap(ctx, inv.dir, cfg, st.cloud, st.github, base.Cloud, githubVars)
	case actionDestroy:
		return destroy(ctx, inv.dir, cfg, st, base, githubVars)
	case actionKeys:
		return prepareKeys(ctx, inv.dir, cfg, st.kms, base)
	case actionOAuth, actionLink:
		return handoff(ctx, inv, cfg, st.cloud)
	case actionGrant:
		return setReaderAccess(ctx, st.github, githubVars, true)
	case actionRevoke:
		err := setReaderAccess(ctx, st.github, githubVars, false)
		if err != nil {
			return err
		}

		return verifyStack(ctx, inv.dir, cfg, st, phaseRevoked)
	case actionDeploy, actionReindex:
		repos, err := st.github.output(ctx)
		if err != nil {
			return err
		}

		return deploy(ctx, inv.dir, cfg, st, base, repos.Repositories, inv.action == actionReindex, inv.snapshot)
	default:
		return verifyStack(ctx, inv.dir, cfg, st, inv.phase)
	}
}

func handoff(ctx context.Context, inv invocation, cfg config, cloud *root) error {
	service, err := cloud.output(ctx)
	if err != nil {
		return err
	}

	if inv.action == actionOAuth {
		return printOAuth(inv.dir, cfg, service)
	}

	return printLink(ctx, inv.dir, cfg, service, inv.phase)
}

func setReaderAccess(ctx context.Context, github *root, vars fields, grant bool) error {
	vars["grant_reader"] = grant

	op := "delete"
	if grant {
		op = "create"
	}

	return github.apply(ctx, vars, false, func(changes []change) bool {
		return scopedReaderChange(changes, op)
	})
}

func verifyStack(ctx context.Context, dir string, cfg config, st stacks, phase string) error {
	repos, err := st.github.output(ctx)
	if err != nil {
		return err
	}

	service, err := st.cloud.output(ctx)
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

	err = json.Unmarshal(data, &value)
	if err != nil {
		return value, fmt.Errorf("read %s: %w", path, err)
	}

	return value, nil
}

func writeJSON(path string, value any) error {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}

	return writePrivate(path, append(body, '\n'))
}

func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".zoekt-*")
	if err != nil {
		return err
	}

	defer func() { _ = os.Remove(tmp.Name()) }()

	_, writeErr := tmp.Write(data)

	err = errors.Join(writeErr, tmp.Close())
	if err != nil {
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
	if err != nil {
		err = fmt.Errorf("run %s: %w", name, err)
	}

	return strings.TrimSpace(string(out)), err
}

func stream(ctx context.Context, name string, args ...string) error {
	cmd := command(ctx, name, args...)
	cmd.Stdout = os.Stdout

	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("run %s: %w", name, err)
	}

	return nil
}

func newBaseline(ctx context.Context, cfg config) (baseline, error) {
	apis, err := apiBaseline(ctx, cfg.Project)
	if err != nil {
		return baseline{}, err
	}

	var suffix [6]byte

	_, err = rand.Read(suffix[:])
	if err != nil {
		return baseline{}, fmt.Errorf("generate the key ring suffix: %w", err)
	}

	return baseline{
		Identity: cfg.target,
		Cloud: fields{
			"project_id": cfg.Project, "region": cfg.Region, keyName: cfg.Name,
			"github_org": cfg.Org, "existing_apis": apis, "disposable": true, "index": nil, "http": nil, "secret_version": 1,
		},
		KeyRing: fmt.Sprintf("%s-%x", cfg.Name, suffix),
	}, nil
}

func loadBaseline(ctx context.Context, dir string, cfg config, create bool) (baseline, error) {
	path := filepath.Join(dir, "baseline.json")

	saved, err := readJSON[baseline](path)
	if errors.Is(err, os.ErrNotExist) && create {
		saved, err = newBaseline(ctx, cfg)
		if err != nil {
			return saved, err
		}

		return saved, writeJSON(path, saved)
	}

	if err != nil {
		return saved, err
	}

	if saved.Identity != cfg.target {
		return saved, fmt.Errorf("%w: the configured targets differ from this run's baseline", errBadConfig)
	}

	return saved, nil
}

func apiBaseline(ctx context.Context, project string) ([]string, error) {
	out, err := capture(ctx, "gcloud", "services", "list", "--enabled", "--project="+project,
		"--format=value(config.name)", "--quiet")
	apis := strings.Fields(out)
	slices.Sort(apis)

	return apis, err
}

func (b baseline) enabledAPIs() ([]string, error) {
	raw, err := json.Marshal(b.Cloud["existing_apis"])
	if err != nil {
		return nil, fmt.Errorf("encode the enabled APIs: %w", err)
	}

	var apis []string

	err = json.Unmarshal(raw, &apis)
	if err != nil {
		return nil, fmt.Errorf("decode the enabled APIs: %w", err)
	}

	return apis, nil
}

func readGitHub[T any](ctx context.Context, path string) (T, error) {
	value, _, err := fetchGitHub[T](ctx, path, false)

	return value, err
}

func lookupGitHub[T any](ctx context.Context, path string) (T, bool, error) {
	return fetchGitHub[T](ctx, path, true)
}

func fetchGitHub[T any](ctx context.Context, path string, allowMissing bool) (T, bool, error) {
	var result T

	header, body, err := githubResponse(ctx, path)
	if err != nil {
		parts := bytes.Fields(header)
		if allowMissing && len(parts) >= minArgs && bytes.HasPrefix(parts[0], []byte("HTTP/")) && string(parts[1]) == "404" {
			return result, false, nil
		}

		return result, false, fmt.Errorf("GitHub could not read %s: %w", path, err)
	}

	err = json.Unmarshal(body, &result)
	if err != nil {
		return result, false, fmt.Errorf("decode GitHub response for %s: %w", path, err)
	}

	return result, true, nil
}

func githubResponse(ctx context.Context, path string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, "gh", "api", "--include", path)

	data, err := cmd.Output()
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	header, body, _ := bytes.Cut(data, []byte("\n\n"))

	if err != nil {
		err = fmt.Errorf("run gh api: %w", err)
	}

	return header, body, err
}

func githubIdentity(ctx context.Context) (string, map[string]bool, error) {
	header, body, err := githubResponse(ctx, "user")
	if err != nil {
		return "", nil, fmt.Errorf("check GitHub CLI authentication: %w", err)
	}

	var user struct {
		Login string `json:"login"`
	}

	err = json.Unmarshal(body, &user)
	if err != nil || user.Login == "" {
		return "", nil, fmt.Errorf("%w: GitHub did not return the authenticated login", errUnexpectedResponse)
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
	_, err := os.Stat(filepath.Join(dir, "deployment.json"))
	if err == nil {
		return fmt.Errorf("%w: this run has a deployment; use deploy or destroy", errBadConfig)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	for _, stack := range []struct {
		root *root
		vars fields
	}{{github, vars}, {cloud, base}} {
		err := stack.root.init(ctx)
		if err != nil {
			return err
		}

		err = stack.root.apply(ctx, stack.vars, false, noReplace)
		if err != nil {
			return err
		}
	}

	githubOut, err := github.output(ctx)
	if err != nil {
		return err
	}

	for _, role := range fixtureRoles() {
		err := seed(ctx, cfg.Org, role, githubOut.Repositories[role])
		if err != nil {
			return err
		}
	}

	cloudOut, err := cloud.output(ctx)
	if err != nil {
		return err
	}

	fmt.Println("Public URL:", cloudOut.PublicURL)
	fmt.Println("Artifact registry:", cloudOut.Registry)

	return nil
}

func fixtureSymbol(role string) string { return "ZoektFixture" + strings.ToUpper(role[:1]) + role[1:] }

func seed(ctx context.Context, org, role, repo string) error {
	path := "repos/" + org + "/" + repo

	info, err := readGitHub[struct{ Private bool }](ctx, path)
	if err != nil {
		return err
	}

	actions, err := readGitHub[struct{ Enabled bool }](ctx, path+"/actions/permissions")
	if err != nil {
		return err
	}

	if !info.Private || actions.Enabled {
		return fmt.Errorf("%w: check fixture scope before writing to %s/%s", errCheckFailed, org, repo)
	}

	content := fmt.Sprintf("package fixture\n\nfunc %s() string {\n\treturn %q\n}\n",
		fixtureSymbol(role), "ZOEKTFIXTURE_"+strings.ToUpper(role))
	target := path + "/contents/fixture.go"

	file, found, err := lookupGitHub[struct{ Content string }](ctx, target)
	if err != nil {
		return err
	}

	if !found {
		encoded := base64.StdEncoding.EncodeToString([]byte(content))

		_, err = capture(ctx, "gh", "api", "--method", "PUT", target, "-f", "content="+encoded, "-f", "message=Add fixture")
		if err != nil {
			return err
		}
	} else {
		current, err := base64.StdEncoding.DecodeString(file.Content)
		if err != nil || string(current) != content {
			return fmt.Errorf("%w: unexpected contents in %s/%s/fixture.go", errCheckFailed, org, repo)
		}
	}

	fmt.Printf("Fixture ready: %s/%s\n", org, repo)

	return nil
}

func destroyStacks(ctx context.Context, st stacks, base baseline, vars fields) error {
	var errs []error

	for _, stack := range []struct {
		root *root
		vars fields
	}{{st.cloud, base.Cloud}, {st.github, vars}} {
		_, err := os.Stat(stack.root.state)
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			errs = append(errs, err)

			continue
		}

		err = stack.root.init(ctx)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		err = stack.root.apply(ctx, stack.vars, true, nil)
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func checkFixturesRemoved(ctx context.Context, cfg config) error {
	org, err := readGitHub[orgDetails](ctx, "orgs/"+cfg.Org)
	if err != nil {
		return err
	}

	if org.Base == "" {
		return fmt.Errorf("%w: use the test organization owner to check fixture removal", errBadConfig)
	}

	for _, role := range fixtureRoles() {
		repo := cfg.Name + "-" + role

		_, found, err := lookupGitHub[fields](ctx, "repos/"+cfg.Org+"/"+repo)
		if err != nil {
			return err
		}

		if found {
			return fmt.Errorf("%w: the fixture %s still exists", errCheckFailed, repo)
		}
	}

	return nil
}

func checkAPIsRestored(ctx context.Context, cfg config, base baseline) error {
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
		return fmt.Errorf("%w: enabled APIs differ from the baseline: got %v, want %v", errCheckFailed, actual, expected)
	}

	return nil
}

func destroy(ctx context.Context, dir string, cfg config, st stacks, base baseline, vars fields) error {
	err := destroyStacks(ctx, st, base, vars)
	if err != nil {
		return fmt.Errorf("some resources remain; run destroy again after checking the errors: %w", err)
	}

	err = destroyKeys(ctx, dir, cfg, st.kms, base)
	if err != nil {
		return fmt.Errorf("KMS cleanup is incomplete. Run destroy again after checking the error: %w", err)
	}

	err = checkFixturesRemoved(ctx, cfg)
	if err != nil {
		return err
	}

	err = checkAPIsRestored(ctx, cfg, base)
	if err != nil {
		return err
	}

	fmt.Println("Terraform cleanup is complete. The enabled APIs match the baseline.")

	return printCleanup(dir, cfg)
}

func keyVersions(ctx context.Context, cfg config, kms *root, base baseline) (string, string, error) {
	indexVersion, mcpVersion := cfg.IndexKey, cfg.MCPKey

	if indexVersion == "" && mcpVersion == "" {
		var err error

		indexVersion, mcpVersion, err = preparedVersions(ctx, cfg, kms, base)
		if err != nil {
			return "", "", err
		}
	}

	indexKey, mcpKey := keyVersion.FindStringSubmatch(indexVersion), keyVersion.FindStringSubmatch(mcpVersion)
	if len(indexKey) == 0 || len(mcpKey) == 0 {
		return "", "", fmt.Errorf("%w: set both GitHub App KMS key versions in config.json", errBadConfig)
	}

	if indexKey[1] == mcpKey[1] {
		return "", "", fmt.Errorf("%w: use distinct Cloud KMS keys for indexing and MCP access", errBadConfig)
	}

	return indexVersion, mcpVersion, nil
}

func checkEmails(cfg config) error {
	for _, email := range []string{cfg.OwnerEmail, cfg.ReaderEmail} {
		if left, right, ok := strings.Cut(email, "@"); !ok || left == "" || right == "" {
			return fmt.Errorf("%w: set both test Google email addresses", errBadConfig)
		}
	}

	return nil
}

func emailDomain(email string) string {
	_, domain, _ := strings.Cut(email, "@")

	return domain
}

func repositoryNames(repos map[string]string, reduced bool) []string {
	var names []string

	for _, role := range fixtureRoles() {
		if !reduced || role != roleRemoved {
			names = append(names, repos[role])
		}
	}

	return names
}

func readPriorIndex(path string, reduced bool) (indexSettings, error) {
	prior, err := readJSON[struct {
		Index indexSettings `json:"index"`
	}](path)
	if errors.Is(err, os.ErrNotExist) && reduced {
		return prior.Index, fmt.Errorf("%w: deploy the full snapshot before reindex", errBadConfig)
	}

	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return prior.Index, err
	}

	return prior.Index, nil
}

func readApps(dir string) (app, app, error) {
	indexApp, err := readJSON[app](filepath.Join(dir, "github-index-app.json"))
	if err != nil {
		return indexApp, app{}, err
	}

	mcpApp, err := readJSON[app](filepath.Join(dir, "github-app.json"))
	if err != nil {
		return indexApp, mcpApp, err
	}

	if indexApp.ID == mcpApp.ID {
		return indexApp, mcpApp, fmt.Errorf("%w: use distinct GitHub Apps for indexing and MCP access", errBadConfig)
	}

	return indexApp, mcpApp, nil
}

func httpSettings(cfg config, image string, mcpApp app, mcpOAuth, iapOAuth oauthFile) fields {
	return fields{
		"image": image, "github_app_id": mcpApp.ID, "github_client_id": mcpApp.ClientID,
		"github_kms_key_version": cfg.MCPKey,
		"google_client_id":       mcpOAuth.Web.ClientID, "google_web_client_id": mcpOAuth.Web.ClientID,
		"iap_client_id":   iapOAuth.Web.ClientID,
		"allowed_domains": []string{emailDomain(cfg.OwnerEmail), emailDomain(cfg.ReaderEmail)},
		"iap_members":     []string{"user:" + cfg.OwnerEmail, "user:" + cfg.ReaderEmail},
		"probe_operator":  "user:" + cfg.OwnerEmail,
	}
}

func snapshotName(snapshot string, reduced bool) string {
	switch {
	case snapshot != "":
		return snapshot
	case reduced:
		return phaseReduced
	default:
		return "initial"
	}
}

func setSecrets(cloud *root, mcpApp app, mcpOAuth, iapOAuth oauthFile) error {
	secrets, err := json.Marshal(map[string]string{
		"github-app-secret": mcpApp.ClientSecret, "google-web-secret": mcpOAuth.Web.ClientSecret,
	})
	if err != nil {
		return fmt.Errorf("encode the runtime secrets: %w", err)
	}

	cloud.env["TF_VAR_secrets"] = string(secrets)
	cloud.env["TF_VAR_iap_client_secret"] = iapOAuth.Web.ClientSecret

	return nil
}

type deployInputs struct {
	cfg              config
	prior            indexSettings
	indexApp, mcpApp app
}

func loadDeployInputs(
	ctx context.Context, dir string, cfg config, kms *root, base baseline, reduced bool,
) (deployInputs, error) {
	var inputs deployInputs

	var err error

	cfg.IndexKey, cfg.MCPKey, err = keyVersions(ctx, cfg, kms, base)
	if err != nil {
		return inputs, err
	}

	inputs.cfg = cfg

	inputs.prior, err = readPriorIndex(filepath.Join(dir, "deployment.json"), reduced)
	if err != nil {
		return inputs, err
	}

	inputs.indexApp, inputs.mcpApp, err = readApps(dir)
	if err != nil {
		return inputs, err
	}

	return inputs, checkEmails(cfg)
}

func deploy(
	ctx context.Context, dir string, cfg config, st stacks, base baseline,
	repos map[string]string, reduced bool, snapshot string,
) error {
	inputs, err := loadDeployInputs(ctx, dir, cfg, st.kms, base, reduced)
	if err != nil {
		return err
	}

	cfg = inputs.cfg
	prior, indexApp, mcpApp := inputs.prior, inputs.indexApp, inputs.mcpApp
	priorPath := filepath.Join(dir, "deployment.json")
	snapshot = snapshotName(snapshot, reduced)
	names := repositoryNames(repos, reduced)

	out, err := st.cloud.output(ctx)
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

	index := indexSettings{images.Zoekt, snapshot, names, indexApp.ID, cfg.IndexKey}
	if prior.Snapshot == snapshot && prior.inputsDiffer(index) {
		return fmt.Errorf("%w: use --snapshot with a new name when you change the index inputs", errBadConfig)
	}

	settings := maps.Clone(base.Cloud)
	settings["index"] = index
	settings["http"] = httpSettings(cfg, images.MCP, mcpApp, mcpOAuth, iapOAuth)

	err = setSecrets(st.cloud, mcpApp, mcpOAuth, iapOAuth)
	if err != nil {
		return err
	}

	err = writeJSON(priorPath, settings)
	if err != nil {
		return err
	}

	err = st.cloud.apply(ctx, settings, false, deployChanges)
	if err != nil {
		return err
	}

	return indexPublished(ctx, out.IndexBucket, snapshot, len(names))
}

type indexSettings struct {
	Image        string   `json:"image"`
	Snapshot     string   `json:"snapshot"`
	Repositories []string `json:"repositories"`
	AppID        int64    `json:"github_app_id"`
	Key          string   `json:"github_kms_key_version"`
}

func (s indexSettings) inputsDiffer(other indexSettings) bool {
	return s.Image != other.Image || s.AppID != other.AppID || s.Key != other.Key ||
		!slices.Equal(s.Repositories, other.Repositories)
}

func indexPublished(ctx context.Context, bucket, snapshot string, count int) error {
	prefix := "gs://" + bucket + "/" + snapshot

	ready, err := capture(ctx, "gcloud", "storage", "cat", prefix+"/READY")
	if err != nil {
		return err
	}

	files, err := capture(ctx, "gcloud", "storage", "ls", prefix+"/")
	if err != nil {
		return err
	}

	var shards int

	for file := range strings.FieldsSeq(files) {
		if strings.HasSuffix(file, ".zoekt") {
			shards++
		}
	}

	if !strings.HasSuffix(ready, "-"+snapshot) || shards != count {
		return fmt.Errorf("%w: the Cloud Storage bucket does not contain the expected snapshot at %s", errCheckFailed, prefix)
	}

	fmt.Printf("Snapshot ready: %s (%d shards)\n", snapshot, shards)

	return nil
}
