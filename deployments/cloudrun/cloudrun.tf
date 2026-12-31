resource "google_cloud_run_v2_job" "index" {
  count = var.index == null ? 0 : 1

  name                = "${var.name}-index"
  location            = var.region
  deletion_protection = var.deletion_protection && !var.disposable
  launch_stage        = "GA"

  template {
    template {
      service_account = google_service_account.runtime["indexer"].email
      timeout         = var.index.timeout
      max_retries     = 0

      containers {
        image   = var.index.image
        command = ["/usr/local/bin/zoekt-sync"]
        args    = ["index"]

        resources {
          limits = { cpu = var.index.cpu, memory = var.index.memory }
        }

        dynamic "env" {
          for_each = merge({
            GITHUB_ORG                   = var.github_org
            INDEX_BUCKET                 = google_storage_bucket.data["index"].name
            INDEX_GITHUB_APP_ID          = tostring(var.index.github_app_id)
            INDEX_GITHUB_KMS_KEY_VERSION = var.index.github_kms_key_version
            INDEXER_IMAGE                = var.index.image
            REPOSITORIES                 = join(" ", sort(tolist(var.index.repositories)))
            }, var.git_history == null ? {} : {
            GIT_HISTORY_BUCKET   = google_storage_bucket.git_history[0].name
            GIT_HISTORY_WORK_DIR = "/mnt/git-history-work"
          })
          content {
            name  = env.key
            value = env.value
          }
        }

        dynamic "volume_mounts" {
          for_each = var.git_history == null ? [] : ["git-history-work"]
          content {
            name       = volume_mounts.value
            mount_path = "/mnt/git-history-work"
          }
        }
      }

      dynamic "volumes" {
        for_each = var.git_history == null ? [] : ["git-history-work"]
        content {
          name = volumes.value
          empty_dir {
            medium     = "MEMORY"
            size_limit = "768Mi"
          }
        }
      }
    }
  }

  depends_on = [
    google_project_service.run,
    google_kms_crypto_key_iam_member.index_signer,
    google_storage_bucket_iam_member.indexer,
    google_storage_bucket_iam_member.git_history_indexer,
  ]
}

resource "google_service_account" "scheduler" {
  count = var.index == null ? 0 : 1

  account_id = "${var.name}-scheduler"

  depends_on = [google_project_service.foundation]
}

resource "google_cloud_run_v2_job_iam_member" "scheduler" {
  count = var.index == null ? 0 : 1

  location = var.region
  name     = google_cloud_run_v2_job.index[0].name
  role     = "roles/run.invoker"
  member   = google_service_account.scheduler[0].member
}

resource "google_cloud_scheduler_job" "index" {
  count = var.index == null ? 0 : 1

  name      = "${var.name}-index"
  region    = var.region
  schedule  = var.index.schedule
  time_zone = var.index.time_zone
  paused    = var.disposable

  http_target {
    http_method = "POST"
    uri         = "https://run.googleapis.com/v2/projects/${var.project_id}/locations/${var.region}/jobs/${google_cloud_run_v2_job.index[0].name}:run"

    oauth_token {
      service_account_email = google_service_account.scheduler[0].email
    }
  }

  depends_on = [
    google_project_service.scheduler,
    google_cloud_run_v2_job_iam_member.scheduler,
  ]
}

resource "google_project_service_identity" "iap" {
  provider = google-beta
  count    = var.http == null ? 0 : 1
  service  = "iap.googleapis.com"

  depends_on = [google_project_service.iap]
}

