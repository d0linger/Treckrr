#!/usr/bin/env bash
set -euo pipefail
# Installs the pinned Trivy release and puts it on PATH for later steps. The
# tarball must match the checksum Aqua published for it, so a replaced release
# asset cannot run in a release job, and no third-party action is involved.
#
# Dependabot does not see this pin. Move version and checksum together, taking
# the checksum from that release's trivy_<version>_checksums.txt.
version=0.77.0
sha256=c9504e6ff8184b91e8e7266c84ad8538f76347f1e5488e07cb083855883cd9a6

dir="$RUNNER_TEMP/trivy-$version"
mkdir -p "$dir"
curl --fail --silent --show-error --location --output "$dir/trivy.tgz" \
  "https://github.com/aquasecurity/trivy/releases/download/v$version/trivy_${version}_Linux-64bit.tar.gz"
echo "$sha256  $dir/trivy.tgz" | sha256sum --check --strict
tar -xzf "$dir/trivy.tgz" -C "$dir" trivy
echo "$dir" >> "$GITHUB_PATH"
"$dir/trivy" --version
