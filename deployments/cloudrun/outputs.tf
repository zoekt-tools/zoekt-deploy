output "public_url" {
  value = local.origin
}

output "artifact_repository" {
  value = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.images.repository_id}"
}

output "index_bucket" {
  value = google_storage_bucket.data["index"].name
}

output "links_bucket" {
  value = google_storage_bucket.data["links"].name
}

output "probe_account" {
  value = try(google_service_account.iap_probe[0].email, null)
}
