package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type root struct {
	dir, state, plan, vars string
	env                    map[string]string
}

type change struct {
	Address string `json:"address"`
	Mode    string `json:"mode"`
	Change  struct {
		Actions []string `json:"actions"`
	} `json:"change"`
}

func terraformEnv(ctx context.Context) (map[string]string, error) {
	env := map[string]string{"TF_IN_AUTOMATION": "1"}

	for _, entry := range os.Environ() {
		k, v, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(k, "TF_VAR_") || strings.HasPrefix(k, "TF_CLI_ARGS") || k == "TF_WORKSPACE" {
			continue
		}

		env[k] = v
	}

	if env["GOOGLE_OAUTH_ACCESS_TOKEN"] == "" && env["GOOGLE_APPLICATION_CREDENTIALS"] == "" {
		token, err := capture(ctx, "gcloud", "auth", "print-access-token")
		if err != nil {
			return nil, err
		}

		env["GOOGLE_OAUTH_ACCESS_TOKEN"] = token
	}

	return env, nil
}

func newRoot(dir, runDir, name string, env map[string]string) *root {
	env = maps.Clone(env)
	env["TF_DATA_DIR"] = filepath.Join(runDir, ".terraform-"+name)

	return &root{
		dir:   dir,
		state: filepath.Join(runDir, name+".tfstate"),
		plan:  filepath.Join(runDir, name+".tfplan"),
		vars:  filepath.Join(runDir, name+".tfvars.json"),
		env:   env,
	}
}

func (r *root) tf(ctx context.Context, capture bool, args ...string) ([]byte, error) {
	cmd := command(ctx, "terraform", append([]string{"-chdir=" + r.dir}, args...)...)

	cmd.Env = make([]string, 0, len(r.env))
	for k, v := range r.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	if capture {
		out, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("run terraform %s: %w", args[0], err)
		}

		return out, nil
	}

	cmd.Stdout = os.Stdout

	err := cmd.Run()
	if err != nil {
		return nil, fmt.Errorf("run terraform %s: %w", args[0], err)
	}

	return nil, nil
}

func (r *root) init(ctx context.Context) error {
	_, err := r.tf(ctx, false, "init", "-input=false", "-lockfile=readonly", "-backend-config=path="+r.state)

	return err
}

func (r *root) output(ctx context.Context) (outputs, error) {
	out, err := r.tf(ctx, true, "output", "-json")
	if err != nil {
		return outputs{}, err
	}

	var wrapped map[string]struct {
		Value json.RawMessage `json:"value"`
	}

	err = json.Unmarshal(out, &wrapped)
	if err != nil {
		return outputs{}, fmt.Errorf("decode the Terraform outputs: %w", err)
	}

	values := make(map[string]json.RawMessage, len(wrapped))
	for k, v := range wrapped {
		values[k] = v.Value
	}

	raw, err := json.Marshal(values)
	if err != nil {
		return outputs{}, fmt.Errorf("encode the Terraform outputs: %w", err)
	}

	var decoded outputs

	err = json.Unmarshal(raw, &decoded)
	if err != nil {
		return outputs{}, fmt.Errorf("decode the Terraform outputs: %w", err)
	}

	return decoded, nil
}

func (r *root) plannedChanges(ctx context.Context, destroy bool) ([]change, error) {
	args := []string{"plan", "-input=false", "-no-color", "-var-file=" + r.vars, "-out=" + r.plan}
	if destroy {
		args = append(args, "-destroy")
	}

	_, err := r.tf(ctx, false, args...)
	if err != nil {
		return nil, err
	}

	data, err := r.tf(ctx, true, "show", "-json", r.plan)
	if err != nil {
		return nil, err
	}

	var plan struct {
		Changes []change `json:"resource_changes"`
	}

	err = json.Unmarshal(data, &plan)
	if err != nil {
		return nil, fmt.Errorf("decode the Terraform plan: %w", err)
	}

	var changes []change

	for _, item := range plan.Changes {
		if item.Mode != "managed" || actions(item, "no-op") {
			continue
		}

		if destroy && !actions(item, "delete") {
			return nil, fmt.Errorf("%w: the Terraform plan has a change other than deletion", errCheckFailed)
		}

		changes = append(changes, item)
	}

	return changes, nil
}

func (r *root) apply(ctx context.Context, vars fields, destroy bool, guard func([]change) bool) (err error) {
	err = writeJSON(r.vars, vars)
	if err != nil {
		return err
	}

	defer func() {
		removeErr := os.Remove(r.plan)
		if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove Terraform plan: %w", removeErr))
		}
	}()

	changes, err := r.plannedChanges(ctx, destroy)
	if err != nil {
		return err
	}

	if guard != nil && !guard(changes) {
		return fmt.Errorf("%w: the Terraform plan has changes outside the requested operation", errCheckFailed)
	}

	_, err = r.tf(ctx, false, "apply", "-input=false", "-no-color", r.plan)

	return err
}

func actions(c change, values ...string) bool { return slices.Equal(c.Change.Actions, values) }

func noReplace(changes []change) bool {
	for _, c := range changes {
		if !actions(c, "create") && !actions(c, "update") {
			return false
		}
	}

	return true
}

func scopedReaderChange(changes []change, op string) bool {
	return len(changes) == 0 ||
		len(changes) == 1 && changes[0].Address == "github_repository_collaborator.reader[0]" && actions(changes[0], op)
}

func deployChanges(changes []change) bool {
	for _, item := range changes {
		if actions(item, "create") || actions(item, "update") {
			continue
		}

		if actions(item, "create", "delete") {
			switch item.Address {
			case `google_secret_manager_secret_version.runtime["server-config"]`,
				"google_kms_crypto_key_iam_member.index_signer[0]", "google_kms_crypto_key_iam_member.server_signer[0]":
				continue
			}
		}

		if actions(item, "delete") {
			kind, key, _ := strings.Cut(item.Address, ".runtime")
			if key == `["index-app-key"]` || key == `["github-app-key"]` {
				switch kind {
				case "google_secret_manager_secret", "google_secret_manager_secret_iam_member",
					"google_secret_manager_secret_version":
					continue
				}
			}
		}

		return false
	}

	return true
}
