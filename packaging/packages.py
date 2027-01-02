#!/usr/bin/env python3
"""Makes the files that package managers want from the programs in dist/.

    packaging/packages.py VERSION

It writes registry packages, portable downloads and installation manifests.
"""
import base64
import hashlib
import json
import pathlib
import shutil
import sys
import zipfile

import downloads

ROOT = pathlib.Path(__file__).resolve().parent.parent
DIST = ROOT / "dist"
HOME = "https://github.com/Lab86-io/access"
WHAT = "Remote shell for people and agents that survives a lost connection"
VERSION = sys.argv[1]
FILES = f"{HOME}/releases/download/v{VERSION}"
SYSTEMS = ["darwin-arm64", "darwin-amd64", "linux-arm64", "linux-amd64", "windows-arm64", "windows-amd64"]


def program(system):
    return DIST / f"access-{system}{'.exe' if system.startswith('windows') else ''}"


def sha(b):
    return hashlib.sha256(b).hexdigest()


def fresh(name):
    d = DIST / name
    shutil.rmtree(d, ignore_errors=True)
    d.mkdir(parents=True)
    return d


def npm():
    """One small package for people to install, and one with the program for each system."""
    out = fresh("npm")
    about = {
        "version": VERSION, "description": WHAT, "license": "MIT", "homepage": HOME + "#readme",
        "repository": {"type": "git", "url": f"git+{HOME}.git"}, "bugs": HOME + "/issues",
    }
    for s in SYSTEMS:
        os, cpu = s.split("-")
        d = out / f"access-shell-{s}"
        (d / "bin").mkdir(parents=True)
        shutil.copy(program(s), d / "bin" / ("access.exe" if os == "windows" else "access"))
        (d / "bin").joinpath("access.exe" if os == "windows" else "access").chmod(0o755)
        write(d / "package.json", {
            "name": d.name, **about, "description": f"The access program for {s}. Install access-shell instead.",
            "os": ["win32" if os == "windows" else os], "cpu": ["x64" if cpu == "amd64" else cpu],
            "files": ["bin"], "preferUnplugged": True,
        })
        (d / "README.md").write_text(f"The program that [access-shell](https://www.npmjs.com/package/access-shell) runs on {s}.\n")
        shutil.copy(ROOT / "LICENSE", d)
    d = out / "access-shell"
    d.mkdir()
    write(d / "package.json", {
        "name": "access-shell", **about,
        "keywords": ["ssh", "shell", "terminal", "remote", "quic", "mcp", "agent"],
        "bin": {"access": "access.js"}, "files": ["access.js"], "engines": {"node": ">=18"},
        "optionalDependencies": {f"access-shell-{s}": VERSION for s in SYSTEMS},
    })
    for f in ["access.js", "README.md"]:
        shutil.copy(ROOT / "packaging/npm" / f, d)
    (d / "access.js").chmod(0o755)
    shutil.copy(ROOT / "LICENSE", d)


def write(path, v):
    path.write_text(json.dumps(v, indent=2) + "\n")


TAGS = {
    "darwin-arm64": ["macosx_13_0_arm64"], "darwin-amd64": ["macosx_13_0_x86_64"],
    "linux-arm64": ["manylinux2014_aarch64", "manylinux_2_17_aarch64", "musllinux_1_1_aarch64"],
    "linux-amd64": ["manylinux2014_x86_64", "manylinux_2_17_x86_64", "musllinux_1_1_x86_64"],
    "windows-arm64": ["win_arm64"], "windows-amd64": ["win_amd64"],
}


def wheels():
    """Python packages that hold only the program, for uv and pipx."""
    out = fresh("wheels")
    readme = (ROOT / "packaging/npm/README.md").read_text()
    readme = readme.replace("npm install -g access-shell", "uv tool install access-shell    # or: pipx install access-shell")
    readme = readme.replace("npx -y access-shell mcp", "uvx --from access-shell access mcp")
    readme = "\n".join(l for l in readme.split("\n") if not l.startswith("npm starts"))
    # A development wheel uses PEP 440 and cannot contain a hyphen in its version.
    version = VERSION.removesuffix("-dev") + ".dev0" if VERSION.endswith("-dev") else VERSION
    stem = f"access_shell-{version}"
    for s in SYSTEMS:
        exe = program(s)
        info = f"{stem}.dist-info"
        files = {
            f"{stem}.data/scripts/access{exe.suffix if exe.suffix == '.exe' else ''}": exe.read_bytes(),
            f"{info}/METADATA": (
                f"Metadata-Version: 2.4\nName: access-shell\nVersion: {version}\nSummary: {WHAT}\nLicense-Expression: MIT\nLicense-File: LICENSE\n"
                f"Project-URL: Homepage, {HOME}\nRequires-Python: >=3.8\nDescription-Content-Type: text/markdown\n\n{readme}").encode(),
            f"{info}/WHEEL": ("Wheel-Version: 1.0\nGenerator: access\nRoot-Is-Purelib: false\n" + "".join(f"Tag: py3-none-{t}\n" for t in TAGS[s])).encode(),
            f"{info}/licenses/LICENSE": (ROOT / "LICENSE").read_bytes(),
        }
        record = "".join(f"{n},sha256={base64.urlsafe_b64encode(hashlib.sha256(b).digest()).rstrip(b'=').decode()},{len(b)}\n" for n, b in files.items())
        files[f"{info}/RECORD"] = (record + f"{info}/RECORD,,\n").encode()
        with zipfile.ZipFile(out / f"{stem}-py3-none-{'.'.join(TAGS[s])}.whl", "w", zipfile.ZIP_DEFLATED) as z:
            for n, b in files.items():
                i = zipfile.ZipInfo(n, (2026, 1, 1, 0, 0, 0))
                i.compress_type = zipfile.ZIP_DEFLATED
                i.external_attr = (0o100755 if "/scripts/" in n else 0o100644) << 16
                z.writestr(i, b)


def homebrew():
    lines = []
    for os in ["macos", "linux"]:
        lines.append(f"  on_{os} do")
        for cpu, chip in [("arm", "arm64"), ("intel", "amd64")]:
            s = f"{'darwin' if os == 'macos' else 'linux'}-{chip}"
            lines += [f"    on_{cpu} do", f'      url "{FILES}/access-{s}"', f'      sha256 "{sha(program(s).read_bytes())}"', "    end"]
        lines += ["  end", ""]
    (fresh("homebrew") / "access.rb").write_text(f'''class Access < Formula
  desc "{WHAT}"
  homepage "{HOME}"
  version "{VERSION}"
  license "MIT"

{chr(10).join(lines)}
  def install
    bin.install Dir["access-*"].first => "access"
    chmod 0755, bin/"access"
    generate_completions_from_executable(bin/"access", "completion")
  end

  def caveats
    <<~EOS
      To let another machine connect to this one:
        access pair
      After an upgrade, this restarts the server and ends its open terminals:
        access service install
    EOS
  end

  test do
    assert_match version.to_s, shell_output("#{{bin}}/access version")
  end
end
''')


for make in [npm, wheels, homebrew]:
    make()


programs = [program(s) for s in SYSTEMS]
downloads.node(DIST, programs)
downloads.portable(DIST, programs, [ROOT / "LICENSE", ROOT / "README.md", ROOT / "INSTALL.md", ROOT / "cmd/access/skill.md"])
downloads.winget(DIST, VERSION, FILES, {p.name: sha(p.read_bytes()) for p in programs if p.suffix == ".exe"})
