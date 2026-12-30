# Test Cloud Run end to end

Test IAP, account linking, and GitHub access with three private repositories. Use the [Cloud Run guide](../../../deployments/cloudrun/README.md) for a persistent deployment.

## Prepare the run

- Use a dedicated Google Cloud test project with billing and the Service Usage API enabled. Cloud KMS retains key metadata after each run. Each run uses a new key ring.
- Use a GitHub test organization with a login that ends in `-test`. Use separate Google and GitHub accounts for the owner and the reader.
- Install the Go and Terraform versions in [mise.toml](../../../mise.toml). Install `gcloud`, `gh`, Docker with Buildx, OpenSSL, and [crane](https://github.com/google/go-containerregistry/tree/main/cmd/crane).
- Sign in with `gcloud auth login` and `gh auth login` as the owner. For a GitHub CLI OAuth token, use `gh auth refresh --scopes repo,delete_repo`.

Run these commands from the repository root. Keep the value of `run_dir` through cleanup.

```sh
umask 077
mkdir -p .local
run_dir=$(mktemp -d .local/cloud-run-e2e.XXXXXX)
cp tests/e2e/cloudrun/config.example.json "$run_dir/config.json"

e2e() {
  go run ./tests/e2e/cloudrun "$run_dir" "$@"
}
```

Fill in `config.json`. Use a new resource name for each run. Set digest references for Linux AMD64 images. Sign in to any private source registries. Leave `mcp_source` empty if you plan to build the MCP image.

```sh
e2e preflight
```

`preflight` saves the organization settings. Follow its instructions to set **Base permissions** to **No permission** and add the reader as a regular member. The reader must accept the invitation. Repeat `e2e preflight` after changes.

## Create the fixtures

```sh
e2e bootstrap
```

Use the printed values for `public_url` and `registry` in the steps below. The command creates three repositories with the suffixes `-shared`, `-private`, and `-removed`.

```sh
gcloud auth configure-docker "${registry%%/*}"
```

For an unpublished MCP image, follow [Build the MCP image](../../../deployments/cloudrun/README.md#build-the-mcp-image). Set `mcp_source` to the digest reference that ko prints.

## Set up the GitHub Apps

Set `github_org` and `run_name` to the organization and name from `config.json`. Run one command at a time. Open the local URL that each command prints. Approve the manifest, then follow the installation link on the result page.

```sh
go run ./cmd/register-app --org "$github_org" --name "$run_name Search" \
  --url "$public_url" --output "$run_dir/github-app.json" \
  --key-output "$run_dir/github-app.pem" \
  --repository "$run_name-shared" --repository "$run_name-private" --repository "$run_name-removed"

go run ./cmd/register-app --role index --org "$github_org" --name "$run_name Index" \
  --url "$public_url" --output "$run_dir/github-index-app.json" \
  --key-output "$run_dir/github-index-app.pem" \
  --repository "$run_name-shared" --repository "$run_name-private" --repository "$run_name-removed"
```

Select only the three test repositories for each App. If the browser closes after registration, run the same command to get the installation link again.

```sh
e2e keys
```

Terraform imports both App keys into Cloud KMS. If the import reports a missing cryptography library, check the [Google Cloud CLI import requirements](https://docs.cloud.google.com/kms/docs/importing-a-key). Then repeat `e2e keys`.

## Create the Google OAuth clients

```sh
e2e oauth
```

Use the printed client names, redirect URIs, and JSON paths. After you save the IAP client JSON, run `e2e oauth` again to get its complete redirect URI.

## Deploy and check access

```sh
e2e deploy
```

The command creates the index job, executes it, checks `CURRENT.json` in Cloud Storage, and deploys the MCP service. If the index job fails, check its Cloud Run logs, fix the error, and re-run `e2e deploy`.

1. Run `e2e login owner` and follow the Google sign-in instructions. Run `e2e verify unlinked`. Expect an account-linking prompt.
2. Run `e2e link owner`. Open the printed URL with the listed Google and GitHub accounts. Run `e2e verify owner`. Expect three repositories.
3. Run `e2e grant` and `e2e link reader`. Follow the instructions for the reader's accounts.
4. Run `e2e login reader` and `e2e verify reader`. Expect only the shared repository.
5. Run `e2e revoke`, `e2e reindex`, and `e2e verify reduced`. Expect the reader to lose access and the owner to see two repositories.

`link` waits for IAP before it prints the browser instructions. If a Google token expires, repeat `e2e login` for that account. Each successful check writes a `verified-*.json` file.

## Remove the test

Use the same run directory, even if setup failed. In a new shell, set `run_dir` to that directory and define `e2e` again.

```sh
e2e destroy
```

The command removes the Terraform resources, verifies that Cloud KMS destroyed the imported key material, and checks the enabled APIs against the initial list. [Cloud KMS retains the key names and version numbers](https://docs.cloud.google.com/kms/docs/destroy-restore).

Follow the printed links to remove the GitHub Apps and OAuth clients. Restore the GitHub organization settings shown by the command. Keep the run directory until these steps are complete.

If removal stops, fix the reported error and repeat `e2e destroy`. Save the verification files you need, then remove the run directory.
