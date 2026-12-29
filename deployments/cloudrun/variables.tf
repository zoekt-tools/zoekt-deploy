variable "project_id" {
  type        = string
  description = "Google Cloud project ID."
}

variable "region" {
  type        = string
  description = "Google Cloud region for the service, job, registry, and buckets."
}

variable "name" {
  type        = string
  default     = "zoekt"
  description = "Prefix for the resources in this deployment."

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{1,14}[a-z0-9]$", var.name))
    error_message = "Use 3 to 16 lowercase letters, digits, or hyphens. Start with a letter and end with a letter or digit."
  }
}

variable "github_org" {
  type        = string
  description = "GitHub organization that owns the repositories."

  validation {
    condition     = can(regex("^[a-zA-Z0-9]([a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?$", var.github_org))
    error_message = "Enter a GitHub organization login."
  }
}

variable "disposable" {
  type        = bool
  default     = false
  description = "Permit bucket content deletion and disable APIs added by this stack during destroy. Use only for an isolated test."
}

variable "deletion_protection" {
  type        = bool
  default     = true
  description = "Protect the Cloud Run service and job from deletion. Disposable deployments disable this protection."
}

variable "existing_apis" {
  description = "Enabled APIs recorded before the first apply. Keep this list through destroy."
  type        = set(string)

  validation {
    condition     = contains(var.existing_apis, "serviceusage.googleapis.com")
    error_message = "Record the already enabled Service Usage API in existing_apis."
  }
}

variable "index" {
  type = object({
    image                  = string
    repositories           = set(string)
    github_app_id          = number
    github_kms_key_version = string
    schedule               = optional(string)
    time_zone              = optional(string, "UTC")
    cpu                    = optional(string, "2")
    memory                 = optional(string, "2Gi")
    timeout                = optional(string, "600s")
  })
  default = null

  validation {
    condition     = var.index == null || can(regex(local.kms_key_version_pattern, var.index.github_kms_key_version))
    error_message = "Set index.github_kms_key_version to a full Cloud KMS key version name."
  }

  validation {
    condition = var.index == null ? true : (
      can(regex("@sha256:[a-f0-9]{64}$", var.index.image)) &&
      (var.index.schedule == null || length(trimspace(var.index.schedule)) > 0) &&
      length(trimspace(var.index.time_zone)) > 0 &&
      var.index.github_app_id > 0 &&
      floor(var.index.github_app_id) == var.index.github_app_id &&
      length(var.index.repositories) > 0 &&
      length(var.index.repositories) <= 500 &&
      alltrue([for repo in var.index.repositories : can(regex("^[a-zA-Z0-9_.-]+$", repo)) && !contains([".", ".."], repo)])
    )
    error_message = "Use a digest-pinned indexer image, a positive GitHub App ID, a valid schedule or null, and 1 to 500 simple repository names."
  }
}

variable "http" {
  type = object({
    image                  = string
    google_client_id       = string
    google_web_client_id   = string
    allowed_domains        = set(string)
    github_app_id          = number
    github_kms_key_version = string
    github_client_id       = string
    iap_client_id          = string
    iap_members            = set(string)
    probe_operator         = optional(string)
    min_instances          = optional(number, 0)
    zoekt_memory           = optional(string, "2Gi")
  })
  default = null

  validation {
    condition     = var.http == null || can(regex(local.kms_key_version_pattern, var.http.github_kms_key_version))
    error_message = "Set http.github_kms_key_version to a full Cloud KMS key version name."
  }

  validation {
    condition = var.http == null ? true : (
      can(regex("@sha256:[a-f0-9]{64}$", var.http.image)) &&
      var.http.github_app_id > 0 &&
      length(var.http.allowed_domains) > 0 &&
      alltrue([for domain in var.http.allowed_domains : can(regex("^[a-z0-9.-]+[.][a-z]{2,}$", domain))]) &&
      contains([0, 1], var.http.min_instances) &&
      (var.http.probe_operator == null || var.disposable) &&
      length(var.http.iap_members) > 0 &&
      alltrue([for member in var.http.iap_members : can(regex("^(user|group|serviceAccount):[^@]+@[^@]+$", member))])
    )
    error_message = "Set a digest-pinned server image, a GitHub App ID, allowed domains, and IAP principals. Use 0 or 1 minimum instances. Set a probe operator only for a disposable deployment."
  }
}

variable "secrets" {
  description = "Secret payloads. Supply them at plan and apply. Increment secret_version to rotate a payload."
  type        = map(string)
  sensitive   = true
  ephemeral   = true
  default     = {}
}

variable "secret_version" {
  type    = number
  default = 1
}

variable "iap_client_secret" {
  description = "Custom IAP client secret. The provider can persist this value in local state."
  type        = string
  sensitive   = true
  default     = null
}
