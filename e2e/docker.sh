#!/bin/sh
set -eu

if [ "${PI_VERSION+x}" = x ]; then
  case "$PI_VERSION" in
    *[!0123456789.]*) valid=false ;;
    *) valid=true ;;
  esac
  if ! "$valid" || ! printf '%s\n' "$PI_VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
    printf '%s\n' 'PI_VERSION must be an exact stable version (X.Y.Z).' >&2
    exit 2
  fi
fi

if ! command -v docker >/dev/null 2>&1; then
  printf '%s\n' 'Docker is required to run the E2E suite in a container.' >&2
  exit 1
fi

root=$(CDPATH= cd "$(dirname "$0")/.." && pwd -P)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir "$scratch/results"

set -- --load --file "$root/e2e/Dockerfile" --iidfile "$scratch/image"
if [ "${PI_VERSION+x}" = x ]; then
  set -- "$@" --build-arg "PI_VERSION=$PI_VERSION"
fi
docker build "$@" "$root"

set -- --rm --init --network none --user "$(id -u):$(id -g)" \
  --mount "type=bind,source=$scratch/results,target=/results" \
  --env HOME=/tmp --env E2E_RESULT_PATH=/results/e2e-result.json
if [ "${PI_VERSION+x}" = x ]; then
  set -- "$@" --env "PI_VERSION=$PI_VERSION"
fi
status=0
docker run "$@" "$(cat "$scratch/image")" || status=$?

if [ -f "$scratch/results/e2e-result.json" ]; then
  mkdir -p "$root/artifacts"
  target="$root/artifacts/e2e-result.json"
  if [ -d "$target" ]; then
    printf '%s\n' "Cannot export E2E result: $target is a directory." >&2
    exit 1
  fi
  mv -f "$scratch/results/e2e-result.json" "$target"
  printf '%s\n' "E2E result exported to $target"
else
  printf '%s\n' 'No fresh E2E result was produced.' >&2
  if [ "$status" -eq 0 ]; then
    exit 1
  fi
fi
exit "$status"
