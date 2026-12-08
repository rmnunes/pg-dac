"""Check the draft release's updater manifest and give it stable download links.

tauri-action writes latest.json with GitHub API asset links
(https://api.github.com/repos/<repo>/releases/assets/<id>). Downloads through
the API count against its limit for unauthenticated callers, 60 requests an
hour per IP address, which a team behind one address can exhaust; the
release's own download links (https://github.com/<repo>/releases/download/
<tag>/<file>) have no such limit and are what earlier releases used. This
rewrites every API link to the download link of the same asset, then checks
the manifest: the version is the tag's, every expected platform is listed,
each entry has a signature, and each link names an asset of this release.

Usage: python updater-manifest.py <release.json> <latest.json in> <latest.json out>
  release.json  the draft release as the GitHub API returns it (with assets)
  Environment: GITHUB_REPOSITORY (owner/repo), TAG (v1.2.3).
"""
import json
import os
import re
import sys
from urllib.parse import quote

# Every platform the release builds, under tauri-action's plain {os}-{arch} keys.
EXPECTED = ["windows-x86_64", "darwin-aarch64", "linux-x86_64"]


def main(release_path, manifest_in, manifest_out):
    repo = os.environ["GITHUB_REPOSITORY"]
    tag = os.environ["TAG"]
    release = json.load(open(release_path, encoding="utf-8"))
    manifest = json.load(open(manifest_in, encoding="utf-8"))
    assets = {a["id"]: a["name"] for a in release["assets"]}
    names = set(assets.values())
    api = re.compile(r"https://api\.github\.com/repos/" + re.escape(repo) + r"/releases/assets/(\d+)")
    download = "https://github.com/" + repo + "/releases/download/" + quote(tag) + "/"

    problems = []
    if manifest.get("version") != tag.removeprefix("v"):
        problems.append(f"version {manifest.get('version')!r} is not the tag's ({tag})")
    platforms = manifest.get("platforms") or {}
    for key in EXPECTED:
        if key not in platforms:
            problems.append(f"platform {key} is missing")
    for key, entry in sorted(platforms.items()):
        url = entry.get("url", "")
        m = api.fullmatch(url)
        if m:
            name = assets.get(int(m.group(1)))
            if name is None:
                problems.append(f"{key}: {url} is not an asset of this release")
                continue
            entry["url"] = download + quote(name)
        elif url.startswith(download):
            name = url[len(download):]
            if name not in names and quote(name) not in {quote(n) for n in names}:
                problems.append(f"{key}: {name} is not an asset of this release")
        else:
            problems.append(f"{key}: unexpected link {url}")
        if not entry.get("signature"):
            problems.append(f"{key}: no signature")

    if problems:
        print("latest.json is not ready to ship:", file=sys.stderr)
        for p in problems:
            print("  - " + p, file=sys.stderr)
        sys.exit(1)
    with open(manifest_out, "w", encoding="utf-8", newline="\n") as f:
        json.dump(manifest, f, indent=2, ensure_ascii=False)
        f.write("\n")
    for key, entry in sorted(platforms.items()):
        print(f"{key}: {entry['url']}")


if __name__ == "__main__":
    main(*sys.argv[1:4])
