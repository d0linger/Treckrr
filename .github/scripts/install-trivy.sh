#!/usr/bin/env bash
set -euo pipefail
# Installs the pinned Trivy release and puts it on PATH for later steps. The
# tarball must match the checksum Aqua published for it, so a replaced release
# asset cannot run in a release job, and no third-party action is involved.
#
# Dependabot does not see this pin. Move version and checksum together, taking
# the checksum from that release's trivy_<version>_checksums.txt.
version=0.76.2
sha256=bc0fc726e017b8927a62b2d3531d7a84ee01769daf5c99ed866dced54089fdbf

dir="$RUNNER_TEMP/trivy-$version"
mkdir -p "$dir"
curl --fail --silent --show-error --location --output "$dir/trivy.tgz" \
  "https://github.com/aquasecurity/trivy/releases/download/v$version/trivy_${version}_Linux-64bit.tar.gz"
echo "$sha256  $dir/trivy.tgz" | sha256sum --check --strict
tar -xzf "$dir/trivy.tgz" -C "$dir" trivy
echo "$dir" >> "$GITHUB_PATH"
"$dir/trivy" --version
