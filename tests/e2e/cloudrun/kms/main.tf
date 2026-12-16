terraform {
  required_version = "= 1.17.3"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "8.12.0"
    }
  }
}

variable "project_id" {
  type = string
}

variable "ring_id" {
  type = string
}

variable "enable_api" {
  type = bool
}

variable "retain_keys" {
  type    = bool
  default = true
}

variable "app_dir" {
  type = string
}

provider "google" {
  project = var.project_id
}

resource "google_project_service" "kms" {
  count = var.enable_api ? 1 : 0

  service                    = "cloudkms.googleapis.com"
  disable_on_destroy         = true
  disable_dependent_services = false
}

resource "google_kms_key_ring" "apps" {
  name     = var.ring_id
  location = "global"

  depends_on = [google_project_service.kms]
}

resource "google_kms_crypto_key" "app" {
  for_each = var.retain_keys ? toset(["index", "mcp"]) : toset([])

  name                          = each.key
  key_ring                      = google_kms_key_ring.apps.id
  purpose                       = "ASYMMETRIC_SIGN"
  import_only                   = true
  skip_initial_version_creation = true
  destroy_scheduled_duration    = "0s"

  version_template {
    algorithm        = "RSA_SIGN_PKCS1_2048_SHA256"
    protection_level = "SOFTWARE"
  }
}

resource "google_kms_key_ring_import_job" "apps" {
  key_ring         = google_kms_key_ring.apps.id
  import_job_id    = "github-apps"
  import_method    = "RSA_OAEP_3072_SHA256_AES_256"
  protection_level = "SOFTWARE"
}

resource "terraform_data" "import" {
  for_each = google_kms_crypto_key.app

  input = each.value.id

  provisioner "local-exec" {
    command = "sh scripts/import-key.sh"
    environment = {
      KMS_PROJECT = var.project_id
      KMS_RING    = google_kms_key_ring.apps.name
      KMS_KEY     = each.key
      IMPORT_JOB  = google_kms_key_ring_import_job.apps.import_job_id
      KEY_PATH    = each.key == "mcp" ? "${var.app_dir}/github-app.pem" : "${var.app_dir}/github-index-app.pem"
    }
  }
}
