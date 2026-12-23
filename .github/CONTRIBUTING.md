# Contributing

## Build and test

Install [mise](https://mise.jdx.dev/) and [pre-commit](https://pre-commit.com/). Activate mise in your shell. Run these commands from the repository root.

```sh
mise install
pre-commit install
```

Run these checks before you submit a pull request.

```sh
pre-commit run --all-files
scripts/check-terraform.sh
go -C deployments/cloudrun/indexer mod verify
go -C deployments/cloudrun/indexer test ./...
go test -race ./...
```

For a live test with Google Cloud and GitHub, follow [Test Cloud Run end to end](../tests/e2e/cloudrun/README.md). The local Terraform tests use mock providers.

## Deployments

Keep each Terraform root and guide together under `deployments/`. Link to the guide from the [README](../README.md). Cover requirements, deployment, verification, and removal. Put end-to-end tests in `tests/e2e/`.

## Pull requests

Keep each pull request focused on one change.

Use [Conventional Commits](https://www.conventionalcommits.org/) for pull request titles and commit messages. Use `<type>/<kebab-case>` for branch names, such as `fix/cloud-run-iam`.
