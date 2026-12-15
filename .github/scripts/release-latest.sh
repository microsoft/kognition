#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

# Prints "true" when a release tag may move `latest`, otherwise "false".
# A tag may move it only if it is a final release (no prerelease part) and no existing final release is newer.
#
# Usage: release-latest.sh <tag, without the leading v> [existing tag ...]   (tags with or without refs/tags/ and v)
set -euo pipefail

tag="${1:?usage: release-latest.sh <tag> [existing tag ...]}"
shift

if [[ "$tag" == *-* ]]; then
  echo false
  exit 0
fi

final='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
newest="$tag"
for line in "$@"; do
  version="${line#refs/tags/}"
  version="${version#v}"
  if [[ "$version" =~ $final ]]; then
    newest="$(printf '%s\n%s\n' "$newest" "$version" | sort -V | tail -n 1)"
  fi
done

if [[ "$newest" == "$tag" ]]; then
  echo true
else
  echo false
fi
