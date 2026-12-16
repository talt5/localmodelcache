#!/usr/bin/env python3
"""Pack a built documentation site into a ZIM file, which Kiwix opens and serves.

Usage: docs-zim.py <site directory> <version> <output file>
"""

import datetime
import html
import mimetypes
import pathlib
import re
import sys

from libzim.reader import Archive
from libzim.writer import Creator, FileProvider, Hint, Item

MAIN_PAGE = "index.html"
AUTHORS = "The LocalModelCache Authors"


class SiteFile(Item):
    """A file of the site, under its path in the site."""

    def __init__(self, site, file):
        super().__init__()
        self.file = file
        self.path = file.relative_to(site).as_posix()
        self.is_page = file.suffix == ".html"

    def get_path(self):
        return self.path

    def get_title(self):
        if not self.is_page:
            return ""
        title = re.search(r"<title>(.*?)</title>", self.file.read_text(), re.DOTALL)
        # The site adds its own name to the title of each page.
        return html.unescape(title[1]).strip().removesuffix(" - LocalModelCache")

    def get_mimetype(self):
        if self.file.suffix == ".yaml":
            return "text/plain"  # Browsers download application/yaml instead of showing it.
        return mimetypes.guess_type(self.file.name)[0] or "text/plain"

    def get_contentprovider(self):
        return FileProvider(self.file)

    def get_hints(self):
        return {Hint.FRONT_ARTICLE: self.is_page}


def main(site, version, output):
    files = sorted(path for path in site.rglob("*") if path.is_file())
    metadata = {
        # The same in every version, so that Kiwix knows a new file as an update.
        "Name": "localmodelcache_en_all",
        "Title": f"LocalModelCache {version}",
        "Description": "Cache models and compiled GPU kernels on Kubernetes nodes",
        "Language": "eng",
        "Creator": AUTHORS,
        "Publisher": AUTHORS,
        "Date": datetime.date.today().isoformat(),
        "License": "Apache-2.0",
        "Source": "https://talt5.github.io/localmodelcache/",
    }
    with Creator(output).config_indexing(True, "eng") as creator:
        creator.set_mainpath(MAIN_PAGE)
        creator.add_illustration(
            site.joinpath("assets/images/favicon.png").read_bytes(), 48
        )
        for name, value in metadata.items():
            creator.add_metadata(name, value)
        for file in files:
            creator.add_item(SiteFile(site, file))

    archive = Archive(output)
    problems = [
        f"lacks {path}"
        for path in (file.relative_to(site).as_posix() for file in files)
        if not archive.has_entry_by_path(path)
    ]
    if not archive.check():
        problems.append("is damaged")
    if not archive.has_fulltext_index:
        problems.append("has no search index")
    for problem in problems:
        print(f"{output} {problem}", file=sys.stderr)
    if problems:
        output.unlink()
        return 1
    print(f"{output}: {len(files)} files")
    return 0


if __name__ == "__main__":
    sys.exit(main(pathlib.Path(sys.argv[1]), sys.argv[2], pathlib.Path(sys.argv[3])))
