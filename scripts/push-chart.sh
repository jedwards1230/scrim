#!/usr/bin/env bash
#
# push-chart.sh
#
# Pushes one packaged Helm chart to an OCI registry and confirms that the
# version tag resolves to what was pushed. Called by the chart job in
# .github/workflows/release.yml.
#
# Usage: ./scripts/push-chart.sh <chart.tgz> <oci://registry/path/name> <version>
#
# Why not a bare `helm push`: helm uploads the manifest by digest, reads it back,
# then writes the tag. GHCR can answer that read with a 404 for a manifest it has
# just accepted, and helm gives up before tagging:
#   failed to perform "Tag" on destination: sha256:...: not found
# Only that error is retried. Retrying pushes the same .tgz, which gives the same
# digest every time, so a retry picks up where the last attempt stopped.
#
# A version that is already published is never overwritten: identical chart
# contents count as done (a re-run job), anything else is an error.

set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "usage: $0 <chart.tgz> <oci://registry/path/name> <version>" >&2
  exit 2
fi
TGZ="$1"
CHART="$2"
VERSION="$3"

# Seconds to wait after each unsuccessful attempt: six attempts, 110s of waiting.
DELAYS=(5 10 20 30 45)

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

die() {
  echo "::error::$*" >&2
  exit 1
}

# Pulls the published version into $WORK/pulled and its output into $WORK/out.
# Returns 1 if the registry says the version does not exist; any other failure
# (auth, network) is fatal, so it can never pass for "not published yet".
pull_published() {
  rm -rf "$WORK/pulled"
  mkdir "$WORK/pulled"
  if helm pull "$CHART" --version "$VERSION" --destination "$WORK/pulled" >"$WORK/out" 2>&1; then
    return 0
  fi
  cat "$WORK/out" >&2
  grep -q ': not found$' "$WORK/out" || die "could not read ${CHART}:${VERSION}"
  return 1
}

digest_from_output() {
  sed -n 's/^Digest: \(sha256:[0-9a-f]\{64\}\)$/\1/p' "$WORK/out"
}

if pull_published; then
  # Compare unpacked files: `helm package` records timestamps, so repackaging the
  # same commit gives a different .tgz.
  mkdir "$WORK/old" "$WORK/new"
  tar -xzf "$WORK"/pulled/*.tgz -C "$WORK/old"
  tar -xzf "$TGZ" -C "$WORK/new"
  diff -r "$WORK/old" "$WORK/new" ||
    die "${CHART}:${VERSION} is already published with different content; not overwriting it"
  echo "::notice::${CHART}:${VERSION} is already published with this content; nothing to push"
  exit 0
fi
echo "${CHART}:${VERSION} is not published yet; pushing"

PUSHED=""
for delay in "${DELAYS[@]}" ""; do
  if [ -z "$PUSHED" ]; then
    if helm push "$TGZ" "${CHART%/*}" >"$WORK/out" 2>&1; then
      cat "$WORK/out"
      PUSHED=$(digest_from_output)
      [ -n "$PUSHED" ] || die "helm push reported no digest"
    else
      cat "$WORK/out" >&2
      grep -Eq 'failed to perform "Tag" on destination: sha256:[0-9a-f]{64}: not found$' "$WORK/out" ||
        die "helm push failed"
    fi
  fi

  # The tag read can lag behind the push too, so it shares the same attempts.
  if [ -n "$PUSHED" ] && pull_published; then
    RESOLVED=$(digest_from_output)
    [ "$RESOLVED" = "$PUSHED" ] ||
      die "${CHART}:${VERSION} resolves to ${RESOLVED:-no digest}, but ${PUSHED} was pushed"
    echo "::notice::published ${CHART}:${VERSION} (${PUSHED})"
    exit 0
  fi

  if [ -n "$delay" ]; then
    echo "registry is not serving the pushed chart yet; retrying in ${delay}s"
    sleep "$delay"
  fi
done

die "${CHART}:${VERSION} is not confirmed published after $((${#DELAYS[@]} + 1)) attempts"
