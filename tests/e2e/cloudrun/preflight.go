package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type githubBaseline struct {
	Org    string `json:"org"`
	Owner  string `json:"owner"`
	Reader string `json:"reader"`
	Base   string `json:"base"`
	Member bool   `json:"member"`
}

type membership struct {
	Role  string `json:"role"`
	State string `json:"state"`
}

const (
	githubBaselineFile = "github-before.json"
	preflightTimeout   = 2 * time.Minute
)

func missingTools() []error {
	var problems []error

	for _, name := range []string{"crane", "docker", "gcloud", "gh", "openssl", "terraform"} {
		_, err := exec.LookPath(name)
		if err != nil {
			problems = append(problems, fmt.Errorf("%w: add %s to PATH", errBadConfig, name))
		}
	}

	return problems
}

func preflightGCloud(ctx context.Context, cfg config) []error {
	var problems []error

	account, err := capture(ctx, "gcloud", "auth", "list", "--filter=status:ACTIVE", "--format=value(account)")
	if err != nil || !strings.EqualFold(account, cfg.OwnerEmail) || account == "" {
		problems = append(problems,
			fmt.Errorf("%w: set the active gcloud account to %s", errBadConfig, cfg.OwnerEmail))
	} else {
		_, err = apiBaseline(ctx, cfg.Project)
		if err != nil {
			problems = append(problems, fmt.Errorf("read the enabled APIs in %s: %w", cfg.Project, err))
		}
	}

	if cfg.ReaderEmail == "" || strings.EqualFold(cfg.ReaderEmail, cfg.OwnerEmail) {
		problems = append(problems, fmt.Errorf("%w: set a separate Google email for the reader", errBadConfig))
	}

	return problems
}

func preflightDocker(ctx context.Context) []error {
	var problems []error

	_, err := capture(ctx, "docker", "buildx", "version")
	if err != nil {
		problems = append(problems, fmt.Errorf("check the Docker Buildx plugin: %w", err))
	}

	_, err = capture(ctx, "docker", "info", "--format={{.ServerVersion}}")
	if err != nil {
		problems = append(problems, fmt.Errorf("check the Docker daemon: %w", err))
	}

	return problems
}

func preflightImages(ctx context.Context, cfg config) []error {
	var problems []error

	for _, src := range []struct{ field, ref string }{
		{"zoekt_source", cfg.ZoektSource}, {"mcp_source", cfg.MCPSource},
	} {
		if src.field == "mcp_source" && src.ref == "" {
			fmt.Println("Set mcp_source after you build the unpublished MCP image.")

			continue
		}

		if !digestRef.MatchString(src.ref) {
			problems = append(problems, fmt.Errorf("%w: set a digest-pinned image for %s", errBadConfig, src.field))

			continue
		}

		err := checkSourceImage(ctx, src.ref)
		if err != nil {
			problems = append(problems, fmt.Errorf("check linux/amd64 access to %s image %s: %w", src.field, src.ref, err))
		}
	}

	return problems
}

func preflight(ctx context.Context, dir string, cfg config) error {
	problems := missingTools()
	if len(problems) != 0 {
		return errors.Join(problems...)
	}

	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()

	err := preflightGitHub(ctx, dir, cfg)
	if err != nil {
		problems = append(problems, err)
	}

	problems = append(problems, preflightGCloud(ctx, cfg)...)
	problems = append(problems, preflightDocker(ctx)...)
	problems = append(problems, preflightImages(ctx, cfg)...)

	if len(problems) != 0 {
		return errors.Join(problems...)
	}

	fmt.Println("Preflight passed for", cfg.Project, "and", cfg.Org)

	return nil
}

func checkGitHubAccount(login string, scopes map[string]bool, cfg config) error {
	if cfg.Owner != "" && !strings.EqualFold(login, cfg.Owner) {
		return fmt.Errorf("%w: sign in to GitHub CLI as %s", errBadConfig, cfg.Owner)
	}

	if cfg.Reader == "" || strings.EqualFold(login, cfg.Reader) {
		return fmt.Errorf("%w: set a separate GitHub login for the reader", errBadConfig)
	}

	if len(scopes) != 0 && (!scopes["repo"] || !scopes["delete_repo"]) {
		return fmt.Errorf("%w: add repo and delete_repo to the GitHub CLI token before you create test repositories",
			errBadConfig)
	}

	return nil
}

func saveGitHubBaseline(dir, login string, cfg config, org orgDetails, readerFound bool) error {
	path := filepath.Join(dir, githubBaselineFile)

	before, err := readJSON[githubBaseline](path)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return writeJSON(path, githubBaseline{cfg.Org, login, cfg.Reader, org.Base, readerFound})
	case err != nil:
		return err
	case !strings.EqualFold(before.Owner, login) || before.Org != cfg.Org || before.Reader != cfg.Reader:
		return fmt.Errorf("%w: the GitHub accounts differ from the saved settings for this run", errCheckFailed)
	}

	return nil
}

func preflightGitHub(ctx context.Context, dir string, cfg config) error {
	login, scopes, err := githubIdentity(ctx)
	if err != nil {
		return err
	}

	err = checkGitHubAccount(login, scopes, cfg)
	if err != nil {
		return err
	}

	org, err := readGitHub[orgDetails](ctx, "orgs/"+cfg.Org)
	if err != nil {
		return err
	}

	owner, err := readGitHub[membership](ctx, "user/memberships/orgs/"+cfg.Org)
	if err != nil {
		return err
	}

	if owner.State != "active" || owner.Role != "admin" || org.Base == "" {
		return fmt.Errorf("%w: sign in to GitHub CLI as an owner of %s", errBadConfig, cfg.Org)
	}

	reader, readerFound, err := lookupGitHub[membership](ctx, "orgs/"+cfg.Org+"/memberships/"+cfg.Reader)
	if err != nil {
		return err
	}

	err = saveGitHubBaseline(dir, login, cfg, org, readerFound)
	if err != nil {
		return err
	}

	var problems []error
	if org.Base != "none" {
		problems = append(problems, fmt.Errorf(
			"%w: set Base permissions to No permission at https://github.com/organizations/%s/settings/member_privileges",
			errBadConfig, cfg.Org))
	}

	if !readerFound || reader.State != "active" || reader.Role != "member" {
		problems = append(problems,
			fmt.Errorf("%w: add %s as a regular member of %s and accept the invitation", errBadConfig, cfg.Reader, cfg.Org))
	}

	return errors.Join(problems...)
}
