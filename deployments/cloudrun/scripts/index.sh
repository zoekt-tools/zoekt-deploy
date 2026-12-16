#!/bin/sh
set -eu
umask 077
destination="/mnt/index/$SNAPSHOT"
if [ -e "$destination/READY" ]; then
  echo "Snapshot already exists: $SNAPSHOT" >&2
  exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export HOME="$work"
export GIT_TERMINAL_PROMPT=0 GIT_CONFIG_NOSYSTEM=1
/usr/local/bin/github-app-token > "$work/github-token"
git config --global credential.https://github.com.helper '!f() { if [ "$1" = get ]; then printf "username=x-access-token\npassword=%s\n" "$(cat "$HOME/github-token")"; fi; }; f'

mkdir "$work/shards"
for repo in $REPOSITORIES; do
  target="$work/$repo.git"
  git -c http.followRedirects=false clone --quiet --bare --depth=1 "https://github.com/$GITHUB_ORG/$repo.git" "$target"
  branch=$(git -C "$target" symbolic-ref --short HEAD)
  git -C "$target" config zoekt.name "github.com/$GITHUB_ORG/$repo"
  git -C "$target" config zoekt.default-branch "$branch"
  git -C "$target" config zoekt.web-url "https://github.com/$GITHUB_ORG/$repo"
  git -C "$target" config zoekt.web-url-type github
  zoekt-git-index -index "$work/shards" "$target"
  rm -rf "$target"
done

set -- "$work"/shards/*.zoekt
test -f "$1"
mkdir -p "$destination"
cp "$@" "$destination/"
printf '%s\n' "$CLOUD_RUN_EXECUTION" > "$destination/READY"
