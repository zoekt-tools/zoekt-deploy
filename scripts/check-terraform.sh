#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
terraform fmt -check -recursive
terraform fmt -check -list=false - < deployments/cloudrun/deployment.tfvars.example
for root in deployments/* tests/e2e/*/fixtures tests/e2e/*/kms; do
  set -- "$root"/*.tf
  [ -f "$1" ] || continue
  if [ ! -f "$root/.terraform.lock.hcl" ]; then
    echo "Missing provider lock file in $root." >&2
    exit 1
  fi
  terraform -chdir="$root" init -backend=false -input=false -lockfile=readonly
  terraform -chdir="$root" validate
  for script in "$root"/scripts/*.sh; do
    [ -f "$script" ] || continue
    sh -n "$script"
  done
  if [ -d "$root/tests" ]; then
    terraform -chdir="$root" test
  fi
done
