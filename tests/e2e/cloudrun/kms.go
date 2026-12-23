package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const kmsRoot = "tests/e2e/cloudrun/kms"

func keyRoles() []string { return []string{"index", "mcp"} }

type kmsVersion struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

func kmsVars(dir string, cfg config, base baseline) (fields, error) {
	if base.KeyRing == "" {
		return nil, fmt.Errorf("%w: this run has no managed KMS key ring", errBadConfig)
	}

	apis, err := base.enabledAPIs()
	if err != nil {
		return nil, err
	}

	return fields{
		"project_id": cfg.Project, "ring_id": base.KeyRing, "app_dir": dir,
		"enable_api": !slices.Contains(apis, "cloudkms.googleapis.com"), "retain_keys": true,
	}, nil
}

func prepareKeys(ctx context.Context, dir string, cfg config, kms *root, base baseline) error {
	if cfg.IndexKey != "" || cfg.MCPKey != "" {
		return fmt.Errorf("%w: clear the two KMS key inputs to create signing keys for this run", errBadConfig)
	}

	_, err := os.Stat(filepath.Join(dir, "verified-kms-destroyed.json"))
	if err == nil {
		return fmt.Errorf("%w: this run's signing keys have been destroyed. Start a new run", errBadConfig)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	vars, err := kmsVars(dir, cfg, base)
	if err != nil {
		return err
	}

	for _, name := range []string{"github-app.pem", "github-index-app.pem"} {
		_, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			return err
		}
	}

	err = kms.init(ctx)
	if err != nil {
		return err
	}

	err = kms.apply(ctx, vars, false, keyImportChanges)
	if err != nil {
		return err
	}

	_, _, err = preparedVersions(ctx, cfg, kms, base)

	return err
}

func keyImportChanges(changes []change) bool {
	for _, c := range changes {
		if actions(c, "create") || actions(c, "update") {
			continue
		}

		if strings.HasPrefix(c.Address, "terraform_data.import[") && actions(c, "delete", "create") {
			continue
		}

		return false
	}

	return true
}

func preparedVersions(ctx context.Context, cfg config, kms *root, base baseline) (string, string, error) {
	_, err := os.Stat(kms.state)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("%w: run keys to create and import both signing keys", errBadConfig)
	} else if err != nil {
		return "", "", err
	}

	var names []string

	for _, role := range keyRoles() {
		versions, err := listVersions(ctx, cfg.Project, base.KeyRing, role)
		if err != nil {
			return "", "", err
		}

		if len(versions) != 1 || versions[0].State != "ENABLED" || !keyVersion.MatchString(versions[0].Name) {
			return "", "", fmt.Errorf("%w: expected one enabled KMS key version for %s", errCheckFailed, role)
		}

		names = append(names, versions[0].Name)
	}

	return names[0], names[1], nil
}

func listVersions(ctx context.Context, project, ring, role string) ([]kmsVersion, error) {
	out, err := capture(ctx, "gcloud", "kms", "keys", "versions", "list", "--project="+project,
		"--location=global", "--keyring="+ring, "--key="+role, "--format=json(name,state)", "--quiet")
	if err != nil {
		return nil, fmt.Errorf("list the KMS key versions for %s: %w", role, err)
	}

	var versions []kmsVersion

	err = json.Unmarshal([]byte(out), &versions)
	if err != nil {
		return nil, fmt.Errorf("decode the KMS key versions for %s: %w", role, err)
	}

	return versions, nil
}

func destroyKeys(ctx context.Context, dir string, cfg config, kms *root, base baseline) error {
	_, err := os.Stat(kms.state)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}

	vars, err := kmsVars(dir, cfg, base)
	if err != nil {
		return err
	}

	err = kms.init(ctx)
	if err != nil {
		return err
	}

	state, err := kms.tf(ctx, true, "state", "list")
	if err != nil {
		return err
	}

	if slices.Contains(strings.Fields(string(state)), "google_kms_key_ring.apps") {
		err := ensureKeyMaterialRemoved(ctx, dir, cfg, kms, base, vars, string(state))
		if err != nil {
			return err
		}
	}

	return kms.apply(ctx, vars, true, nil)
}

func ensureKeyMaterialRemoved(
	ctx context.Context, dir string, cfg config, kms *root, base baseline, vars fields, state string,
) error {
	receipt := filepath.Join(dir, "verified-kms-destroyed.json")

	verified, err := readJSON[string](receipt)

	switch {
	case err == nil && verified == base.KeyRing:
		return nil
	case err == nil:
		return fmt.Errorf("%w: the KMS cleanup result belongs to a different key ring", errCheckFailed)
	case !errors.Is(err, os.ErrNotExist):
		return err
	}

	err = removeKeyMaterial(ctx, cfg, kms, base, vars, state)
	if err != nil {
		return err
	}

	return writeJSON(receipt, base.KeyRing)
}

func removeKeyMaterial(ctx context.Context, cfg config, kms *root, base baseline, vars fields, state string) error {
	vars["retain_keys"] = false

	err := kms.apply(ctx, vars, false, keyRemovalChanges)
	if err != nil {
		return err
	}
	// Use the API because the provider removes the keys from state but retains their metadata.
	out, err := capture(ctx, "gcloud", "kms", "keys", "list", "--project="+cfg.Project,
		"--location=global", "--keyring="+base.KeyRing, "--format=value(name)", "--quiet")
	if err != nil {
		return err
	}

	for _, role := range keyRoles() {
		name := fmt.Sprintf("projects/%s/locations/global/keyRings/%s/cryptoKeys/%s", cfg.Project, base.KeyRing, role)

		address := fmt.Sprintf("google_kms_crypto_key.app[%q]", role)
		if !slices.Contains(strings.Fields(out), name) {
			if slices.Contains(strings.Fields(state), address) {
				return fmt.Errorf("%w: cannot find the KMS key for %s to verify destruction", errCheckFailed, role)
			}

			continue
		}

		err := retry(ctx, func(ctx context.Context) error {
			versions, err := listVersions(ctx, cfg.Project, base.KeyRing, role)
			if err != nil {
				return err
			}

			for _, version := range versions {
				if version.State != "DESTROYED" {
					return fmt.Errorf("%w: %s is %s. Expected DESTROYED", errCheckFailed, version.Name, version.State)
				}
			}

			return nil
		})
		if err != nil {
			return err
		}

		fmt.Println("Verified destruction of key material for", role)
	}

	return nil
}

func keyRemovalChanges(changes []change) bool {
	for _, c := range changes {
		if !actions(c, "delete") ||
			(!strings.HasPrefix(c.Address, "google_kms_crypto_key.app[") &&
				!strings.HasPrefix(c.Address, "terraform_data.import[")) {
			return false
		}
	}

	return true
}
