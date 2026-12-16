resource "google_kms_crypto_key_iam_member" "index_signer" {
  count = var.index == null ? 0 : 1

  crypto_key_id = local.index_github_kms_key
  role          = "roles/cloudkms.signer"
  member        = google_service_account.runtime["indexer"].member

  lifecycle {
    create_before_destroy = true
  }
}

resource "google_kms_crypto_key_iam_member" "server_signer" {
  count = var.http == null ? 0 : 1

  crypto_key_id = local.server_github_kms_key
  role          = "roles/cloudkms.signer"
  member        = google_service_account.runtime["server"].member

  lifecycle {
    create_before_destroy = true
  }
}
