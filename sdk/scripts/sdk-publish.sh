#!/usr/bin/env bash
set -euo pipefail

# SDK release driver for the monorepo, called by .github/workflows/sdk-release.yml.
#
# usage: sdk-publish.sh <tag> [--publish]
#
# Each SDK is released by its own tag prefix:
#   sdk/go/vX.Y.Z        Go module github.com/eimsound/lazy-observe/sdk/go. Go
#                        modules are published by the tag itself; --publish only
#                        asks proxy.golang.org to fetch the version.
#   sdk-node-vX.Y.Z      npm @lazy-observe/node (sdk/node/packages/node)
#   sdk-browser-vX.Y.Z   npm @lazy-observe/browser, @lazy-observe/react,
#                        @lazy-observe/bundler-plugin (sdk/browser/packages/*)
#   sdk-dotnet-vX.Y.Z   NuGet (verification only, workflow owns upload)
#   sdk-python-vX.Y.Z    PyPI lazy-observe (sdk/python); the workflow uploads the
#                        built dist/ with PyPI trusted publishing.
#
# Without --publish (the default) the script only verifies that the tag matches
# the package versions and builds the artifacts: nothing leaves the runner.
# Verification (build, test, lint, license checks) delegates directly to the
# single-source mise tasks (sdk-go, sdk-node, sdk-browser, sdk-dotnet, sdk-python).
# npm publishing reads NODE_AUTH_TOKEN (set by actions/setup-node from NPM_TOKEN).

usage() {
  printf 'usage: %s <tag> [--publish]\n' "${0##*/}" >&2
}

fail() {
  printf 'sdk-publish: %s\n' "$*" >&2
  exit 1
}

