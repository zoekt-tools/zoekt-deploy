data "google_project" "target" {
  project_id = var.project_id
}

locals {
  foundation_apis = toset([
    "artifactregistry.googleapis.com",
    "iam.googleapis.com",
    "secretmanager.googleapis.com",
    "storage.googleapis.com",
  ])
}

resource "google_project_service" "pubsub" {
  count = contains(var.existing_apis, "pubsub.googleapis.com") ? 0 : 1

  service                    = "pubsub.googleapis.com"
  disable_on_destroy         = var.disposable
  disable_dependent_services = false
}

resource "google_project_service" "container_registry" {
  count = contains(var.existing_apis, "containerregistry.googleapis.com") ? 0 : 1

  service                    = "containerregistry.googleapis.com"
  disable_on_destroy         = var.disposable
  disable_dependent_services = false

  depends_on = [google_project_service.pubsub]
}

resource "google_project_service" "iam_credentials" {
  count = contains(var.existing_apis, "iamcredentials.googleapis.com") ? 0 : 1

  service                    = "iamcredentials.googleapis.com"
  disable_on_destroy         = var.disposable
  disable_dependent_services = false

  depends_on = [google_project_service.container_registry]
}

resource "google_project_service" "foundation" {
  for_each = setsubtract(local.foundation_apis, var.existing_apis)

  service                    = each.key
  disable_on_destroy         = var.disposable
  disable_dependent_services = false

  depends_on = [google_project_service.iam_credentials]
}

resource "google_project_service" "run" {
  count = contains(var.existing_apis, "run.googleapis.com") ? 0 : 1

  service                    = "run.googleapis.com"
  disable_on_destroy         = var.disposable
  disable_dependent_services = false

  depends_on = [google_project_service.iam_credentials, google_project_service.foundation]
}

resource "google_project_service" "iap" {
  count = var.http == null || contains(var.existing_apis, "iap.googleapis.com") ? 0 : 1

  service                    = "iap.googleapis.com"
  disable_on_destroy         = var.disposable
  disable_dependent_services = false

  depends_on = [google_project_service.run]
}

resource "google_project_service" "scheduler" {
  count = try(var.index.schedule, null) == null || contains(var.existing_apis, "cloudscheduler.googleapis.com") ? 0 : 1

  service                    = "cloudscheduler.googleapis.com"
  disable_on_destroy         = var.disposable
  disable_dependent_services = false

  depends_on = [google_project_service.run]
}

resource "google_artifact_registry_repository" "images" {
  repository_id = "${var.name}-images"
  location      = var.region
  format        = "DOCKER"

  depends_on = [google_project_service.foundation]
}

resource "google_storage_bucket" "data" {
  for_each = toset(["index", "links"])

  name                        = "zoekt-${data.google_project.target.number}-${var.name}-${each.key}"
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = var.disposable

  soft_delete_policy {
    retention_duration_seconds = var.disposable ? 0 : 604800
  }

  depends_on = [google_project_service.foundation]
}

resource "google_service_account" "runtime" {
  for_each = toset(["server", "indexer"])

  account_id = "${var.name}-${each.key}"

  depends_on = [google_project_service.foundation]
}

resource "google_storage_bucket_iam_member" "indexer" {
  bucket = google_storage_bucket.data["index"].name
  role   = "roles/storage.objectUser"
  member = google_service_account.runtime["indexer"].member
}

resource "google_storage_bucket_iam_member" "server" {
  for_each = {
    index = "roles/storage.objectViewer"
    links = "roles/storage.objectUser"
  }

  bucket = google_storage_bucket.data[each.key].name
  role   = each.value
  member = google_service_account.runtime["server"].member
}
