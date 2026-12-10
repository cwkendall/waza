#!/bin/sh
set -eu

# Use standalone upstream tags, not azd extension tags; even tagged source builds are dev builds.
if description=$(git describe --tags --match 'v[0-9]*' --long --dirty 2>/dev/null); then
    description=${description#v}
else
    description="$(cat version.txt)-$(git describe --always --dirty 2>/dev/null || printf unknown)"
fi

printf '%s-dev\n' "$description"
