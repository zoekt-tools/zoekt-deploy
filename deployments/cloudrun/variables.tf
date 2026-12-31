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
    schedule               = optional(string, "0 * * * *")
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
      length(trimspace(var.index.schedule)) > 0 &&
      length(trimspace(var.index.time_zone)) > 0 &&
      var.index.github_app_id > 0 &&
      floor(var.index.github_app_id) == var.index.github_app_id &&
      length(var.index.repositories) > 0 &&
      length(var.index.repositories) <= 500 &&
      alltrue([for repo in var.index.repositories : can(regex("^[a-zA-Z0-9_.-]+$", repo)) && !contains([".", ".."], repo)])
    )
    error_message = "Use a digest-pinned indexer image, a positive GitHub App ID, a cron schedule, and 1 to 500 simple repository names."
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

variable "git_history" {
  description = "Enable Git history snapshots and the read-only MCP mount."
  type = object({
    poll_interval = optional(string, "1m")
  })
  default = null

  validation {
    condition     = var.git_history == null || var.index != null
    error_message = "Set index before enabling git_history."
  }

  validation {
    condition     = var.git_history == null ? true : can(regex("^([1-5]m|[1-9][0-9]?s|[12][0-9]{2}s|300s)$", var.git_history.poll_interval))
    error_message = "Set git_history.poll_interval to a whole number of seconds or minutes between 1s and 5m."
  }
}

variable "scip" {
  description = "Optional central 2-stage pull SCIP auto-indexing configuration."
  type = object({
    builders          = map(string)
    dispatch_schedule = optional(string, "*/30 * * * *")
    compact_schedule  = optional(string, "*/10 * * * *")
    time_zone         = optional(string, "UTC")
    max_concurrency   = optional(number, 5)
    builder_cpu       = optional(string, "2")
    builder_memory    = optional(string, "4Gi")
    builder_timeout   = optional(string, "900s")
    compact_cpu       = optional(string, "2")
    compact_memory    = optional(string, "4Gi")
    compact_timeout   = optional(string, "600s")
    poll_interval     = optional(string, "1m")
    cache_bytes       = optional(number, 33554432)
  })
  default = null

  validation {
    condition = var.scip == null ? true : (
      length(var.scip.builders) > 0 &&
      alltrue([for lang, img in var.scip.builders :
        contains(["go", "typescript", "python", "rust", "java"], lang) &&
        can(regex("@sha256:[a-f0-9]{64}$", img))
      ])
    )
    error_message = "Set scip.builders to a non-empty map of supported languages (go, typescript, python, rust, java) to digest-pinned container images."
  }

  validation {
    condition = var.scip == null ? true : (
      length(trimspace(var.scip.dispatch_schedule)) > 0 &&
      length(trimspace(var.scip.compact_schedule)) > 0 &&
      length(trimspace(var.scip.time_zone)) > 0 &&
      length(trimspace(var.scip.poll_interval)) > 0 &&
      var.scip.max_concurrency >= 1 &&
      floor(var.scip.max_concurrency) == var.scip.max_concurrency &&
      var.scip.cache_bytes >= 0 &&
      floor(var.scip.cache_bytes) == var.scip.cache_bytes
    )
    error_message = "Set valid non-empty SCIP schedules, time_zone, poll_interval, a positive integer max_concurrency, and a non-negative integer cache_bytes."
  }
}
