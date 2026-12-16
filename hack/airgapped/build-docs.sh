#!/bin/bash
# Build the documentation site as a ZIM file for the air-gapped bundle. Kiwix opens or serves it, and
# it loads nothing from the network.
# Usage: hack/airgapped/build-docs.sh <output file>
# Needs zensical and a python3 with libzim in PATH; `make airgapped-docs` installs both.
set -euo pipefail
[ $# -eq 1 ] || { echo "usage: $0 <output file>" >&2; exit 2; }
root=$(cd "$(dirname "$0")/../.." && pwd)
[ ! -e "$1" ] || { echo "$1 already exists; move it away first" >&2; exit 1; }
if ! command -v zensical >/dev/null || ! python3 -c 'import libzim' 2>/dev/null; then
  echo "zensical and libzim are required; run make airgapped-docs" >&2
  exit 1
fi
mkdir -p "$(dirname "$1")"
out=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
# shellcheck disable=SC1091
. "$root/deps.env"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp -R "$root/docs" "$root/mkdocs.yml" "$root/hack/airgapped/docs-site.yml" "$work/"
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

zensical build --strict --config-file docs-site.yml
# The first two are for web servers, and the link to the canonical address has none to name.
rm -f site/404.html site/sitemap.xml
for page in site/*.html; do
  sed 's|<link rel="canonical"[^>]*>||' "$page" >page.html
  mv page.html "$page"
done

if grep -rnoE '<(script|link|img|iframe)[^>]* (src|href)="?(https?:)?//[^>]*>' site --include='*.html'; then
  echo "the pages above load these from the network" >&2
  exit 1
fi
if grep -rnoE 'href="https://github.com/talt5/localmodelcache/(blob|tree)/[^"]*"' site --include='*.html'; then
  echo "the pages above link to these files on GitHub; link to a page or file of docs/ instead" >&2
  exit 1
fi
python3 "$root/hack/airgapped/docs-zim.py" site "$LOCALMODELCACHE_VERSION" "$out"
