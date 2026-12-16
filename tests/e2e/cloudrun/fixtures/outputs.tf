output "repositories" {
  value = { for role, repo in github_repository.fixture : role => repo.name }
}
