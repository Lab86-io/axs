#!/usr/bin/env python3
"""Write a --find-links page for wheels on a specific GitHub release."""
from hashlib import sha256
from html import escape
from pathlib import Path
from sys import argv

version, directory = argv[1:]
root = Path(directory)
base = f"https://github.com/Lab86-io/access/releases/download/v{version}"
records = {name: digest for digest, name in (line.split() for line in (root / "SHA256SUMS").read_text().splitlines())}
wheels = sorted(root.glob("access_shell-*.whl"))
if len(wheels) != 6:
    raise SystemExit("expected all six wheels")
print('<!doctype html><html lang="en"><meta charset="utf-8"><title>Access wheels</title>')
print('<h1>Access Python packages</h1><p><a href="../readme.html#install">Installation instructions</a></p>')
for wheel in wheels:
    digest = sha256(wheel.read_bytes()).hexdigest()
    if digest != records.get(wheel.name):
        raise SystemExit(f"wrong checksum for {wheel.name}")
    url = f"{base}/{wheel.name}#sha256={digest}"
    print(f'<a href="{escape(url)}">{escape(wheel.name)}</a><br>')
print("</html>")
