resource "google_secret_manager_secret" "runtime" {
  for_each = local.server_secrets

  secret_id = "${var.name}-${each.key}"
  replication {
    auto {}
  }

  depends_on = [google_project_service.foundation]
}

resource "google_secret_manager_secret_iam_member" "runtime" {
  for_each = local.server_secrets

  secret_id = google_secret_manager_secret.runtime[each.key].id
  role      = "roles/secretmanager.secretAccessor"
  member    = google_service_account.runtime["server"].member
}

resource "google_secret_manager_secret_version" "runtime" {
  for_each = local.server_secrets

  secret = google_secret_manager_secret.runtime[each.key].id
  secret_data = each.key == "server-config" ? yamlencode(merge({
    version = 1
    zoekt   = { address = "127.0.0.1:6070" }
    listen = {
      http = {
        address         = ":8080"
        publicURL       = local.origin
        shutdownTimeout = "9s"
      }
    }
    authentication = {
      google = {
        clientID       = var.http.google_client_id
        allowedDomains = sort(tolist(var.http.allowed_domains))
      }
    }
    authorization = {
      repositories = {
        github = {
          orgs        = [var.github_org]
          refresh     = var.disposable ? "1m" : "15m"
          maxStale    = var.disposable ? "3m" : "45m"
          identityTTL = var.disposable ? "15s" : "10m"
          app = {
            id                  = var.http.github_app_id
            googleKMSKeyVersion = var.http.github_kms_key_version
          }
          identity = {
            link = {
              oidc = {
                clientID     = var.http.google_web_client_id
                clientSecret = { file = "/secrets/google-web-secret/value" }
              }
              github = {
                clientID     = var.http.github_client_id
                clientSecret = { file = "/secrets/github-app-secret/value" }
              }
              store = { gcs = { bucket = google_storage_bucket.data["links"].name } }
            }
          }
        }
      }
    }
    }, var.scip == null ? {} : {
    scip = {
      source = {
        dir = {
          path         = "/mnt/index/scip"
          pollInterval = var.scip.poll_interval
        }
      }
      cacheBytes = var.scip.cache_bytes
    }
    }, var.git_history == null ? {} : {
    gitHistory = {
      path         = "/mnt/git-history"
      pollInterval = var.git_history.poll_interval
    }
  })) : null
  secret_data_wo         = each.key == "server-config" ? null : var.secrets[each.key]
  secret_data_wo_version = each.key == "server-config" ? null : var.secret_version

  lifecycle {
    create_before_destroy = true
  }
}