resource "google_cloud_run_v2_service" "server" {
  count = var.http == null ? 0 : 1

  name                = local.service_name
  location            = var.region
  deletion_protection = var.deletion_protection && !var.disposable
  ingress             = "INGRESS_TRAFFIC_ALL"
  iap_enabled         = true

  scaling {
    min_instance_count = var.http.min_instances
    max_instance_count = 1
  }

  template {
    service_account       = google_service_account.runtime["server"].email
    execution_environment = "EXECUTION_ENVIRONMENT_GEN2"
    timeout               = "90s"

    containers {
      name       = "mcp"
      depends_on = ["zoekt"]
      image      = var.http.image
      args       = ["serve", "-config", "/secrets/server-config/value"]

      ports {
        container_port = 8080
      }

      resources {
        limits   = { cpu = "1", memory = "512Mi" }
        cpu_idle = false
      }

      startup_probe {
        http_get {
          path = "/readyz"
          port = 8080
        }
        period_seconds    = 5
        failure_threshold = 24
      }

      liveness_probe {
        http_get {
          path = "/healthz"
          port = 8080
        }
      }

      dynamic "volume_mounts" {
        for_each = local.server_secrets
        content {
          name       = volume_mounts.key
          mount_path = "/secrets/${volume_mounts.key}"
        }
      }

      dynamic "volume_mounts" {
        for_each = var.scip == null ? [] : ["scip-index"]
        content {
          name       = volume_mounts.value
          mount_path = "/mnt/index"
        }
      }

      dynamic "volume_mounts" {
        for_each = var.git_history == null ? [] : ["git-history"]
        content {
          name       = volume_mounts.value
          mount_path = "/mnt/git-history"
        }
      }
    }

    containers {
      name    = "zoekt"
      image   = try(var.index.image, "")
      command = ["/usr/local/bin/zoekt-sync"]
      args    = ["serve"]

      resources {
        limits   = { cpu = "1", memory = var.http.zoekt_memory }
        cpu_idle = false
      }

      env {
        name  = "INDEX_BUCKET"
        value = google_storage_bucket.data["index"].name
      }

      startup_probe {
        tcp_socket {
          port = 6070
        }
        period_seconds    = 5
        failure_threshold = 24
      }
    }

    dynamic "volumes" {
      for_each = local.server_secrets
      content {
        name = volumes.key
        secret {
          secret = google_secret_manager_secret.runtime[volumes.key].secret_id
          items {
            version = google_secret_manager_secret_version.runtime[volumes.key].version
            path    = "value"
          }
        }
      }
    }

    dynamic "volumes" {
      for_each = var.scip == null ? [] : ["scip-index"]
      content {
        name = volumes.value
        gcs {
          bucket        = google_storage_bucket.data["index"].name
          read_only     = true
          mount_options = ["implicit-dirs", "metadata-cache-ttl-secs=30"]
        }
      }
    }

    dynamic "volumes" {
      for_each = var.git_history == null ? [] : ["git-history"]
      content {
        name = volumes.value
        gcs {
          bucket        = google_storage_bucket.git_history[0].name
          read_only     = true
          mount_options = ["implicit-dirs", "metadata-cache-ttl-secs=30"]
        }
      }
    }
  }

  lifecycle {
    precondition {
      condition     = var.index != null && var.iap_client_secret != null
      error_message = "Set index and supply the custom IAP client secret before deploying HTTP."
    }

    precondition {
      condition     = try(var.index.github_app_id != var.http.github_app_id, false)
      error_message = "Use separate GitHub Apps for the index job and the MCP server."
    }

    precondition {
      condition     = local.index_github_kms_key != local.server_github_kms_key
      error_message = "Use separate Cloud KMS keys for the index job and the MCP server."
    }
  }

  depends_on = [
    google_cloud_run_v2_job.index,
    google_project_service.run,
    google_project_service_identity.iap,
    google_kms_crypto_key_iam_member.server_signer,
    google_secret_manager_secret_iam_member.runtime,
    google_storage_bucket_iam_member.server,
    google_storage_bucket_iam_member.git_history_server,
  ]
}

resource "google_cloud_run_v2_service_iam_member" "iap" {
  count = var.http == null ? 0 : 1

  location = var.region
  name     = google_cloud_run_v2_service.server[0].name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_project_service_identity.iap[0].email}"
}

resource "google_iap_settings" "server" {
  count = var.http == null ? 0 : 1

  name = "projects/${data.google_project.target.number}/iap_web/cloud_run-${var.region}/services/${google_cloud_run_v2_service.server[0].name}"
  access_settings {
    oauth_settings {
      client_id     = var.http.iap_client_id
      client_secret = var.iap_client_secret
    }
  }
}

resource "google_iap_web_cloud_run_service_iam_member" "tester" {
  for_each = var.http == null ? toset([]) : var.http.iap_members

  location               = var.region
  cloud_run_service_name = google_cloud_run_v2_service.server[0].name
  role                   = "roles/iap.httpsResourceAccessor"
  member                 = each.key

  depends_on = [google_iap_settings.server]
}

locals {
  enable_iap_probe = try(var.http.probe_operator, null) != null
}

resource "google_service_account" "iap_probe" {
  count = local.enable_iap_probe ? 1 : 0

  account_id = "${var.name}-iap-probe"
}

resource "google_service_account_iam_member" "iap_probe_operator" {
  count = local.enable_iap_probe ? 1 : 0

  service_account_id = google_service_account.iap_probe[0].name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = var.http.probe_operator
}

resource "google_iap_web_cloud_run_service_iam_member" "probe" {
  count = local.enable_iap_probe ? 1 : 0

  location               = var.region
  cloud_run_service_name = google_cloud_run_v2_service.server[0].name
  role                   = "roles/iap.httpsResourceAccessor"
  member                 = google_service_account.iap_probe[0].member

  depends_on = [google_iap_settings.server]
}
