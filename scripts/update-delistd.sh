#!/bin/sh
# Moves Expunge to another release of Delistd: its program in the Dockerfile,
# and its broker lists and license in internal/brokers/data.
#
#   scripts/update-delistd.sh v3.11.0
#
# Needs curl and Docker. Read Delistd's release notes first, and run the tests
# afterwards: docker build --target test .
set -eu

version=${1:-}
case $version in
v[0-9]*.[0-9]*.[0-9]*) ;;
*)
	echo "usage: scripts/update-delistd.sh v3.11.0" >&2
	exit 1
	;;
esac

cd "$(dirname "$0")/.."
image=ghcr.io/drumandbytes/delistd
source=https://raw.githubusercontent.com/drumandbytes/delistd/$version
data=internal/brokers/data

new=$(mktemp -d)
trap 'rm -rf "$new"' EXIT

curl -fsSL -o "$new/brokers.yaml" "$source/data/brokers.yaml"
curl -fsSL -o "$new/brokers-verified.yaml" "$source/data/brokers-verified.yaml"
curl -fsSL -o "$new/LICENSE.delistd" "$source/LICENSE"
echo "$version" >"$new/VERSION"
digest=$(docker buildx imagetools inspect --format '{{.Manifest.Digest}}' "$image:$version")
sed "s|^FROM $image:[^ ]* |FROM $image:$version@$digest |" Dockerfile >"$new/Dockerfile"

# Nothing changes before everything is there.
cp "$new/Dockerfile" .
cp "$new/brokers.yaml" "$new/brokers-verified.yaml" "$new/LICENSE.delistd" "$new/VERSION" "$data/"
echo "Now at Delistd $version. Please run the tests: docker build --target test ."
