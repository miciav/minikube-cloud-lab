#!/usr/bin/env bash
# image-published.sh IMAGE: exit 0 if the tag is published, 1 if the registry says it is missing,
# 2 for any other failure (network, rate limit, auth), so callers never mistake an outage for "missing".
set -uo pipefail
config=$(mktemp -d) # an empty config makes the inspection anonymous, like a student's pull
trap 'rm -rf "$config"' EXIT
if output=$(DOCKER_CONFIG=$config docker manifest inspect "$1" 2>&1 >/dev/null); then
    exit 0
fi
case $output in
    *"no such manifest"* | *"manifest unknown"*) exit 1 ;;
    # GHCR denies anonymous reads of absent and private packages alike. Neither is pullable by
    # students, and the publish job refuses to finish until each package is public.
    *": denied"*) exit 1 ;;
esac
printf 'cannot tell whether %s is published: %s\n' "$1" "$output" >&2
exit 2
