#!/usr/bin/env bash
# Generates the SBOM of a release artifact, in SPDX and CycloneDX JSON.
#
# The artifact is unpacked and Syft scans the files inside it, so the SBOM
# lists the Go modules built into the binaries. Scanning a package file
# without unpacking it lists almost nothing.
#
# Usage: generate-sbom.sh <artifact> <version> <output dir>
# Writes <output dir>/<artifact name>.spdx.json and <artifact name>.cdx.json,
# and prints their paths.
#
# Needs: curl, sha256sum, tar; dpkg-deb for .deb; 7z for .rpm and .exe.
set -euo pipefail

SYFT_VERSION=1.57.2
SYFT_SHA256=ad92bd3ec1b94a3df01d4d0aec199afa9c42b72e86da436ff5f837914d32706b # syft_1.57.2_linux_amd64.tar.gz

artifact=$1
version=$2
out_dir=$3

name=$(basename "$artifact")
work_dir=$(mktemp -d)
trap 'rm -rf "$work_dir"' EXIT
contents="$work_dir/contents"
mkdir -p "$contents" "$out_dir"

syft=${SYFT:-}
if [ -z "$syft" ]; then
  syft="$work_dir/syft"
  curl -fsSL -o "$work_dir/syft.tar.gz" \
    "https://github.com/anchore/syft/releases/download/v${SYFT_VERSION}/syft_${SYFT_VERSION}_linux_amd64.tar.gz"
  echo "${SYFT_SHA256}  $work_dir/syft.tar.gz" | sha256sum -c --quiet -
  tar -xzf "$work_dir/syft.tar.gz" -C "$work_dir" syft
fi

case "$name" in
  *.deb)
    dpkg-deb -x "$artifact" "$contents"
    ;;
  *.rpm)
    # 7z turns the rpm into its cpio payload, then unpacks that. The
    # usr/lib/.build-id symlinks only point back at the binaries, and 7z
    # refuses to extract them, so they're skipped.
    7z x -y -o"$work_dir/rpm" "$artifact" > /dev/null
    7z x -y -xr'!.build-id' -o"$contents" "$work_dir"/rpm/*.cpio > /dev/null
    ;;
  *.tar.gz)
    tar -xzf "$artifact" -C "$contents"
    ;;
  *.exe)
    # NSIS installer
    7z x -y -o"$contents" "$artifact" > /dev/null
    ;;
  *)
    echo "generate-sbom.sh: unsupported artifact type: $name" >&2
    exit 1
    ;;
esac

spdx="$out_dir/$name.spdx.json"
cdx="$out_dir/$name.cdx.json"
"$syft" scan "dir:$contents" --quiet \
  --source-name mw-agent --source-version "$version" \
  -o "spdx-json=$spdx" -o "cyclonedx-json=$cdx"

# Every artifact holds at least one Go binary. An SBOM without Go modules means
# the binaries weren't found, and shouldn't be published.
go_modules=$(grep -oE '"purl": ?"pkg:golang/[^"]*"' "$cdx" | sort -u | wc -l)
if [ "$go_modules" -lt 10 ]; then
  echo "generate-sbom.sh: the SBOM for $name lists only $go_modules Go modules" >&2
  exit 1
fi
echo "generate-sbom.sh: $name: $go_modules Go modules" >&2

echo "$spdx"
echo "$cdx"
