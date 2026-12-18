#!/usr/bin/env bash
set -euo pipefail

version=${1:-}
output=${2:-}
if [[ $# != 2 || ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+([.-][0-9A-Za-z]+)*)?$ || -z $output ]]; then
  echo "Usage: bash scripts/build-release.sh vX.Y.Z[-prerelease] NEW_OUTPUT_DIR" >&2
  exit 2
fi

# Run from the source root and require a new output directory.
mkdir -- "$output"
cp config.example.yaml "$output/"

export CGO_ENABLED=0 GOTOOLCHAIN=local GOWORK=off GOENV=off GOFLAGS= GOEXPERIMENT=
export GOAMD64=v1 GOARM64=v8.0
files=(config.example.yaml)
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  os=${target%/*}
  arch=${target#*/}
  file="para-${version}-${os}-${arch}"
  GOOS=$os GOARCH=$arch go build -mod=readonly -trimpath -buildvcs=false \
    -ldflags='-s -w' -o "$output/$file" ./cmd/para
  files+=("$file")
done

(cd -- "$output" && sha256sum -- "${files[@]}" > SHA256SUMS)
