#!/bin/sh
set -eu
umask 077

kms() {
  gcloud kms keys versions "$@" \
    --project="$KMS_PROJECT" --location=global --keyring="$KMS_RING" --key="$KMS_KEY" --quiet
}

scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
versions=$(kms list --format='value(name)')
if [ -z "$versions" ]; then
  openssl pkcs8 -topk8 -nocrypt -in "$KEY_PATH" -outform DER -out "$scratch/key.der"
  versions=$(kms import --import-job="$IMPORT_JOB" --algorithm=rsa-sign-pkcs1-2048-sha256 \
    --target-key-file="$scratch/key.der" --format='value(name)')
fi

version=${versions##*/}
case "$versions" in
  *'
'*) printf 'Expected one version for %s.\n' "$KMS_KEY" >&2; exit 1 ;;
esac
case "$version" in
  ''|*[!0-9]*) printf 'Expected a version number for %s.\n' "$KMS_KEY" >&2; exit 1 ;;
esac

attempt=0
while [ "$attempt" -lt 30 ]; do
  state=$(kms describe "$version" --format='value(state)')
  case "$state" in
    ENABLED) break ;;
    PENDING_IMPORT) attempt=$((attempt+1)); sleep 2 ;;
    *) printf 'Key %s reached state %s.\n' "$KMS_KEY" "$state" >&2; exit 1 ;;
  esac
done
test "$state" = ENABLED
openssl pkey -in "$KEY_PATH" -pubout -out "$scratch/expected.pem"
kms get-public-key "$version" --output-file="$scratch/imported.pem"
openssl pkey -pubin -in "$scratch/expected.pem" -outform DER -out "$scratch/expected.der"
openssl pkey -pubin -in "$scratch/imported.pem" -outform DER -out "$scratch/imported.der"
cmp "$scratch/expected.der" "$scratch/imported.der"
printf 'Verified the signing key for %s.\n' "$KMS_KEY"
