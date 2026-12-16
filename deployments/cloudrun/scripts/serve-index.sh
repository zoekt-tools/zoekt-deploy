#!/bin/sh
set -eu
source="/mnt/index/$SNAPSHOT"
test -f "$source/READY"
target=$(mktemp -d)
cp "$source"/*.zoekt "$target/"
exec zoekt-webserver -index "$target" -listen :6070 -html=false
