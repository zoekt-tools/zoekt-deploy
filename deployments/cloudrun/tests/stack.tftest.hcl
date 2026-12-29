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
    condition     = length(google_cloud_run_v2_service.server) == 0 && length(google_cloud_run_v2_job.index) == 0 && length(google_cloud_scheduler_job.index) == 0
    error_message = "Foundation setup must not start Cloud Run compute or scheduling."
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
      schedule               = null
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
    condition     = !google_cloud_run_v2_job.index[0].deletion_protection && length(google_cloud_scheduler_job.index) == 0 && length(google_project_service.scheduler) == 0
    error_message = "Permit teardown and omit Cloud Scheduler when schedule is null."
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
    condition = (
      google_cloud_run_v2_job.index[0].template[0].template[0].containers[0].command == tolist(["/usr/local/bin/zoekt-sync"]) &&
      google_cloud_run_v2_job.index[0].template[0].template[0].containers[0].args == tolist(["index"]) &&
      length(google_cloud_run_v2_job.index[0].template[0].template[0].volumes) == 0 &&
      anytrue([for env in google_cloud_run_v2_job.index[0].template[0].template[0].containers[0].env : env.name == "INDEX_GITHUB_APP_ID" && env.value == "456"]) &&
      anytrue([for env in google_cloud_run_v2_job.index[0].template[0].template[0].containers[0].env : env.name == "INDEX_GITHUB_KMS_KEY_VERSION" && env.value == var.index.github_kms_key_version]) &&
      anytrue([for env in google_cloud_run_v2_job.index[0].template[0].template[0].containers[0].env : env.name == "INDEX_BUCKET" && env.value == "zoekt-123456789012-zoekt-e2e-index"])
    )
    error_message = "Run zoekt-sync index with direct GCS access and KMS signing."
  }

  assert {
    condition = (
      google_cloud_run_v2_service.server[0].template[0].containers[1].command == tolist(["/usr/local/bin/zoekt-sync"]) &&
      google_cloud_run_v2_service.server[0].template[0].containers[1].args == tolist(["serve"]) &&
      !anytrue([for v in google_cloud_run_v2_service.server[0].template[0].volumes : v.name == "index"]) &&
      anytrue([for env in google_cloud_run_v2_service.server[0].template[0].containers[1].env : env.name == "INDEX_BUCKET" && env.value == "zoekt-123456789012-zoekt-e2e-index"]) &&
      anytrue([for env in google_cloud_run_v2_service.server[0].template[0].containers[1].env : env.name == "ZOEKT_LISTEN" && env.value == "127.0.0.1:6070"])
    )
    error_message = "Run zoekt-sync serve on loopback with direct read-only GCS polling."
  }
}

run "scheduled_production" {
  command = plan

  variables {
    index = {
      image                  = "example.invalid/zoekt@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
      repositories           = ["fixture"]
      github_app_id          = 456
      github_kms_key_version = "projects/key-project/locations/global/keyRings/test/cryptoKeys/index/cryptoKeyVersions/1"
      schedule               = "0 * * * *"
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
    }
    iap_client_secret = "example"
    secrets = {
      github-app-secret = "example"
      google-web-secret = "example"
    }
  }

  assert {
    condition     = google_cloud_run_v2_job.index[0].deletion_protection && google_cloud_run_v2_service.server[0].deletion_protection
    error_message = "Keep deletion protection enabled by default."
  }

  assert {
    condition = (
      google_project_service.scheduler[0].service == "cloudscheduler.googleapis.com" &&
      !google_project_service.scheduler[0].disable_on_destroy &&
      google_cloud_scheduler_job.index[0].schedule == "0 * * * *" &&
      google_cloud_scheduler_job.index[0].time_zone == "UTC" &&
      google_cloud_scheduler_job.index[0].http_target[0].http_method == "POST" &&
      google_cloud_scheduler_job.index[0].http_target[0].uri == "https://run.googleapis.com/v2/projects/zoekt-example/locations/asia-northeast1/jobs/zoekt-index:run" &&
      google_cloud_run_v2_job_iam_member.scheduler[0].role == "roles/run.invoker" &&
      google_cloud_run_v2_job_iam_member.scheduler[0].name == "zoekt-index"
    )
    error_message = "Schedule the index job with a dedicated least-privilege invoker."
  }
}
