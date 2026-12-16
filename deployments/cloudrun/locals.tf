locals {
  service_name            = "${var.name}-mcp"
  origin                  = "https://${local.service_name}-${data.google_project.target.number}.${var.region}.run.app"
  kms_key_version_pattern = "^projects/[a-zA-Z0-9][a-zA-Z0-9_.:-]*/locations/[a-z0-9-]+/keyRings/[a-zA-Z0-9_-]+/cryptoKeys/[a-zA-Z0-9_-]+/cryptoKeyVersions/[1-9][0-9]*$"
  index_github_kms_key    = var.index == null ? null : split("/cryptoKeyVersions/", var.index.github_kms_key_version)[0]
  server_github_kms_key   = var.http == null ? null : split("/cryptoKeyVersions/", var.http.github_kms_key_version)[0]
  server_secrets          = var.http == null ? toset([]) : toset(["server-config", "github-app-secret", "google-web-secret"])
}
