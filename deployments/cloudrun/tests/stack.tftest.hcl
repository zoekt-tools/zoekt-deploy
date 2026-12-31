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

  assert {
    condition = (
      length(google_storage_bucket.git_history) == 0 &&
      length(google_storage_bucket_iam_member.git_history_indexer) == 0 &&
      length(google_storage_bucket_iam_member.git_history_server) == 0
    )
    error_message = "Git history must be opt-in."
  }
}

run "disposable_http" {
  command = plan

  variables {
    name       = "zoekt-e2e"
    disposable = true
    index = {
      image                  = "example.invalid/zoekt@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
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
    condition     = !google_cloud_run_v2_job.index[0].deletion_protection && google_cloud_scheduler_job.index[0].paused && google_project_service.scheduler[0].disable_on_destroy
    error_message = "Permit teardown and pause Cloud Scheduler in a disposable deployment."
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
      anytrue([for env in google_cloud_run_v2_service.server[0].template[0].containers[1].env : env.name == "INDEX_BUCKET" && env.value == "zoekt-123456789012-zoekt-e2e-index"])
    )
    error_message = "Run zoekt-sync serve with direct read-only GCS polling."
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
      !google_cloud_scheduler_job.index[0].paused &&
      google_cloud_scheduler_job.index[0].http_target[0].http_method == "POST" &&
      google_cloud_scheduler_job.index[0].http_target[0].uri == "https://run.googleapis.com/v2/projects/zoekt-example/locations/asia-northeast1/jobs/zoekt-index:run" &&
      google_cloud_run_v2_job_iam_member.scheduler[0].role == "roles/run.invoker" &&
      google_cloud_run_v2_job_iam_member.scheduler[0].name == "zoekt-index"
    )
    error_message = "Schedule the index job with a dedicated least-privilege invoker."
  }
}

