#!/bin/sh
set -eu
cd "$(dirname "$0")"
export DOTNET_CLI_TELEMETRY_OPTOUT=1
exec dotnet run --disable-build-servers -c Release --project journey/Journey.csproj -f net11.0 --artifacts-path "$PWD/../../dist/dotnet"
