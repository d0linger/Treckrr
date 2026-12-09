#!/usr/bin/env bash
set -euo pipefail

# Hermetic control-flow test: no registry or GitHub connection is possible.
gh() {
  if [[ "$*" == *"/compare/"* ]]; then printf '%s\n' "$TEST_COMPARE_STATUS"; else printf '%s\n' "$TEST_REF_SHA"; fi
}
git() { printf '%s\n' "$TEST_TAG_OBJECT"; }
docker() {
  case "$1 $2 $3" in
    'buildx imagetools inspect')
      case "$*" in
        *MediaType*) printf '%s\n' "$TEST_MEDIA_TYPE" ;;
        *Digest*) printf '%s\n' "${TEST_RESOLVED_DIGEST:-$DIGEST}" ;;
        *) return 92 ;;
      esac ;;
    'buildx imagetools create')
      [[ "$*" == *"$IMAGE@$DIGEST"* ]] || return 91
      echo 'promoted verified digest' ;;
    *) return 90 ;;
  esac
}
export -f gh git docker
export GITHUB_REPOSITORY=d0linger/Treckrr GITHUB_REF=refs/heads/main GITHUB_SHA=abc
export TEST_REF_SHA=abc TEST_TAG_OBJECT=tagobject TEST_COMPARE_STATUS=ahead
export TEST_MEDIA_TYPE=application/vnd.oci.image.index.v1+json
export IMAGE="ghcr.io/${GITHUB_REPOSITORY,,}"
export DIGEST=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
export RELEASE_TAGS=ghcr.io/d0linger/treckrr:latest
GITHUB_STEP_SUMMARY=$(mktemp)
export GITHUB_STEP_SUMMARY
trap 'rm -f "$GITHUB_STEP_SUMMARY"' EXIT
script=$(dirname "$0")/promote-image.sh

bash "$script" | grep -q 'promoted verified digest'
grep -q 'gh attestation verify oci://ghcr.io/d0linger/treckrr@sha256:' "$GITHUB_STEP_SUMMARY"
if TEST_REF_SHA=newer bash "$script"; then echo 'accepted superseded branch'; exit 1; fi
if RELEASE_TAGS=ghcr.io/another/repo:latest bash "$script"; then echo 'accepted foreign tag'; exit 1; fi
if DIGEST=invalid bash "$script"; then echo 'accepted invalid digest'; exit 1; fi
if TEST_MEDIA_TYPE=application/vnd.oci.image.manifest.v1+json bash "$script"; then echo 'accepted a single manifest'; exit 1; fi
if TEST_RESOLVED_DIGEST=sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff bash "$script"; then
  echo 'accepted an alias that names another digest'; exit 1
fi
GITHUB_REF=refs/tags/v1.2.3 TEST_REF_SHA=tagobject bash "$script" | grep -q 'promoted verified digest'
GITHUB_REF=refs/tags/v1.2.3 TEST_REF_SHA=tagobject TEST_COMPARE_STATUS=identical bash "$script" | grep -q 'promoted verified digest'
for status in behind diverged; do
  if GITHUB_REF=refs/tags/v1.2.3 TEST_REF_SHA=tagobject TEST_COMPARE_STATUS=$status bash "$script"; then
    echo "accepted a release tag that is not on main ($status)"; exit 1
  fi
done
echo 'Promotion guard tests passed (mock GitHub/registry only).'