[[ $# == 1 || $# == 2 ]] || { usage; exit 2; }
tag=$1
publish=0
if [[ $# == 2 ]]; then
  [[ $2 == --publish ]] || { usage; exit 2; }
  publish=1
fi

root=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)
cd "$root"

command -v mise >/dev/null 2>&1 || fail "mise is required to run SDK verification tasks (see mise.toml)"

semver='(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?'
case $tag in
  sdk/go/v*) sdk=go version=${tag#sdk/go/v} ;;
  sdk-node-v*) sdk=node version=${tag#sdk-node-v} ;;
  sdk-browser-v*) sdk=browser version=${tag#sdk-browser-v} ;;
  sdk-dotnet-v*) sdk=dotnet version=${tag#sdk-dotnet-v} ;;
  sdk-python-v*) sdk=python version=${tag#sdk-python-v} ;;
  *) fail "unsupported SDK tag: $tag (want sdk/go/v*, sdk-node-v*, sdk-browser-v*, sdk-dotnet-v*, or sdk-python-v*)" ;;
esac
[[ $version =~ ^${semver}$ ]] || fail "tag version is not SemVer: $version"

json_version() { # package.json
  node -p "require(process.argv[1]).version" "$root/$1"
}

expect_version() { # file actual
  [[ $2 == "$version" ]] || fail "$1 has version $2, tag $tag wants $version"
}

if [[ $sdk == dotnet && $publish == 1 ]]; then
  fail "NuGet upload is workflow-only"
fi

printf '== SDK release ==\ntag: %s\nsdk: %s\nversion: %s\npublish: %s\n' \
  "$tag" "$sdk" "$version" "$([[ $publish == 1 ]] && echo yes || echo 'no (dry run)')"

case $sdk in
  go)
    # 先收齐再取第一条：pipefail 下 sed | head 会在 head 提前退出时让 sed 收到 SIGPIPE（141）。
    module_lines=$(sed -n 's/^module[[:space:]]*//p' sdk/go/go.mod)
    module_path=${module_lines%%$'\n'*}
    [[ $module_path == github.com/eimsound/lazy-observe/sdk/go ]] || \
      fail "unexpected Go SDK module path: $module_path"
    mise run --skip-tools sdk-go
    bash scripts/check-go-licenses.sh --sdk-go-only
    if [[ $publish == 1 ]]; then
      tmp_mod=$(mktemp -d)
      trap 'rm -rf "$tmp_mod"' EXIT
      (cd "$tmp_mod" && GOPROXY=https://proxy.golang.org go list -m "$module_path@v$version")
      printf 'DONE: %s@v%s is available from proxy.golang.org\n' "$module_path" "$version"
    else
      printf 'DRY RUN: Go module %s@v%s is delivered by the tag\n' "$module_path" "$version"
    fi
    ;;
  node | browser)
    workspace=sdk/$sdk
    packages=()
    for manifest in "$workspace"/packages/*/package.json; do
      expect_version "$manifest" "$(json_version "$manifest")"
      packages+=("$(dirname -- "$manifest")")
    done
    ((${#packages[@]} > 0)) || fail "no packages under $workspace/packages"
    # 复用 mise.toml 单源任务（包含 bundler-plugin 预构建、build、typecheck、test 与 JS 许可证校验）。
    mise run --skip-tools "sdk-$sdk"
    for package in "${packages[@]}"; do
      [[ -f $package/LICENSE ]] || fail "$package/LICENSE is missing from the published files"
      if [[ $publish == 1 ]]; then
        (cd "$package" && pnpm publish --access public --no-git-checks)
      else
        (cd "$package" && pnpm publish --access public --no-git-checks --dry-run)
      fi
    done
    ;;
  dotnet)
    for id in LazyObserve LazyObserve.AspNetCore LazyObserve.Fuju; do
      project="sdk/dotnet/src/$id/$id.csproj"
      expect_version "$project" "$(sed -n 's/^[[:space:]]*<Version>\([^<]*\)<\/Version>.*/\1/p' "$project")"
    done
    output="$root/dist/dotnet/package/release"
    [[ ! -L $output ]] || fail "refusing symlink output"
    shopt -s nullglob dotglob
    previous=("$output"/*)
    for file in "${previous[@]}"; do
      [[ -f $file && ${file##*/} =~ ^LazyObserve(\.AspNetCore|\.Fuju)?\.${semver}\.nupkg$ ]] ||
        fail "unexpected files in $output"
    done
    mkdir -p "$(dirname "$output")"
    stage=$(mktemp -d "${output}.XXXXXXXX")
    trap 'rm -rf "$stage"' EXIT
    LO_DOTNET_PACK_DIR="$stage" mise run --skip-tools sdk-dotnet
    mise exec dotnet@11.0.100 -- dotnet run --file sdk/scripts/verify-dotnet.cs -- "$stage" "$version"
    if [[ -d $output ]]; then
      rm -f -- "${previous[@]}"
      rmdir "$output" || fail "unexpected files in $output"
    fi
    mv "$stage" "$output"
    ;;
  python)
    # 同上：pyproject 里可能有多个 version 键，先收齐再取首行。
    py_versions=$(sed -n 's/^version[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' sdk/python/pyproject.toml)
    py_version=${py_versions%%$'\n'*}
    expect_version sdk/python/pyproject.toml "$py_version"
    # 复用 mise.toml 单源任务（uv 托管 Python 3.13、pytest 与 Python 许可证白名单校验）；
    # sdk/python/pyproject.toml 的 [tool.uv] exclude-newer 同样约束构建后端的解析。
    command -v uv >/dev/null 2>&1 || fail "uv is required to build the Python SDK (run via 'mise run sdk-python-release')"
    LO_SDK_PYTHON_VERSION=3.13 mise run --skip-tools sdk-python
    (
      cd sdk/python
      rm -rf dist
      uv build --managed-python --python 3.13
    )
    printf 'built: %s\n' "$(ls sdk/python/dist)"
    if [[ $publish == 1 ]]; then
      printf 'DONE: sdk/python/dist is ready for the PyPI trusted-publishing upload step\n'
    else
      printf 'DRY RUN: sdk/python/dist is not uploaded\n'
    fi
    ;;
esac