run "scip_enabled" {
  command = plan

  override_resource {
    target          = google_service_account.runtime["indexer"]
    override_during = plan
    values = {
      email  = "zoekt-indexer@zoekt-example.iam.gserviceaccount.com"
      member = "serviceAccount:zoekt-indexer@zoekt-example.iam.gserviceaccount.com"
      name   = "projects/zoekt-example/serviceAccounts/zoekt-indexer@zoekt-example.iam.gserviceaccount.com"
    }
  }

  override_resource {
    target          = google_service_account.runtime["server"]
    override_during = plan
    values = {
      email  = "zoekt-server@zoekt-example.iam.gserviceaccount.com"
      member = "serviceAccount:zoekt-server@zoekt-example.iam.gserviceaccount.com"
      name   = "projects/zoekt-example/serviceAccounts/zoekt-server@zoekt-example.iam.gserviceaccount.com"
    }
  }

  override_resource {
    target          = google_service_account.scheduler[0]
    override_during = plan
    values = {
      email  = "zoekt-scheduler@zoekt-example.iam.gserviceaccount.com"
      member = "serviceAccount:zoekt-scheduler@zoekt-example.iam.gserviceaccount.com"
      name   = "projects/zoekt-example/serviceAccounts/zoekt-scheduler@zoekt-example.iam.gserviceaccount.com"
    }
  }

  override_resource {
    target          = google_service_account.scip_builder[0]
    override_during = plan
    values = {
      email  = "zoekt-scip-builder@zoekt-example.iam.gserviceaccount.com"
      member = "serviceAccount:zoekt-scip-builder@zoekt-example.iam.gserviceaccount.com"
      name   = "projects/zoekt-example/serviceAccounts/zoekt-scip-builder@zoekt-example.iam.gserviceaccount.com"
    }
  }

  override_resource {
    target          = google_service_account.scip_compact[0]
    override_during = plan
    values = {
      email  = "zoekt-scip-compact@zoekt-example.iam.gserviceaccount.com"
      member = "serviceAccount:zoekt-scip-compact@zoekt-example.iam.gserviceaccount.com"
      name   = "projects/zoekt-example/serviceAccounts/zoekt-scip-compact@zoekt-example.iam.gserviceaccount.com"
    }
  }

  variables {
    index = {
      image                  = "example.invalid/zoekt@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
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
    }
    git_history = {}
    scip = {
      builders = {
        go         = "example.invalid/scip-builder-go@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
        typescript = "example.invalid/scip-builder-ts@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
        python     = "example.invalid/scip-builder-python@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
        rust       = "example.invalid/scip-builder-rust@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
        java       = "example.invalid/scip-builder-java@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
      }
    }
    iap_client_secret = "example"
    secrets = {
      github-app-secret = "example"
      google-web-secret = "example"
    }
  }

  assert {
    condition = (
      google_storage_bucket.scip_staging[0].name == "zoekt-123456789012-zoekt-scip-staging" &&
      google_storage_bucket.scip_staging[0].uniform_bucket_level_access &&
      google_storage_bucket.scip_staging[0].public_access_prevention == "enforced" &&
      !google_storage_bucket.scip_staging[0].force_destroy &&
      google_storage_bucket.scip_staging[0].soft_delete_policy[0].retention_duration_seconds == 604800 &&
      anytrue([for r in google_storage_bucket.scip_staging[0].lifecycle_rule :
        one(r.action).type == "Delete" && one(r.condition).age == 1 && one(r.condition).matches_prefix == tolist(["src/"])
      ])
    )
    error_message = "Create a hardened scip-staging bucket with 1-day lifecycle cleanup on src/."
  }

  assert {
    condition = (
      google_service_account.scip_builder[0].account_id == "zoekt-scip-builder" &&
      alltrue([for lang in ["go", "typescript", "python", "rust", "java"] :
        google_cloud_run_v2_job.scip_build[lang].template[0].template[0].service_account == google_service_account.scip_builder[0].email &&
        google_cloud_run_v2_job.scip_build[lang].template[0].template[0].execution_environment == "EXECUTION_ENVIRONMENT_GEN2" &&
        google_cloud_run_v2_job.scip_build[lang].template[0].template[0].max_retries == 0
      ]) &&
      google_kms_crypto_key_iam_member.index_signer[0].member != google_service_account.scip_builder[0].member &&
      google_kms_crypto_key_iam_member.server_signer[0].member != google_service_account.scip_builder[0].member &&
      google_storage_bucket_iam_member.indexer.member != google_service_account.scip_builder[0].member &&
      alltrue([for m in google_storage_bucket_iam_member.server : m.member != google_service_account.scip_builder[0].member]) &&
      google_storage_bucket_iam_member.indexer_scip_staging[0].member != google_service_account.scip_builder[0].member &&
      google_storage_bucket_iam_member.scip_compact_staging[0].member != google_service_account.scip_builder[0].member &&
      google_storage_bucket_iam_member.scip_compact_index_list[0].member != google_service_account.scip_builder[0].member &&
      google_storage_bucket_iam_member.scip_compact_index[0].member != google_service_account.scip_builder[0].member &&
      alltrue([for m in google_secret_manager_secret_iam_member.runtime : m.member != google_service_account.scip_builder[0].member])
    )
    error_message = "Isolate scip-builder on Gen2 with zero retries and zero KMS, GCS, or Secret Manager IAM."
  }

  assert {
    condition = (
      google_storage_bucket_iam_member.scip_compact_staging[0].role == "roles/storage.objectViewer" &&
      google_storage_bucket_iam_member.scip_compact_index_list[0].role == "roles/storage.legacyBucketReader" &&
      google_storage_bucket_iam_member.scip_compact_index[0].role == "roles/storage.objectUser" &&
      google_storage_bucket_iam_member.scip_compact_index[0].condition[0].expression == "resource.name.startsWith(\"projects/_/buckets/zoekt-123456789012-zoekt-index/objects/scip/\")"
    )
    error_message = "Restrict scip-compact to read-only staging, bucket list for GCS FUSE mount, and scip/ prefix writes on the index bucket."
  }

  assert {
    condition = (
      google_storage_bucket_iam_member.indexer_scip_staging[0].role == "roles/storage.objectUser" &&
      google_service_account_iam_member.indexer_sign_urls[0].role == "roles/iam.serviceAccountTokenCreator" &&
      alltrue([for lang in ["go", "typescript", "python", "rust", "java"] :
        google_cloud_run_v2_job_iam_member.indexer_run_builders[lang].role == "roles/run.developer"
      ])
    )
    error_message = "Grant indexer staging write, self signBlob, and builder job runWithOverrides IAM."
  }

  assert {
    condition = (
      google_cloud_run_v2_job.scip_dispatch[0].template[0].template[0].containers[0].command == tolist(["/usr/local/bin/zoekt-sync"]) &&
      google_cloud_run_v2_job.scip_dispatch[0].template[0].template[0].containers[0].args == tolist(["scip-dispatch"]) &&
      anytrue([for e in google_cloud_run_v2_job.scip_dispatch[0].template[0].template[0].containers[0].env :
        e.name == "SCIP_BUILD_JOBS_JSON" &&
        jsondecode(e.value).go == "zoekt-scip-build-go" &&
        jsondecode(e.value).typescript == "zoekt-scip-build-typescript" &&
        jsondecode(e.value).python == "zoekt-scip-build-python" &&
        jsondecode(e.value).rust == "zoekt-scip-build-rust" &&
        jsondecode(e.value).java == "zoekt-scip-build-java"
      ]) &&
      anytrue([for e in google_cloud_run_v2_job.scip_dispatch[0].template[0].template[0].containers[0].env :
        e.name == "SCIP_STAGING_BUCKET" && e.value == "zoekt-123456789012-zoekt-scip-staging"
      ]) &&
      anytrue([for e in google_cloud_run_v2_job.scip_dispatch[0].template[0].template[0].containers[0].env :
        e.name == "SCIP_MAX_CONCURRENCY" && e.value == "5"
      ])
    )
    error_message = "Configure scip-dispatch to run zoekt-sync scip-dispatch with staging bucket and builder map."
  }

  assert {
    condition = (
      google_cloud_run_v2_job.scip_compact[0].template[0].template[0].execution_environment == "EXECUTION_ENVIRONMENT_GEN2" &&
      google_cloud_run_v2_job.scip_compact[0].template[0].template[0].containers[0].args == tolist(["scip-compact", "-staging-dir", "/mnt/scip-staging", "-out-dir", "/mnt/scip-out"]) &&
      anytrue([for v in google_cloud_run_v2_job.scip_compact[0].template[0].template[0].volumes :
        v.name == "scip-staging" && v.gcs[0].read_only && v.gcs[0].mount_options == tolist(["implicit-dirs"])
      ]) &&
      anytrue([for v in google_cloud_run_v2_job.scip_compact[0].template[0].template[0].volumes :
        v.name == "scip-out" && !v.gcs[0].read_only && v.gcs[0].mount_options == tolist(["implicit-dirs", "only-dir=scip"])
      ])
    )
    error_message = "Configure scip-compact with read-only staging and scip-only index bucket mounts."
  }

  assert {
    condition = (
      anytrue([for v in google_cloud_run_v2_service.server[0].template[0].volumes :
        v.name == "scip-index" &&
        v.gcs[0].bucket == "zoekt-123456789012-zoekt-index" &&
        v.gcs[0].read_only &&
        v.gcs[0].mount_options == tolist(["implicit-dirs", "metadata-cache-ttl-secs=30"])
      ]) &&
      anytrue([for m in google_cloud_run_v2_service.server[0].template[0].containers[0].volume_mounts :
        m.name == "scip-index" && m.mount_path == "/mnt/index"
      ]) &&
      length(google_cloud_run_v2_service.server[0].template[0].containers[1].volume_mounts) == 0
    )
    error_message = "Mount the index bucket read-only at /mnt/index with metadata cache TTL on the mcp container only."
  }

  assert {
    condition = (
      yamldecode(nonsensitive(google_secret_manager_secret_version.runtime["server-config"].secret_data)).scip.source.dir.path == "/mnt/index/scip" &&
      yamldecode(nonsensitive(google_secret_manager_secret_version.runtime["server-config"].secret_data)).scip.source.dir.pollInterval == "1m" &&
      yamldecode(nonsensitive(google_secret_manager_secret_version.runtime["server-config"].secret_data)).scip.cacheBytes == 33554432
    )
    error_message = "Inject the scip configuration block into server-config YAML when scip is enabled."
  }

  assert {
    condition = (
      google_cloud_scheduler_job.scip_dispatch[0].schedule == "*/30 * * * *" &&
      google_cloud_scheduler_job.scip_dispatch[0].http_target[0].uri == "https://run.googleapis.com/v2/projects/zoekt-example/locations/asia-northeast1/jobs/zoekt-scip-dispatch:run" &&
      google_cloud_scheduler_job.scip_compact[0].schedule == "*/10 * * * *" &&
      google_cloud_scheduler_job.scip_compact[0].http_target[0].uri == "https://run.googleapis.com/v2/projects/zoekt-example/locations/asia-northeast1/jobs/zoekt-scip-compact:run" &&
      google_cloud_run_v2_job_iam_member.scheduler_scip_dispatch[0].role == "roles/run.invoker" &&
      google_cloud_run_v2_job_iam_member.scheduler_scip_compact[0].role == "roles/run.invoker" &&
      output.scip_staging_bucket == "zoekt-123456789012-zoekt-scip-staging" &&
      output.scip_dispatch_job == "zoekt-scip-dispatch" &&
      output.scip_compact_job == "zoekt-scip-compact"
    )
    error_message = "Schedule scip-dispatch and scip-compact with least-privilege invoker bindings and expose outputs."
  }

  assert {
    condition = (
      google_storage_bucket.git_history[0].name == "zoekt-123456789012-zoekt-git-history" &&
      google_storage_bucket.git_history[0].uniform_bucket_level_access &&
      google_storage_bucket.git_history[0].public_access_prevention == "enforced" &&
      google_storage_bucket_iam_member.git_history_indexer[0].role == "roles/storage.objectUser" &&
      google_storage_bucket_iam_member.git_history_indexer[0].member == google_service_account.runtime["indexer"].member &&
      google_storage_bucket_iam_member.git_history_server[0].role == "roles/storage.objectViewer" &&
      google_storage_bucket_iam_member.git_history_server[0].member == google_service_account.runtime["server"].member
    )
    error_message = "Use a separate private Git history bucket with writer IAM only for indexer."
  }

  assert {
    condition = (
      anytrue([for v in google_cloud_run_v2_service.server[0].template[0].volumes :
        v.name == "git-history" && v.gcs[0].bucket == google_storage_bucket.git_history[0].name &&
        v.gcs[0].read_only && contains(v.gcs[0].mount_options, "metadata-cache-ttl-secs=30")
      ]) &&
      anytrue([for m in google_cloud_run_v2_service.server[0].template[0].containers[0].volume_mounts :
        m.name == "git-history" && m.mount_path == "/mnt/git-history"
      ]) &&
      yamldecode(nonsensitive(google_secret_manager_secret_version.runtime["server-config"].secret_data)).gitHistory == {
        path = "/mnt/git-history", pollInterval = "1m"
      }
    )
    error_message = "Mount Git history read-only on the MCP container and set its YAML configuration."
  }

  assert {
    condition = (
      anytrue([for e in google_cloud_run_v2_job.index[0].template[0].template[0].containers[0].env :
        e.name == "GIT_HISTORY_BUCKET" && e.value == google_storage_bucket.git_history[0].name
      ]) &&
      anytrue([for v in google_cloud_run_v2_job.index[0].template[0].template[0].volumes :
        v.name == "git-history-work" && v.empty_dir[0].size_limit == "768Mi"
      ])
    )
    error_message = "Publish history from the index job with bounded scratch space."
  }
}
