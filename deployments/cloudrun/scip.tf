resource "google_storage_bucket" "scip_staging" {
  count = var.scip == null ? 0 : 1

  name                        = "zoekt-${data.google_project.target.number}-${var.name}-scip-staging"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = var.disposable

  soft_delete_policy {
    retention_duration_seconds = var.disposable ? 0 : 604800
  }

  lifecycle_rule {
    condition {
      age            = 1
      matches_prefix = ["src/"]
    }
    action {
      type = "Delete"
    }
  }

  depends_on = [google_project_service.foundation]
}

resource "google_service_account" "scip_builder" {
  count = var.scip == null ? 0 : 1

  account_id = "${var.name}-scip-builder"

  depends_on = [google_project_service.foundation]
}

resource "google_service_account" "scip_compact" {
  count = var.scip == null ? 0 : 1

  account_id = "${var.name}-scip-compact"

  depends_on = [google_project_service.foundation]
}

resource "google_storage_bucket_iam_member" "indexer_scip_staging" {
  count = var.scip == null ? 0 : 1

  bucket = google_storage_bucket.scip_staging[0].name
  role   = "roles/storage.objectUser"
  member = google_service_account.runtime["indexer"].member
}

resource "google_service_account_iam_member" "indexer_sign_urls" {
  count = var.scip == null ? 0 : 1

  service_account_id = google_service_account.runtime["indexer"].name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = google_service_account.runtime["indexer"].member
}

resource "google_cloud_run_v2_job" "scip_build" {
  for_each = var.scip == null ? {} : var.scip.builders

  name                = "${var.name}-scip-build-${each.key}"
  location            = var.region
  deletion_protection = var.deletion_protection && !var.disposable
  launch_stage        = "GA"

  template {
    template {
      service_account       = google_service_account.scip_builder[0].email
      execution_environment = "EXECUTION_ENVIRONMENT_GEN2"
      timeout               = var.scip.builder_timeout
      max_retries           = 0

      containers {
        image = each.value

        resources {
          limits = {
            cpu    = var.scip.builder_cpu
            memory = var.scip.builder_memory
          }
        }
      }
    }
  }

  depends_on = [google_project_service.run]
}

resource "google_cloud_run_v2_job_iam_member" "indexer_run_builders" {
  for_each = var.scip == null ? {} : var.scip.builders

  location = var.region
  name     = google_cloud_run_v2_job.scip_build[each.key].name
  role     = "roles/run.developer"
  member   = google_service_account.runtime["indexer"].member
}

resource "google_cloud_run_v2_job" "scip_dispatch" {
  count = var.scip == null ? 0 : 1

  name                = "${var.name}-scip-dispatch"
  location            = var.region
  deletion_protection = var.deletion_protection && !var.disposable
  launch_stage        = "GA"

  template {
    template {
      service_account = google_service_account.runtime["indexer"].email
      timeout         = try(var.index.timeout, "600s")
      max_retries     = 0

      containers {
        image   = try(var.index.image, "")
        command = ["/usr/local/bin/zoekt-sync"]
        args    = ["scip-dispatch"]

        resources {
          limits = {
            cpu    = try(var.index.cpu, "2")
            memory = try(var.index.memory, "2Gi")
          }
        }

        dynamic "env" {
          for_each = {
            GCP_PROJECT                  = var.project_id
            GCP_REGION                   = var.region
            GITHUB_ORG                   = var.github_org
            INDEX_GITHUB_APP_ID          = tostring(try(var.index.github_app_id, 0))
            INDEX_GITHUB_KMS_KEY_VERSION = try(var.index.github_kms_key_version, "")
            REPOSITORIES                 = join(" ", sort(tolist(try(var.index.repositories, []))))
            SCIP_BUILD_JOBS_JSON         = jsonencode({ for lang, _ in var.scip.builders : lang => google_cloud_run_v2_job.scip_build[lang].name })
            SCIP_MAX_CONCURRENCY         = tostring(var.scip.max_concurrency)
            SCIP_SIGNER_EMAIL            = google_service_account.runtime["indexer"].email
            SCIP_STAGING_BUCKET          = google_storage_bucket.scip_staging[0].name
          }
          content {
            name  = env.key
            value = env.value
          }
        }
      }
    }
  }

  lifecycle {
    precondition {
      condition     = var.index != null
      error_message = "Set index before enabling SCIP indexing."
    }
  }

  depends_on = [
    google_project_service.run,
    google_kms_crypto_key_iam_member.index_signer,
    google_storage_bucket_iam_member.indexer_scip_staging,
    google_service_account_iam_member.indexer_sign_urls,
    google_cloud_run_v2_job_iam_member.indexer_run_builders,
  ]
}

resource "google_storage_bucket_iam_member" "scip_compact_staging" {
  count = var.scip == null ? 0 : 1

  bucket = google_storage_bucket.scip_staging[0].name
  role   = "roles/storage.objectViewer"
  member = google_service_account.scip_compact[0].member
}

