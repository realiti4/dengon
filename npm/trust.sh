#!/bin/sh
# Lets the release workflow of this repository publish the npm packages, with
# no token stored anywhere: npm then accepts a publication that comes from
# that workflow on GitHub. Run once, by the owner of the packages; npm asks
# for confirmation in the browser. The packages must exist already.
#
#   npm/trust.sh
set -eu
for package in @realiti4/dengon-linux-x64 @realiti4/dengon-linux-arm64 @realiti4/dengon-darwin-x64 @realiti4/dengon-darwin-arm64 dengon; do
  echo "Trusting the release workflow for $package ..."
  npm trust github "$package" --repository realiti4/dengon --file release.yml --allow-publish --yes
done
echo "Done. To look at one: npm trust list dengon"
