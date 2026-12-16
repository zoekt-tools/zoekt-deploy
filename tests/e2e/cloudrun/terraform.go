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
	return &root{dir, filepath.Join(runDir, name+".tfstate"), filepath.Join(runDir, name+".tfplan"), filepath.Join(runDir, name+".tfvars.json"), env}
}

func (r *root) tf(ctx context.Context, capture bool, args ...string) ([]byte, error) {
	cmd := command(ctx, "terraform", append([]string{"-chdir=" + r.dir}, args...)...)
	cmd.Env = make([]string, 0, len(r.env))
	for k, v := range r.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if capture {
		return cmd.Output()
	}
	cmd.Stdout = os.Stdout
	return nil, cmd.Run()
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
	var wrapped map[string]struct{ Value json.RawMessage }
	if err := json.Unmarshal(out, &wrapped); err != nil {
		return outputs{}, err
	}
	values := make(map[string]json.RawMessage, len(wrapped))
	for k, v := range wrapped {
		values[k] = v.Value
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return outputs{}, err
	}
	var decoded outputs
	err = json.Unmarshal(raw, &decoded)
	return decoded, err
}

func (r *root) apply(ctx context.Context, vars fields, destroy bool, guard func([]change) bool) (err error) {
	if err := writeJSON(r.vars, vars); err != nil {
		return err
	}
	defer func() {
		if removeErr := os.Remove(r.plan); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove Terraform plan: %w", removeErr))
		}
	}()
	args := []string{"plan", "-input=false", "-no-color", "-var-file=" + r.vars, "-out=" + r.plan}
	if destroy {
		args = append(args, "-destroy")
	}
	if _, err := r.tf(ctx, false, args...); err != nil {
		return err
	}
	data, err := r.tf(ctx, true, "show", "-json", r.plan)
	if err != nil {
		return err
	}
	var plan struct {
		Changes []change `json:"resource_changes"`
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		return err
	}
	var changes []change
	for _, c := range plan.Changes {
		if c.Mode != "managed" || actions(c, "no-op") {
			continue
		}
		if destroy && !actions(c, "delete") {
			return errors.New("Terraform produced a change other than deletion")
		}
		changes = append(changes, c)
	}
	if guard != nil && !guard(changes) {
		return errors.New("Terraform produced changes outside the requested operation")
	}
	if _, err := r.tf(ctx, false, "apply", "-input=false", "-no-color", r.plan); err != nil {
		return err
	}
	return nil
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
	return len(changes) == 0 || len(changes) == 1 && changes[0].Address == "github_repository_collaborator.reader[0]" && actions(changes[0], op)
}

func deployChanges(changes []change) bool {
	for _, c := range changes {
		if actions(c, "create") || actions(c, "update") {
			continue
		}
		if actions(c, "create", "delete") {
			switch c.Address {
			case `google_secret_manager_secret_version.runtime["server-config"]`,
				"google_kms_crypto_key_iam_member.index_signer[0]", "google_kms_crypto_key_iam_member.server_signer[0]":
				continue
			}
		}
		if actions(c, "delete") {
			kind, key, _ := strings.Cut(c.Address, ".runtime")
			if key == `["index-app-key"]` || key == `["github-app-key"]` {
				switch kind {
				case "google_secret_manager_secret", "google_secret_manager_secret_iam_member", "google_secret_manager_secret_version":
					continue
				}
			}
		}
		return false
	}
	return true
}
