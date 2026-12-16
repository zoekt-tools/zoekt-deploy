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

var keyRoles = []string{"index", "mcp"}

type kmsVersion struct {
	Name  string
	State string
}

func kmsVars(dir string, cfg config, base baseline) (fields, error) {
	if base.KeyRing == "" {
		return nil, errors.New("this run has no managed KMS key ring")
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
		return errors.New("clear the two KMS key inputs to create signing keys for this run")
	}
	if _, err := os.Stat(filepath.Join(dir, "verified-kms-destroyed.json")); err == nil {
		return errors.New("this run's signing keys have been destroyed. Start a new run")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	vars, err := kmsVars(dir, cfg, base)
	if err != nil {
		return err
	}
	for _, name := range []string{"github-app.pem", "github-index-app.pem"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	if err := kms.init(ctx); err != nil {
		return err
	}
	if err := kms.apply(ctx, vars, false, keyImportChanges); err != nil {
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

func preparedVersions(ctx context.Context, cfg config, kms *root, base baseline) (index, mcp string, err error) {
	if _, err := os.Stat(kms.state); errors.Is(err, os.ErrNotExist) {
		return "", "", errors.New("run keys to create and import both signing keys")
	} else if err != nil {
		return "", "", err
	}
	var names []string
	for _, role := range keyRoles {
		versions, err := listVersions(ctx, cfg.Project, base.KeyRing, role)
		if err != nil {
			return "", "", err
		}
		if len(versions) != 1 || versions[0].State != "ENABLED" || !keyVersion.MatchString(versions[0].Name) {
			return "", "", fmt.Errorf("expected one enabled KMS key version for %s", role)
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
	return versions, err
}

func destroyKeys(ctx context.Context, dir string, cfg config, kms *root, base baseline) error {
	if _, err := os.Stat(kms.state); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	vars, err := kmsVars(dir, cfg, base)
	if err != nil {
		return err
	}
	if err := kms.init(ctx); err != nil {
		return err
	}
	state, err := kms.tf(ctx, true, "state", "list")
	if err != nil {
		return err
	}
	receipt := filepath.Join(dir, "verified-kms-destroyed.json")
	if slices.Contains(strings.Fields(string(state)), "google_kms_key_ring.apps") {
		verified, err := readJSON[string](receipt)
		switch {
		case err == nil && verified == base.KeyRing:
		case err == nil:
			return errors.New("the KMS cleanup result belongs to a different key ring")
		case !errors.Is(err, os.ErrNotExist):
			return err
		default:
			if err := removeKeyMaterial(ctx, cfg, kms, base, vars, string(state)); err != nil {
				return err
			}
			if err := writeJSON(receipt, base.KeyRing); err != nil {
				return err
			}
		}
	}
	return kms.apply(ctx, vars, true, nil)
}

func removeKeyMaterial(ctx context.Context, cfg config, kms *root, base baseline, vars fields, state string) error {
	vars["retain_keys"] = false
	if err := kms.apply(ctx, vars, false, keyRemovalChanges); err != nil {
		return err
	}
	// Use the API because the provider removes the keys from state but retains their metadata.
	out, err := capture(ctx, "gcloud", "kms", "keys", "list", "--project="+cfg.Project,
		"--location=global", "--keyring="+base.KeyRing, "--format=value(name)", "--quiet")
	if err != nil {
		return err
	}
	for _, role := range keyRoles {
		name := fmt.Sprintf("projects/%s/locations/global/keyRings/%s/cryptoKeys/%s", cfg.Project, base.KeyRing, role)
		address := fmt.Sprintf("google_kms_crypto_key.app[%q]", role)
		if !slices.Contains(strings.Fields(out), name) {
			if slices.Contains(strings.Fields(state), address) {
				return fmt.Errorf("cannot find the KMS key for %s to verify destruction", role)
			}
			continue
		}
		if err := retry(ctx, func(ctx context.Context) error {
			versions, err := listVersions(ctx, cfg.Project, base.KeyRing, role)
			if err != nil {
				return err
			}
			for _, version := range versions {
				if version.State != "DESTROYED" {
					return fmt.Errorf("%s is %s. Expected DESTROYED", version.Name, version.State)
				}
			}
			return nil
		}); err != nil {
			return err
		}
		fmt.Println("Verified destruction of key material for", role)
	}
	return nil
}

func keyRemovalChanges(changes []change) bool {
	for _, c := range changes {
		if !actions(c, "delete") ||
			(!strings.HasPrefix(c.Address, "google_kms_crypto_key.app[") && !strings.HasPrefix(c.Address, "terraform_data.import[")) {
			return false
		}
	}
	return true
}
