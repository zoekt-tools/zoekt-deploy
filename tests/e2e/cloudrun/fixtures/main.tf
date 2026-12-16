resource "github_repository" "fixture" {
  for_each = toset(["shared", "private", "removed"])

  name         = "${var.name}-${each.key}"
  description  = "Private fixture for the Zoekt deployment tests."
  visibility   = "private"
  auto_init    = true
  has_issues   = false
  has_projects = false
  has_wiki     = false
}

resource "github_actions_repository_permissions" "fixture" {
  for_each = github_repository.fixture

  repository = each.value.name
  enabled    = false
}

resource "github_repository_collaborator" "reader" {
  count = var.grant_reader ? 1 : 0

  repository = github_repository.fixture["shared"].name
  username   = var.reader
  permission = "pull"
}
