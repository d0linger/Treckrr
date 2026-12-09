#!/usr/bin/env bash
set -euo pipefail
# A slow rerun must not roll a branch's mutable aliases back after a newer build.
# The job-level concurrency group serializes this check plus promotion.
ref_sha=$(gh api "repos/$GITHUB_REPOSITORY/git/ref/${GITHUB_REF#refs/}" --jq '.object.sha')
source_sha=$GITHUB_SHA
if [[ "$GITHUB_REF" == refs/tags/* ]]; then
  # Annotated tags resolve to a tag object; compare against checkout's tag ref.
  source_sha=$(git rev-parse "$GITHUB_REF")
fi
if [[ "$ref_sha" != "$source_sha" ]]; then
  echo "Ref advanced; refusing to promote this superseded run."
  exit 1
fi
# A release tag must name a commit that is already on the default branch, so
# X.Y.Z and X.Y never point at code that did not go through it.
if [[ "$GITHUB_REF" == refs/tags/* ]]; then
  default_branch=${DEFAULT_BRANCH:-main}
  status=$(gh api "repos/$GITHUB_REPOSITORY/compare/$GITHUB_SHA...$default_branch" --jq '.status')
  if [[ "$status" != identical && "$status" != ahead ]]; then
    echo "${GITHUB_REF#refs/tags/} is not on $default_branch (compare: $status); refusing to promote."
    exit 1
  fi
fi
[[ "$DIGEST" =~ ^sha256:[a-f0-9]{64}$ ]] || { echo "Invalid candidate digest"; exit 1; }
# A retag keeps the digest only for an image index, which is what buildx pushes.
# Anything else would be wrapped into a new index: a digest nobody scanned and
# no attestation names.
index='^application/vnd\.(oci\.image\.index\.v1|docker\.distribution\.manifest\.list\.v2)\+json$'
media=$(docker buildx imagetools inspect "$IMAGE@$DIGEST" --format '{{.Manifest.MediaType}}')
[[ "$media" =~ $index ]] || { echo "Candidate is not an image index ($media); refusing to promote."; exit 1; }
tags=()
names=()
while IFS= read -r tag; do
  [[ -z "$tag" ]] && continue
  [[ "$tag" == "$IMAGE:"* ]] || { echo "Unexpected release tag repository"; exit 1; }
  tags+=(--tag "$tag")
  names+=("$tag")
done <<< "$RELEASE_TAGS"
(( ${#tags[@]} > 0 )) || { echo "No release tags"; exit 1; }
docker buildx imagetools create "${tags[@]}" "$IMAGE@$DIGEST"
# Every alias must now name the verified digest.
for tag in "${names[@]}"; do
  resolved=$(docker buildx imagetools inspect "$tag" --format '{{.Manifest.Digest}}')
  [[ "$resolved" == "$DIGEST" ]] || { echo "$tag resolves to $resolved, not $DIGEST"; exit 1; }
done
{
  echo '### Verified release image'
  echo
  echo "Pin deployments to: \`$IMAGE@$DIGEST\`"
  echo
  echo 'Both linux/amd64 and linux/arm64 passed the candidate vulnerability gate.'
  echo 'Build provenance and per-platform SBOMs are attested. Verify before deploying:'
  echo
  echo '```'
  echo "gh attestation verify oci://$IMAGE@$DIGEST --repo $GITHUB_REPOSITORY \\"
  echo "  --signer-workflow $GITHUB_REPOSITORY/.github/workflows/docker-publish.yml \\"
  echo "  --source-ref $GITHUB_REF --source-digest $GITHUB_SHA --deny-self-hosted-runners"
  echo '```'
} >> "$GITHUB_STEP_SUMMARY"
