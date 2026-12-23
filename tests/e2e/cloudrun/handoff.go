package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
)

const (
	mcpOAuthFile = "google-mcp-oauth.json"
	iapOAuthFile = "google-iap-oauth.json"
)

func oauthConsole(project string) string {
	return "https://console.cloud.google.com/auth/clients?project=" + url.QueryEscape(project)
}

func linkCallback(origin string) string { return origin + "/link/callback/oidc" }

func iapCallback(clientID string) string {
	return "https://iap.googleapis.com/v1/oauth/clientIds/" + clientID + ":handleRedirect"
}

func printOAuth(dir string, cfg config, out outputs) error {
	if out.PublicURL == "" {
		return fmt.Errorf("%w: run bootstrap to get the Cloud Run URL", errBadConfig)
	}

	fmt.Println("Open Google Auth Platform:", oauthConsole(cfg.Project))
	fmt.Println("Select Web application for both clients. Leave Authorized JavaScript origins empty.")
	fmt.Printf("If the OAuth app uses Testing, add %s and %s as test users.\n", cfg.OwnerEmail, cfg.ReaderEmail)
	fmt.Printf("\nMCP client name: %s MCP\n", cfg.Name)
	fmt.Printf("Authorized redirect URIs:\n  %s\n  %s\n", linkCallback(out.PublicURL), redirectURI)
	fmt.Println("Save the client JSON to", filepath.Join(dir, mcpOAuthFile))
	fmt.Printf("\nIAP client name: %s IAP\n", cfg.Name)

	iapPath := filepath.Join(dir, iapOAuthFile)

	iap, err := readJSON[oauthFile](iapPath)
	if err == nil && iap.Web.ClientID != "" {
		fmt.Println("Edit the client. Add this authorized redirect URI:", iapCallback(iap.Web.ClientID))
	} else {
		fmt.Println("Create the client with an empty redirect URI list.")
		fmt.Println("Save the client JSON to", iapPath)
		fmt.Println("Edit the client. Add this authorized redirect URI:")
		fmt.Println(" ", iapCallback("CLIENT_ID"))
		fmt.Println("Use the IAP client's ID in place of CLIENT_ID.")
	}

	fmt.Println("Restrict access to both files to your user.")

	return nil
}

func readOAuthClients(dir, origin string) (oauthFile, oauthFile, error) {
	mcp, err := readJSON[oauthFile](filepath.Join(dir, mcpOAuthFile))
	if err != nil {
		return mcp, oauthFile{}, err
	}

	iap, err := readJSON[oauthFile](filepath.Join(dir, iapOAuthFile))
	if err != nil {
		return mcp, iap, err
	}

	if mcp.Web.ClientID == "" || mcp.Web.ClientSecret == "" || iap.Web.ClientID == "" || iap.Web.ClientSecret == "" {
		return mcp, iap, fmt.Errorf("%w: save both web client JSON files with the client IDs and secrets", errBadConfig)
	}

	if mcp.Web.ClientID == iap.Web.ClientID {
		return mcp, iap, fmt.Errorf("%w: use two distinct Google OAuth clients", errBadConfig)
	}

	for _, uri := range []string{linkCallback(origin), redirectURI} {
		if !slices.Contains(mcp.Web.Redirects, uri) {
			return mcp, iap, fmt.Errorf("%w: add %s to the MCP OAuth client, then download its JSON again", errBadConfig, uri)
		}
	}

	return mcp, iap, nil
}

func linkAccount(dir string, cfg config, account string) (string, string, error) {
	switch account {
	case accountOwner:
		if cfg.Owner != "" {
			return cfg.OwnerEmail, cfg.Owner, nil
		}

		before, err := readJSON[githubBaseline](filepath.Join(dir, githubBaselineFile))
		if err != nil {
			return "", "", fmt.Errorf("set owner to the owner GitHub login in config.json: %w", err)
		}

		return cfg.OwnerEmail, before.Owner, nil
	case accountReader:
		return cfg.ReaderEmail, cfg.Reader, nil
	default:
		return "", "", fmt.Errorf("%w: choose owner or reader", errUsage)
	}
}

func printLink(ctx context.Context, dir string, cfg config, out outputs, account string) error {
	if out.PublicURL == "" || out.ProbeAccount == "" {
		return fmt.Errorf("%w: run deploy before you link an account", errBadConfig)
	}

	email, login, err := linkAccount(dir, cfg, account)
	if err != nil {
		return err
	}

	_, iap, err := readOAuthClients(dir, out.PublicURL)
	if err != nil {
		return err
	}

	err = retry(ctx, func(ctx context.Context) error {
		proxy, err := signIAPJWT(ctx, out, cfg.Project)
		if err != nil {
			return err
		}

		return checkIAP(ctx, out.PublicURL, proxy, "", iap.Web.ClientID)
	})
	if err != nil {
		return err
	}

	fmt.Println("Google account:", email)
	fmt.Println("GitHub account:", login)

	if account == accountReader {
		fmt.Printf("Accept any invitation to %s/%s-shared in GitHub.\n", cfg.Org, cfg.Name)
	}

	fmt.Println("Open", out.PublicURL+"/link")

	if account == accountReader {
		fmt.Println("Expect access to the shared repository only.")
	} else {
		fmt.Println("Expect access to all three test repositories.")
	}

	return nil
}

func printAppCleanup(dir string, cfg config) error {
	for _, name := range []string{"github-app.json", "github-index-app.json"} {
		path := filepath.Join(dir, name)

		settings, err := readJSON[struct{ Slug string }](path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return err
		}

		if settings.Slug != "" {
			fmt.Printf("Delete the test GitHub App %s at https://github.com/organizations/%s/settings/apps/%s\n",
				settings.Slug, cfg.Org, url.PathEscape(settings.Slug))
		}
	}

	return nil
}

func printOAuthCleanup(dir string, cfg config) error {
	for _, name := range []string{mcpOAuthFile, iapOAuthFile} {
		path := filepath.Join(dir, name)

		oauth, err := readJSON[oauthFile](path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return err
		}

		fmt.Printf("Delete the OAuth client %s at %s\n", oauth.Web.ClientID, oauthConsole(cfg.Project))
	}

	return nil
}

func printGitHubCleanup(dir string, cfg config) error {
	before, err := readJSON[githubBaseline](filepath.Join(dir, githubBaselineFile))

	switch {
	case err == nil:
		if before.Org != cfg.Org || before.Reader != cfg.Reader {
			return fmt.Errorf("%w: the GitHub cleanup targets differ from this run's saved settings", errCheckFailed)
		}

		if before.Base != "none" {
			fmt.Printf("Restore Base permissions to %s at https://github.com/organizations/%s/settings/member_privileges\n",
				before.Base, before.Org)
		}

		if !before.Member {
			fmt.Printf("Remove the membership or invitation for %s at https://github.com/orgs/%s/people\n",
				before.Reader, before.Org)
		}
	case errors.Is(err, os.ErrNotExist):
		fmt.Println("Restore any organization settings that you changed before this run.")
	default:
		return err
	}

	return nil
}

func printCleanup(dir string, cfg config) error {
	err := printAppCleanup(dir, cfg)
	if err != nil {
		return err
	}

	err = printOAuthCleanup(dir, cfg)
	if err != nil {
		return err
	}

	err = printGitHubCleanup(dir, cfg)
	if err != nil {
		return err
	}

	if cfg.IndexKey != "" || cfg.MCPKey != "" {
		fmt.Println("Review cleanup for the two signing keys supplied in config.json.")
	}

	fmt.Println("After cleanup, save the verification results you need. Then remove the run directory:", dir)

	return nil
}
