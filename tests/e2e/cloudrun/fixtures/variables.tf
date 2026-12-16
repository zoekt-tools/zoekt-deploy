variable "github_org" {
  type = string

  validation {
    condition     = can(regex("^[a-zA-Z0-9-]+-test$", var.github_org))
    error_message = "Use a GitHub organization with a login that ends in -test."
  }
}

variable "name" {
  type = string
}

variable "reader" {
  type = string
}

variable "grant_reader" {
  type    = bool
  default = false
}
