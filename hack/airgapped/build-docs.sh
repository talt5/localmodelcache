#!/bin/bash
# Build the documentation site for the air-gapped bundle: it opens from the disk, without a web
# server, and loads nothing from the network.
# Usage: ZENSICAL=<path> hack/airgapped/build-docs.sh <output directory>
set -euo pipefail
[ $# -eq 1 ] || { echo "usage: $0 <output directory>" >&2; exit 2; }
root=$(cd "$(dirname "$0")/../.." && pwd)
zensical=${ZENSICAL:-zensical}
command -v "$zensical" >/dev/null || { echo "zensical is required; run make airgapped-docs" >&2; exit 1; }
[ ! -e "$1" ] || { echo "$1 already exists; move it away first" >&2; exit 1; }
mkdir -p "$(dirname "$1")"
out=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp -R "$root/docs" "$root/mkdocs.yml" "$root"/hack/airgapped/docs-site/* "$work/"
cd "$work"

# The values of the chart are only on GitHub. Here they are a page, without a table of contents to
# leave room for the table.
{
  printf -- '---\nhide: [toc]\n---\n\n# Helm values\n\nEvery value of the `localmodelcache` chart.\n'
  sed '1,/^## Values$/d' "$root/charts/localmodelcache/README.md"
} >docs/helm-values.md
for page in docs/*.md; do
  sed 's|https://github.com/talt5/localmodelcache/blob/master/charts/localmodelcache/README.md|helm-values.md|g' \
    "$page" >page.md
  mv page.md "$page"
done

"$zensical" build --strict --config-file offline.yml
# They need a web server.
rm -f site/404.html site/sitemap.xml

if grep -rnoE '<(script|link|img|iframe)[^>]* (src|href)="?(https?:)?//[^>]*>' site --include='*.html'; then
  echo "the pages above load these from the network" >&2
  exit 1
fi
if grep -rnoE 'href="https://github.com/talt5/localmodelcache/(blob|tree)/[^"]*"' site --include='*.html'; then
  echo "the pages above link to these files on GitHub; link to a page or file of docs/ instead" >&2
  exit 1
fi
cp -R site "$out"
