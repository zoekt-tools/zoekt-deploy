# Cloud Run

Index repositories from one GitHub organization. A Cloud Run job indexes the default branches and writes the index to Cloud Storage. A Cloud Run service reads it and serves MCP requests. Identity-Aware Proxy (IAP) controls access to the service. The MCP server uses cached GitHub permissions to limit which repositories each user can search.

## Requirements

- A Google Cloud project with billing and the Service Usage API enabled.
- A Google Cloud account that can manage Cloud Run, IAM, Cloud Storage, Secret Manager, IAP, and project APIs. It must also create an Artifact Registry repository and push images to it.
- Permission to create two OAuth clients in Google Auth Platform.
- A GitHub organization and permission to create and install two GitHub Apps.
- A project with the Cloud KMS API enabled. You need permission to import keys and change their IAM policies.
- The Go and Terraform versions in [mise.toml](../../mise.toml).
- The Google Cloud CLI, Docker with Buildx, OpenSSL, `jq`, and [crane](https://github.com/google/go-containerregistry/tree/main/cmd/crane).
- A Linux AMD64 image for [Zoekt](https://github.com/sourcegraph/zoekt#container-image) and one for the MCP server. The Zoekt image must include Git, `zoekt-git-index`, and `zoekt-webserver`. The index mount uses UID 100 and GID 101. The MCP image must support `googleKMSKeyVersion`.

## Create the storage and registry

Start at the repository root.

```sh
cd deployments/cloudrun
umask 077
cp deployment.tfvars.example deployment.auto.tfvars
gcloud auth login
gcloud auth application-default login
gcloud services list --enabled --project=YOUR_PROJECT --format='value(config.name)'
```

Set the project, region, name, and GitHub organization in `deployment.auto.tfvars`. Set `existing_apis` to the list from the command. Keep that list with the Terraform state through cleanup.

```sh
terraform init -lockfile=readonly
terraform plan -out=deployment.tfplan
terraform apply deployment.tfplan
public_url=$(terraform output -raw public_url)
registry=$(terraform output -raw artifact_repository)
```

Restrict access to Terraform state and plan files. The Google provider can store the IAP OAuth client secret in these files. Use a private backend with state locking if multiple operators share the stack.

## Prepare the images

Sign in to any private source registries. Configure Docker for Artifact Registry.

```sh
gcloud auth configure-docker "${registry%%/*}"
```

Set `ZOEKT_IMAGE` and `MCP_IMAGE` to source image references with digests. For a source build, follow [Build the MCP image](#build-the-mcp-image).

```sh
docker buildx build --platform=linux/amd64 --push \
  --build-arg ZOEKT_IMAGE="$ZOEKT_IMAGE" --tag "$registry/zoekt:release" ../../indexer
crane copy --platform=linux/amd64 "$MCP_IMAGE" "$registry/mcp:release"
crane digest --platform=linux/amd64 "$registry/zoekt:release"
crane digest --platform=linux/amd64 "$registry/mcp:release"
```

Set the image fields in `deployment.auto.tfvars` to the destination references with their digests. Use `$registry/zoekt@sha256:<digest>` for `index.image` and `$registry/mcp@sha256:<digest>` for `http.image`.

### Build the MCP image

Install [ko](https://ko.build/). Set `server_checkout` to a checkout that includes [Cloud KMS support](https://github.com/zoekt-tools/zoekt-mcp-server/pull/11).

```sh
(
  cd "$server_checkout"
  VERSION=0.0.0-local KO_DOCKER_REPO="$registry/mcp-source" ko build --bare --platform=linux/amd64 --sbom=none ./cmd/zoekt-mcp-server
)
```

Use the digest reference that ko prints for `MCP_IMAGE` in the deployment, or `mcp_source` in an E2E run.

## Enable Git history

Select indexer and MCP images that support Git history. Set `git_history = {}` in the deployment variables. If you configure `http`, the MCP container mounts the Git history bucket at `/mnt/git-history` with read-only access. The indexer App has the GitHub `contents: read` permission.

The scheduled index job checks branches and tags even when the default branch still points to the same commit. The job uploads immutable bare repositories under `repos/<githubRepoID>/<snapshotID>.git/`. It replaces `CURRENT.json` after the uploads succeed.

The MCP service can start before the index job publishes the first catalog. By default, the service checks `CURRENT.json` once a minute.

The index job keeps retired generations for at least 24 hours. It then deletes snapshots that no retained catalog references. In production buckets, GCS retains soft-deleted objects for seven days. Estimate storage from the full pack size and how often refs change.

The index job limits each published snapshot to 256 MiB. If a snapshot exceeds the limit, the job logs it and continues to index the default branch.

## Register the GitHub Apps

Set `github_org` to the GitHub organization login. Return to the repository root. Run the commands one at a time.

```sh
cd ../..
app_dir="$PWD/.local"

go run ./cmd/register-app --org "$github_org" --name "Zoekt Search" \
  --url "$public_url" --output "$app_dir/github-app.json" \
  --key-output "$app_dir/github-app.pem"

go run ./cmd/register-app --role index --org "$github_org" --name "Zoekt Index" \
  --url "$public_url" --output "$app_dir/github-index-app.json" \
  --key-output "$app_dir/github-index-app.pem"
```

Open each local URL as an organization owner. Approve the manifest. Use the installation link to select the repositories to index.

| File | Terraform inputs |
| --- | --- |
| `github-app.json` | Set `http.github_app_id` from `id`. Set `http.github_client_id` from `client_id`. |
| `github-index-app.json` | Set `index.github_app_id` from `id`. |

The MCP App checks repository access and links GitHub accounts. Each person who uses `/link` must belong to the organization that owns the private App. If you grant access per repository, set the organization base permissions to **No permission**. See [GitHub App access](https://github.blog/changelog/2025-06-24-security-updates-for-apps-and-api-access/).

The index App requests a [read-only installation token](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/authenticating-as-a-github-app-installation) for the repositories in `index.repositories`. The token expires after one hour.

## Cloud KMS signing keys

Prepare one `ASYMMETRIC_SIGN` key for each App. Choose the [`RSA_SIGN_PKCS1_*_SHA256` algorithm](https://docs.cloud.google.com/kms/docs/algorithms) that matches the size of the private key.

Convert the PEM files in `app_dir` to PKCS #8 DER.

```sh
umask 077
for app in github-app github-index-app; do
  openssl pkcs8 -topk8 -nocrypt -in "$app_dir/$app.pem" -outform DER -out "$app_dir/$app.der"
done
```

Follow the [Cloud KMS import procedure](https://docs.cloud.google.com/kms/docs/importing-a-key) for each file. Wait for both key versions to reach `ENABLED`. Remove the local PEM and DER files after the imports succeed.

Set `index.github_kms_key_version` to the index App's full key version name. Set `http.github_kms_key_version` to the MCP App's full key version name. Each name ends in `/cryptoKeyVersions/<number>`.

Terraform grants each Cloud Run service account `roles/cloudkms.signer` on its App's key. Manage the keys and the Cloud KMS API in the key project.

## Google OAuth clients

Create two **Web application** clients in Google Auth Platform. Use the Terraform `public_url` for `PUBLIC_URL`. Add the IAP redirect URI after Google gives the IAP client an ID.

| Client | Authorized redirect URI |
| --- | --- |
| MCP server | `PUBLIC_URL/link/callback/oidc` |
| IAP | `https://iap.googleapis.com/v1/oauth/clientIds/IAP_CLIENT_ID:handleRedirect` |

Download each client JSON when you create the client. Save the files in `app_dir` with the names below.

| File | Terraform inputs |
| --- | --- |
| `google-mcp-oauth.json` | Set `http.google_client_id` and `http.google_web_client_id` from `web.client_id`. |
| `google-iap-oauth.json` | Set `http.iap_client_id` from `web.client_id`. |

Set `http.allowed_domains` to the Google email domains that can sign in. Set `http.iap_members` to the users or groups that can reach the service. Use `user:` or `group:` before each email address.

If the OAuth app uses **External** and **Testing**, add the Google accounts to its test users. See the [Cloud Run IAP guide](https://docs.cloud.google.com/run/docs/securing/identity-aware-proxy-cloud-run).

## Index and deploy

Complete the `index` block in `deployment.auto.tfvars` first, leaving `http` unset. Set `index.repositories` to 1 to 500 repository names from the same organization. Cloud Scheduler runs the index job hourly (`0 * * * *` in `UTC`) by default; override `index.schedule` or `index.time_zone` as needed.

```sh
cd deployments/cloudrun

terraform plan -out=deployment.tfplan
terraform apply deployment.tfplan

gcloud run jobs execute "$(terraform output -raw index_job)" \
  --region=YOUR_REGION --project=YOUR_PROJECT --wait
```

Once the initial index job publishes `CURRENT.json`, add the `http` block to `deployment.auto.tfvars` and load the OAuth secrets from the files. Load them again if you open a new shell. Increase `secret_version` when you change a secret in `TF_VAR_secrets`.

```sh
TF_VAR_secrets=$(jq -cne \
  --slurpfile app "$app_dir/github-app.json" \
  --slurpfile oauth "$app_dir/google-mcp-oauth.json" \
  '{"github-app-secret": $app[0].client_secret, "google-web-secret": $oauth[0].web.client_secret}')
TF_VAR_iap_client_secret=$(jq -er '.web.client_secret' "$app_dir/google-iap-oauth.json")
export TF_VAR_secrets TF_VAR_iap_client_secret

terraform plan -out=deployment.tfplan
terraform apply deployment.tfplan
```

## Connect an MCP client

1. Open `PUBLIC_URL/link`. Sign in with the same Google account for IAP and the MCP server.
2. Authorize the MCP App with your GitHub account.
3. Open `PUBLIC_URL/readyz` in the same browser. Expect HTTP 200.
4. Connect your client to `PUBLIC_URL/mcp` over HTTP.
5. Call `list_repos`. Check that it returns a repository you can read.
6. Call `keyword_search` with a term from that repository.

Use a client that can send both bearer credentials.

| Header | Credential |
| --- | --- |
| `Proxy-Authorization` | An [IAP credential](https://docs.cloud.google.com/iap/docs/authentication-howto#authenticate_from_proxy-authorization_header). |
| `Authorization` | A Google access token for the MCP OAuth client. Request the `email` scope. |

See the [MCP server reference](https://github.com/zoekt-tools/zoekt-mcp-server/blob/main/docs/reference.md) for authentication and tools.

## Update the index

Cloud Scheduler triggers the Cloud Run job automatically on `index.schedule` (default `0 * * * *` UTC). The job acquires a lease at `locks/indexer.lock`, skips unchanged repositories, uploads content-addressed shards under `shards/`, atomically updates `CURRENT.json` with a generation precondition, and garbage-collects expired shards after 24 hours. The Zoekt sidecar polls `CURRENT.json` every 30 seconds and hot-reloads updated shards without restarting the service.

To trigger an immediate update after changing `index.repositories` and applying Terraform, run the job manually:

```sh
gcloud run jobs execute "$(terraform output -raw index_job)" \
  --region=YOUR_REGION --project=YOUR_PROJECT --wait
```

## Remove the stack

1. Save a copy of any index or account link data you need.
2. Set `deletion_protection` to `false`. Apply the change.
3. Empty the buckets from `terraform output -raw index_bucket` and `terraform output -raw links_bucket`.
4. Review the destroy plan before you apply it.

```sh
terraform plan -destroy -out=destroy.tfplan
terraform apply destroy.tfplan
```

Terraform removes the Cloud KMS signing grants. It leaves project APIs enabled by default.

Remove dedicated GitHub Apps and OAuth clients. [Schedule destruction](https://docs.cloud.google.com/kms/docs/destroy-restore) of dedicated key versions you no longer need. Remove local copies of the client secrets after cleanup.
