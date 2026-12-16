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
	Role  string
	State string
}

const githubBaselineFile = "github-before.json"

func preflight(ctx context.Context, dir string, cfg config) error {
	var problems []error
	for _, name := range []string{"crane", "docker", "gcloud", "gh", "openssl", "terraform"} {
		if _, err := exec.LookPath(name); err != nil {
			problems = append(problems, fmt.Errorf("add %s to PATH", name))
		}
	}
	if len(problems) != 0 {
		return errors.Join(problems...)
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := preflightGitHub(ctx, dir, cfg); err != nil {
		problems = append(problems, err)
	}
	account, err := capture(ctx, "gcloud", "auth", "list", "--filter=status:ACTIVE", "--format=value(account)")
	if err != nil || !strings.EqualFold(account, cfg.OwnerEmail) || account == "" {
		problems = append(problems, fmt.Errorf("set the active gcloud account to %s", cfg.OwnerEmail))
	} else if _, err := apiBaseline(ctx, cfg.Project); err != nil {
		problems = append(problems, fmt.Errorf("read the enabled APIs in %s: %w", cfg.Project, err))
	}
	if cfg.ReaderEmail == "" || strings.EqualFold(cfg.ReaderEmail, cfg.OwnerEmail) {
		problems = append(problems, errors.New("set a separate Google email for the reader"))
	}
	if _, err := capture(ctx, "docker", "buildx", "version"); err != nil {
		problems = append(problems, fmt.Errorf("check the Docker Buildx plugin: %w", err))
	}
	if _, err := capture(ctx, "docker", "info", "--format={{.ServerVersion}}"); err != nil {
		problems = append(problems, fmt.Errorf("check the Docker daemon: %w", err))
	}
	for _, src := range []struct{ field, ref string }{
		{"zoekt_source", cfg.ZoektSource}, {"mcp_source", cfg.MCPSource},
	} {
		if src.field == "mcp_source" && src.ref == "" {
			fmt.Println("Set mcp_source after you build the unpublished MCP image.")
			continue
		}
		if !digestRef.MatchString(src.ref) {
			problems = append(problems, fmt.Errorf("set a digest-pinned image for %s", src.field))
			continue
		}
		if err := checkSourceImage(ctx, src.ref); err != nil {
			problems = append(problems, fmt.Errorf("check linux/amd64 access to %s image %s: %w", src.field, src.ref, err))
		}
	}
	if len(problems) != 0 {
		return errors.Join(problems...)
	}
	fmt.Println("Preflight passed for", cfg.Project, "and", cfg.Org)
	return nil
}

func preflightGitHub(ctx context.Context, dir string, cfg config) error {
	me, scopes, err := githubIdentity(ctx)
	if err != nil {
		return err
	}
	if cfg.Owner != "" && !strings.EqualFold(me, cfg.Owner) {
		return fmt.Errorf("sign in to GitHub CLI as %s", cfg.Owner)
	}
	if cfg.Reader == "" || strings.EqualFold(me, cfg.Reader) {
		return errors.New("set a separate GitHub login for the reader")
	}
	if len(scopes) != 0 && (!scopes["repo"] || !scopes["delete_repo"]) {
		return errors.New("add repo and delete_repo to the GitHub CLI token before you create test repositories")
	}
	org, err := readGitHub[orgDetails](ctx, "orgs/"+cfg.Org, false)
	if err != nil {
		return err
	}
	owner, err := readGitHub[membership](ctx, "user/memberships/orgs/"+cfg.Org, false)
	if err != nil {
		return err
	}
	if owner.State != "active" || owner.Role != "admin" || org.Base == "" {
		return fmt.Errorf("sign in to GitHub CLI as an owner of %s", cfg.Org)
	}
	reader, err := readGitHub[membership](ctx, "orgs/"+cfg.Org+"/memberships/"+cfg.Reader, true)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, githubBaselineFile)
	before, err := readJSON[githubBaseline](path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		before = githubBaseline{cfg.Org, me, cfg.Reader, org.Base, reader != nil}
		if err := writeJSON(path, before); err != nil {
			return err
		}
	case err != nil:
		return err
	case !strings.EqualFold(before.Owner, me) || before.Org != cfg.Org || before.Reader != cfg.Reader:
		return errors.New("the GitHub accounts differ from the saved settings for this run")
	}

	var problems []error
	if org.Base != "none" {
		problems = append(problems, fmt.Errorf("set Base permissions to No permission at https://github.com/organizations/%s/settings/member_privileges", cfg.Org))
	}
	if reader == nil || reader.State != "active" || reader.Role != "member" {
		problems = append(problems, fmt.Errorf("add %s as a regular member of %s and accept the invitation", cfg.Reader, cfg.Org))
	}
	return errors.Join(problems...)
}
