#!/usr/bin/env bash
# Prints the version a release tag publishes, or refuses the tag.
#
#   hack/release-version.sh <tag> [chart directory]
#
# The tag is v<major>.<minor>.<patch>, optionally followed by a pre-release
# (v0.1.0-rc.1). The version is the tag without the v: it becomes the image
# tag and the chart's version and appVersion.
#
# A final tag must agree with Chart.yaml, so that the source at the tag
# describes the release. A pre-release tag need not: the release workflow
# passes its version to `helm package`.
#
# Exit status: 0 and the version on stdout, or 2 with the reason on stderr.
set -euo pipefail

tag="${1:-}"
chart="${2:-charts/olorin}"

refuse() { echo "release-version: $*" >&2; exit 2; }

[ -n "$tag" ] || refuse "usage: hack/release-version.sh <tag> [chart directory]"

num='(0|[1-9][0-9]*)'
if ! [[ "$tag" =~ ^v${num}\.${num}\.${num}(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$ ]]; then
  refuse "tag '$tag' is not v<major>.<minor>.<patch> or v<major>.<minor>.<patch>-<pre-release>"
fi
version="${tag#v}"

if [[ "$version" != *-* ]]; then
  file="$chart/Chart.yaml"
  [ -f "$file" ] || refuse "$file not found"
  # field NAME: the value of a top-level key, without quotes.
  field() { sed -n "s/^$1:[[:space:]]*//p" "$file" | tr -d "\"'" | head -n 1; }
  chart_version="$(field version)"
  app_version="$(field appVersion)"
  [ "$chart_version" = "$version" ] ||
    refuse "tag $tag releases $version, but $file has version '$chart_version'"
  [ "$app_version" = "$version" ] ||
    refuse "tag $tag releases $version, but $file has appVersion '$app_version'"
fi

echo "$version"
