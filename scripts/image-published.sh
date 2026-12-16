#!/usr/bin/env bash
# image-published.sh IMAGE: exit 0 if the tag is published, 1 if the registry says it is missing
# or denies an anonymous read, 2 for any other failure (network, rate limit), so callers never
# mistake an outage for "missing". The inspection is anonymous, like a student's pull, unless
# IMAGE_PUBLISHED_AUTH=1 keeps the caller's credentials to ask whether a private tag exists.
set -uo pipefail
empty=$(mktemp -d) # an empty config makes the inspection anonymous
trap 'rm -rf "$empty"' EXIT
config=$empty
[[ ${IMAGE_PUBLISHED_AUTH:-} == 1 ]] && config=${DOCKER_CONFIG:-$HOME/.docker}
if output=$(DOCKER_CONFIG=$config docker manifest inspect "$1" 2>&1 >/dev/null); then
    exit 0
fi
case $output in
    *"no such manifest"* | *"manifest unknown"*) exit 1 ;;
    # GHCR denies anonymous reads of absent and private packages alike; neither is pullable by
    # students. The publish job asks with credentials and checks that every package is public.
    *": denied"*) exit 1 ;;
esac
printf 'cannot tell whether %s is published: %s\n' "$1" "$output" >&2
exit 2
