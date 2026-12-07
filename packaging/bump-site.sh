#!/bin/bash
# Puts a new version number on the website (docs/): the page, its search
# data, llms.txt and the sitemap's date. The release workflow runs this after
# publishing; run it by hand with: packaging/bump-site.sh 2.7.0
set -euo pipefail
V=${1#v}
[[ $V =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "usage: $0 2.7.0" >&2; exit 1; }
cd "$(dirname "$0")/.."
sed -i -E "s/Version [0-9]+\.[0-9]+\.[0-9]+\. MIT license/Version $V. MIT license/" docs/index.html
sed -i -E "s/\"softwareVersion\": \"[0-9]+\.[0-9]+\.[0-9]+\"/\"softwareVersion\": \"$V\"/" docs/index.html
sed -i -E "s/Current version: [0-9]+\.[0-9]+\.[0-9]+\./Current version: $V./" docs/llms.txt
# Only the home page's date: the articles don't change with a release.
sed -i -E "0,/<lastmod>/s#<lastmod>[0-9-]+</lastmod>#<lastmod>$(date -u +%F)</lastmod>#" docs/sitemap.xml
grep -q "Version $V. MIT license" docs/index.html && grep -q "\"softwareVersion\": \"$V\"" docs/index.html && grep -q "Current version: $V." docs/llms.txt
