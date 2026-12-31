resource "google_storage_bucket" "git_history" {
  count = var.git_history == null ? 0 : 1

  name                        = "zoekt-${data.google_project.target.number}-${var.name}-git-history"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = var.disposable

  soft_delete_policy {
    retention_duration_seconds = var.disposable ? 0 : 604800
  }

  depends_on = [google_project_service.foundation]
}

resource "google_storage_bucket_iam_member" "git_history_indexer" {
  count = var.git_history == null ? 0 : 1

  bucket = google_storage_bucket.git_history[0].name
  role   = "roles/storage.objectUser"
  member = google_service_account.runtime["indexer"].member
}

resource "google_storage_bucket_iam_member" "git_history_server" {
  count = var.git_history == null || var.http == null ? 0 : 1

  bucket = google_storage_bucket.git_history[0].name
  role   = "roles/storage.objectViewer"
  member = google_service_account.runtime["server"].member
}
