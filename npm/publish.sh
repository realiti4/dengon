#!/bin/sh
# Publishes one released version to npm from this computer: fetches the
# release's files from GitHub, checks them against the release's checksums,
# builds the packages and publishes them, the ones that hold the program
# first and `dengon` last. npm asks for confirmation in the browser.
#
#   npm/publish.sh 0.1.0
set -eu
version="${1:?usage: npm/publish.sh <version, for example 0.1.0>}"
here="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
base="https://github.com/realiti4/dengon/releases/download/v$version"
mkdir "$work/archives"
for file in checksums.txt "dengon_${version}_linux_amd64.tar.gz" "dengon_${version}_linux_arm64.tar.gz" "dengon_${version}_darwin_amd64.tar.gz" "dengon_${version}_darwin_arm64.tar.gz"; do
  curl --fail --silent --show-error --location --output "$work/archives/$file" "$base/$file"
done
(cd "$work/archives" && sha256sum --check checksums.txt)
node "$here/build.mjs" "$version" "$work/archives" "$work/packages"
for package in dengon-linux-x64 dengon-linux-arm64 dengon-darwin-x64 dengon-darwin-arm64 dengon; do
  echo "Publishing $package $version ..."
  (cd "$work/packages/$package" && npm publish --access public)
done
echo "Published dengon $version."
