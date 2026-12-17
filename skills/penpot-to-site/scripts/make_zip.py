#!/usr/bin/env python3
"""Package a generated site folder as a "pages zip" for website-manager.

    make_zip.py <site-dir> <out.zip>

Refuses to build a zip website-manager would treat differently from intended:
needs index.html at the folder root, and must not contain images, scripts or
site.json (images come from the Penpot plugin's zip; site.json is server-owned).
"""
import os
import sys
import zipfile

BAD_EXT = {".png", ".jpg", ".jpeg", ".webp", ".avif", ".gif", ".js", ".mjs"}


def main() -> int:
    if len(sys.argv) != 3:
        print(__doc__)
        return 2
    root, out = sys.argv[1], sys.argv[2]
    if not os.path.isfile(os.path.join(root, "index.html")):
        print("error: index.html not found at the top of", root)
        return 1

    files = []
    for base, dirs, names in os.walk(root):
        dirs[:] = sorted(d for d in dirs if d not in {"__MACOSX", ".git"})
        for n in sorted(names):
            if n == ".DS_Store":
                continue
            full = os.path.join(base, n)
            rel = os.path.relpath(full, root).replace(os.sep, "/")
            ext = os.path.splitext(n)[1].lower()
            if rel == "site.json":
                print("error: site.json must not be in the zip")
                return 1
            if rel.startswith("assets/images/") or ext in BAD_EXT:
                print(f"error: {rel} doesn't belong in the pages zip (images come from the plugin; no JavaScript)")
                return 1
            files.append((full, rel))

    with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as z:
        for full, rel in files:
            z.write(full, rel)
    print(f"wrote {out}: {len(files)} files")
    return 0


if __name__ == "__main__":
    sys.exit(main())
