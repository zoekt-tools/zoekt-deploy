mock_provider "google" {
  mock_data "google_project" {
    defaults = { number = "123456789012" }
  }
}

mock_provider "google-beta" {}

variables {
  project_id    = "zoekt-example"
  region        = "asia-northeast1"
  github_org    = "example-org"
  existing_apis = ["serviceusage.googleapis.com", "storage.googleapis.com"]
}

run "foundation" {
  command = plan

  assert {
    condition     = output.public_url == "https://zoekt-mcp-123456789012.asia-northeast1.run.app"
    error_message = "The public URL must use the service name, project number, and region."
  }

  assert {
    condition     = length(google_cloud_run_v2_service.server) == 0 && length(google_cloud_run_v2_job.index) == 0
    error_message = "Foundation setup must not start Cloud Run compute."
  }

  assert {
    condition     = !contains(keys(google_project_service.foundation), "storage.googleapis.com") && !google_project_service.foundation["iam.googleapis.com"].disable_on_destroy
    error_message = "Keep existing APIs and leave deployment APIs enabled by default."
  }

  assert {
    condition     = alltrue([for bucket in google_storage_bucket.data : !bucket.force_destroy && bucket.soft_delete_policy[0].retention_duration_seconds > 0])
    error_message = "Retain bucket data by default."
  }
}

run "disposable_http" {
  command = plan

  variables {
    name       = "zoekt-e2e"
    disposable = true
    index = {
      image                  = "example.invalid/zoekt@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
      snapshot               = "initial"
      repositories           = ["fixture"]
      github_app_id          = 456
      github_kms_key_version = "projects/key-project/locations/global/keyRings/test/cryptoKeys/index/cryptoKeyVersions/1"
    }
    http = {
      image                  = "example.invalid/mcp@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
      google_client_id       = "mcp.apps.googleusercontent.com"
      google_web_client_id   = "mcp.apps.googleusercontent.com"
      allowed_domains        = ["example.org"]
      github_app_id          = 123
      github_kms_key_version = "projects/key-project/locations/global/keyRings/test/cryptoKeys/mcp/cryptoKeyVersions/2"
      github_client_id       = "example-app"
      iap_client_id          = "iap.apps.googleusercontent.com"
      iap_members            = ["group:developers@example.org"]
      probe_operator         = "user:operator@example.org"
    }
    iap_client_secret = "example"
    secrets = {
      github-app-secret = "example"
      google-web-secret = "example"
    }
  }

  assert {
    condition     = google_cloud_run_v2_service.server[0].iap_enabled && google_cloud_run_v2_service.server[0].scaling[0].max_instance_count == 1
    error_message = "Require IAP and keep account-link sessions on one instance."
  }

  assert {
    condition     = google_iap_settings.server[0].name == "projects/123456789012/iap_web/cloud_run-asia-northeast1/services/zoekt-e2e-mcp"
    error_message = "Use the Cloud Run resource path in IAP."
  }

  assert {
    condition     = google_cloud_run_v2_job.index[0].run_execution_token == "initial" && !google_cloud_run_v2_job.index[0].deletion_protection
    error_message = "Run the selected snapshot and permit teardown in a disposable deployment."
  }

  assert {
    condition     = length(google_service_account.iap_probe) == 1 && google_storage_bucket.data["index"].force_destroy && google_project_service.iam_credentials[0].disable_on_destroy
    error_message = "Create the explicit probe and permit disposal of test resources."
  }

  assert {
    condition     = !contains(keys(google_secret_manager_secret.runtime), "index-app-key") && !contains(keys(google_secret_manager_secret.runtime), "github-app-key")
    error_message = "Keep App private keys outside Secret Manager."
  }

  assert {
    condition = (
      google_kms_crypto_key_iam_member.index_signer[0].crypto_key_id == "projects/key-project/locations/global/keyRings/test/cryptoKeys/index" &&
      google_kms_crypto_key_iam_member.server_signer[0].crypto_key_id == "projects/key-project/locations/global/keyRings/test/cryptoKeys/mcp" &&
      google_kms_crypto_key_iam_member.index_signer[0].role == "roles/cloudkms.signer" &&
      google_kms_crypto_key_iam_member.server_signer[0].role == "roles/cloudkms.signer"
    )
    error_message = "Grant signature access on each workload's signing key."
  }

  assert {
    condition = (
      yamldecode(nonsensitive(google_secret_manager_secret_version.runtime["server-config"].secret_data)).authorization.repositories.github.app.googleKMSKeyVersion == var.http.github_kms_key_version &&
      !can(yamldecode(nonsensitive(google_secret_manager_secret_version.runtime["server-config"].secret_data)).authorization.repositories.github.app.privateKey)
    )
    error_message = "Configure the MCP server with its KMS key version."
  }

  assert {
    condition     = anytrue([for env in google_cloud_run_v2_job.index[0].template[0].template[0].containers[0].env : env.name == "INDEX_GITHUB_APP_ID" && env.value == "456"])
    error_message = "Use the index App ID in the job."
  }

  assert {
    condition     = anytrue([for env in google_cloud_run_v2_job.index[0].template[0].template[0].containers[0].env : env.name == "INDEX_GITHUB_KMS_KEY_VERSION" && env.value == var.index.github_kms_key_version])
    error_message = "Configure the index job with its KMS key version."
  }
}
