#!/usr/bin/env python3
"""Makes the files that package managers want from the programs in dist/.

    packaging/packages.py VERSION

It writes dist/npm, dist/wheels and dist/homebrew.
"""
import base64
import hashlib
import json
import pathlib
import shutil
import sys
import zipfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
DIST = ROOT / "dist"
HOME = "https://github.com/Lab86-io/axs"
WHAT = "Remote shell for people and agents that survives a lost connection"
VERSION = sys.argv[1]
FILES = f"{HOME}/releases/download/v{VERSION}"
SYSTEMS = ["darwin-arm64", "darwin-amd64", "linux-arm64", "linux-amd64", "windows-arm64", "windows-amd64"]


def program(system):
    return DIST / f"axs-{system}{'.exe' if system.startswith('windows') else ''}"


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
        d = out / f"axs-shell-{s}"
        (d / "bin").mkdir(parents=True)
        shutil.copy(program(s), d / "bin" / ("axs.exe" if os == "windows" else "axs"))
        (d / "bin").joinpath("axs.exe" if os == "windows" else "axs").chmod(0o755)
        write(d / "package.json", {
            "name": d.name, **about, "description": f"The axs program for {s}. Install axs-shell instead.",
            "os": ["win32" if os == "windows" else os], "cpu": ["x64" if cpu == "amd64" else cpu],
            "files": ["bin"], "preferUnplugged": True,
        })
        (d / "README.md").write_text(f"The program that [axs-shell](https://www.npmjs.com/package/axs-shell) runs on {s}.\n")
        shutil.copy(ROOT / "LICENSE", d)
    d = out / "axs-shell"
    d.mkdir()
    write(d / "package.json", {
        "name": "axs-shell", **about,
        "keywords": ["ssh", "shell", "terminal", "remote", "quic", "mcp", "agent"],
        "bin": {"axs": "axs.js"}, "files": ["axs.js"], "engines": {"node": ">=18"},
        "optionalDependencies": {f"axs-shell-{s}": VERSION for s in SYSTEMS},
    })
    for f in ["axs.js", "README.md"]:
        shutil.copy(ROOT / "packaging/npm" / f, d)
    (d / "axs.js").chmod(0o755)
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
    readme = readme.replace("npm install -g axs-shell", "uv tool install axs-shell    # or: pipx install axs-shell")
    readme = readme.replace("npx -y axs-shell mcp", "uvx --from axs-shell axs mcp")
    readme = "\n".join(l for l in readme.split("\n") if not l.startswith("npm starts"))
    stem = f"axs_shell-{VERSION}"
    for s in SYSTEMS:
        exe = program(s)
        info = f"{stem}.dist-info"
        files = {
            f"{stem}.data/scripts/axs{exe.suffix if exe.suffix == '.exe' else ''}": exe.read_bytes(),
            f"{info}/METADATA": (
                f"Metadata-Version: 2.4\nName: axs-shell\nVersion: {VERSION}\nSummary: {WHAT}\nLicense-Expression: MIT\nLicense-File: LICENSE\n"
                f"Project-URL: Homepage, {HOME}\nRequires-Python: >=3.8\nDescription-Content-Type: text/markdown\n\n{readme}").encode(),
            f"{info}/WHEEL": ("Wheel-Version: 1.0\nGenerator: axs\nRoot-Is-Purelib: false\n" + "".join(f"Tag: py3-none-{t}\n" for t in TAGS[s])).encode(),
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
            lines += [f"    on_{cpu} do", f'      url "{FILES}/axs-{s}"', f'      sha256 "{sha(program(s).read_bytes())}"', "    end"]
        lines += ["  end", ""]
    (fresh("homebrew") / "axs.rb").write_text(f'''class Axs < Formula
  desc "{WHAT}"
  homepage "{HOME}"
  version "{VERSION}"
  license "MIT"

{chr(10).join(lines)}
  def install
    bin.install Dir["axs-*"].first => "axs"
    chmod 0755, bin/"axs"
    generate_completions_from_executable(bin/"axs", "completion", shells: [:bash, :zsh, :fish])
  end

  def caveats
    <<~EOS
      To let another machine connect to this one:
        axs pair
      After an upgrade, this restarts the server and ends its open terminals:
        axs service install
    EOS
  end

  test do
    assert_match version.to_s, shell_output("#{{bin}}/axs version")
  end
end
''')


for make in [npm, wheels, homebrew]:
    make()
