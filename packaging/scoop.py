#!/usr/bin/env python3
"""Prints the Scoop manifest for a release: packaging/scoop.py VERSION FOLDER_WITH_PROGRAMS"""
import hashlib
import json
import pathlib
import sys

version, folder = sys.argv[1], pathlib.Path(sys.argv[2])
files = f"https://github.com/Lab86-io/access/releases/download/v{version}"


def build(chip):
    name = f"access-windows-{chip}.exe"
    return {"url": f"{files}/{name}#/access.exe", "hash": hashlib.sha256((folder / name).read_bytes()).hexdigest()}


print(json.dumps({
    "version": version,
    "description": "Remote shell for people and agents that survives a lost connection",
    "homepage": "https://github.com/Lab86-io/access",
    "license": "MIT",
    "architecture": {"64bit": build("amd64"), "arm64": build("arm64")},
    "bin": "access.exe",
}, indent=2))
