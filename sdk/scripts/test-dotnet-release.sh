#!/usr/bin/env bash
set -eu
tag=sdk-dotnet-v0.1.0-preview.1
release() {
  SDK_TAG="$1" mise run --skip-tools sdk-dotnet-release
}
release "$tag"
dir=dist/dotnet/package/release
set -- "$dir"/*
test "$#" -eq 3
for id in LazyObserve LazyObserve.AspNetCore LazyObserve.Fuju; do
  test -s "$dir/$id.${tag#sdk-dotnet-v}.nupkg"
done
for invalid in sdk-node-v0.1.0 sdk-dotnet-vbad "${tag}0"; do
  if release "$invalid"; then exit 1; fi
done
if bash sdk/scripts/sdk-publish.sh "$tag" --publish; then exit 1; fi