resource "google_storage_bucket_iam_member" "scip_compact_index_list" {
  count = var.scip == null ? 0 : 1

  bucket = google_storage_bucket.data["index"].name
  role   = "roles/storage.legacyBucketReader"
  member = google_service_account.scip_compact[0].member
}

resource "google_storage_bucket_iam_member" "scip_compact_index" {
  count = var.scip == null ? 0 : 1

  bucket = google_storage_bucket.data["index"].name
  role   = "roles/storage.objectUser"
  member = google_service_account.scip_compact[0].member

  condition {
    title      = "scip-prefix-only"
    expression = "resource.name.startsWith(\"projects/_/buckets/${google_storage_bucket.data["index"].name}/objects/scip/\")"
  }
}

resource "google_cloud_run_v2_job" "scip_compact" {
  count = var.scip == null ? 0 : 1

  name                = "${var.name}-scip-compact"
  location            = var.region
  deletion_protection = var.deletion_protection && !var.disposable
  launch_stage        = "GA"

  template {
    template {
      service_account       = google_service_account.scip_compact[0].email
      execution_environment = "EXECUTION_ENVIRONMENT_GEN2"
      timeout               = var.scip.compact_timeout
      max_retries           = 0

      containers {
        image = try(var.http.image, "")
        args  = ["scip-compact", "-staging-dir", "/mnt/scip-staging", "-out-dir", "/mnt/scip-out"]

        resources {
          limits = {
            cpu    = var.scip.compact_cpu
            memory = var.scip.compact_memory
          }
        }

        volume_mounts {
          name       = "scip-staging"
          mount_path = "/mnt/scip-staging"
        }

        volume_mounts {
          name       = "scip-out"
          mount_path = "/mnt/scip-out"
        }
      }

      volumes {
        name = "scip-staging"
        gcs {
          bucket        = google_storage_bucket.scip_staging[0].name
          read_only     = true
          mount_options = ["implicit-dirs"]
        }
      }

      volumes {
        name = "scip-out"
        gcs {
          bucket        = google_storage_bucket.data["index"].name
          read_only     = false
          mount_options = ["implicit-dirs", "only-dir=scip"]
        }
      }
    }
  }

  lifecycle {
    precondition {
      condition     = var.http != null
      error_message = "Set http before enabling SCIP compaction."
    }
  }

  depends_on = [
    google_project_service.run,
    google_storage_bucket_iam_member.scip_compact_staging,
    google_storage_bucket_iam_member.scip_compact_index_list,
    google_storage_bucket_iam_member.scip_compact_index,
  ]
}

resource "google_cloud_run_v2_job_iam_member" "scheduler_scip_dispatch" {
  count = var.scip == null ? 0 : 1

  location = var.region
  name     = google_cloud_run_v2_job.scip_dispatch[0].name
  role     = "roles/run.invoker"
  member   = google_service_account.scheduler[0].member
}

resource "google_cloud_run_v2_job_iam_member" "scheduler_scip_compact" {
  count = var.scip == null ? 0 : 1

  location = var.region
  name     = google_cloud_run_v2_job.scip_compact[0].name
  role     = "roles/run.invoker"
  member   = google_service_account.scheduler[0].member
}

resource "google_cloud_scheduler_job" "scip_dispatch" {
  count = var.scip == null ? 0 : 1

  name      = "${var.name}-scip-dispatch"
  region    = var.region
  schedule  = var.scip.dispatch_schedule
  time_zone = var.scip.time_zone
  paused    = var.disposable

  http_target {
    http_method = "POST"
    uri         = "https://run.googleapis.com/v2/projects/${var.project_id}/locations/${var.region}/jobs/${google_cloud_run_v2_job.scip_dispatch[0].name}:run"

    oauth_token {
      service_account_email = google_service_account.scheduler[0].email
    }
  }

  depends_on = [
    google_project_service.scheduler,
    google_cloud_run_v2_job_iam_member.scheduler_scip_dispatch,
  ]
}

resource "google_cloud_scheduler_job" "scip_compact" {
  count = var.scip == null ? 0 : 1

  name      = "${var.name}-scip-compact"
  region    = var.region
  schedule  = var.scip.compact_schedule
  time_zone = var.scip.time_zone
  paused    = var.disposable

  http_target {
    http_method = "POST"
    uri         = "https://run.googleapis.com/v2/projects/${var.project_id}/locations/${var.region}/jobs/${google_cloud_run_v2_job.scip_compact[0].name}:run"

    oauth_token {
      service_account_email = google_service_account.scheduler[0].email
    }
  }

  depends_on = [
    google_project_service.scheduler,
    google_cloud_run_v2_job_iam_member.scheduler_scip_compact,
  ]
}
