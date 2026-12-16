mock_provider "github" {}

variables {
  github_org = "zoekt-fixture-test"
  name       = "zoekt-e2e"
  reader     = "example-reader"
}

run "private_fixtures" {
  command = plan

  assert {
    condition     = length(github_repository.fixture) == 3 && alltrue([for repo in github_repository.fixture : repo.visibility == "private"])
    error_message = "All three fixtures must be private."
  }

  assert {
    condition     = alltrue([for actions in github_actions_repository_permissions.fixture : !actions.enabled]) && length(github_repository_collaborator.reader) == 0
    error_message = "Disable Actions and wait for an explicit reader grant."
  }
}

run "grant_one_repository" {
  command = plan

  variables {
    grant_reader = true
  }

  assert {
    condition     = github_repository_collaborator.reader[0].repository == "zoekt-e2e-shared" && github_repository_collaborator.reader[0].permission == "pull"
    error_message = "Grant read access only to the shared fixture."
  }
}
