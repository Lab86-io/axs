"""Release downloads that work without an account on a package registry."""
import io
import json
import tarfile
import zipfile


def node(dist, programs):
    """One self-contained npm tarball. No install scripts or dependency downloads."""
    root = dist / "npm" / "access-shell"
    metadata = json.loads((root / "package.json").read_text())
    del metadata["optionalDependencies"]
    metadata["files"].append("bin")
    with tarfile.open(dist / "access-shell.tgz", "w:gz") as tar:
        def add(name, data, mode=0o644):
            info = tarfile.TarInfo("package/" + name)
            info.mode, info.size = mode, len(data)
            tar.addfile(info, io.BytesIO(data))

        add("package.json", json.dumps(metadata, indent=2).encode())
        add("LICENSE", (root / "LICENSE").read_bytes())
        add("README.md", (root / "README.md").read_bytes())
        add("access.js", (root / "access.js").read_bytes(), 0o755)
        for exe in programs:
            add("bin/" + exe.name, exe.read_bytes(), 0o755)


def winget(dist, version, files, hashes):
    """Provide a locally installable manifest, including hashes for both Windows builds."""
    package = "Lab86.Access"
    manifests = {
        "version": ("", "DefaultLocale: en-US"),
        "defaultLocale": (".locale.en-US", """PackageLocale: en-US
Publisher: Lab86-io
PackageName: Access
License: MIT
PackageUrl: https://github.com/Lab86-io/access
ShortDescription: Remote shell for people and agents that survives a lost connection."""),
        "installer": (".installer", """InstallerType: portable
Commands:
- access
Installers:""" + "".join(f"""
- Architecture: {arch}
  InstallerUrl: {files}/{name}
  InstallerSha256: {hashes[name].upper()}""" for arch, name in (
            ("x64", "access-windows-amd64.exe"), ("arm64", "access-windows-arm64.exe")))),
    }
    with zipfile.ZipFile(dist / "access-winget.zip", "w", zipfile.ZIP_DEFLATED) as z:
        for kind, (suffix, body) in manifests.items():
            z.writestr(f"{package}{suffix}.yaml", f"""PackageIdentifier: {package}
PackageVersion: "{version}"
{body}
ManifestType: {kind}
ManifestVersion: 1.10.0
""")


def portable(dist, programs, docs):
    """Zip for Windows, tar.gz elsewhere. Each archive opens into a single folder."""
    for exe in programs:
        name = exe.stem
        entries = [(exe, "access" + exe.suffix)] + [(p, p.name) for p in docs]
        if exe.suffix == ".exe":
            with zipfile.ZipFile(dist / (name + ".zip"), "w", zipfile.ZIP_DEFLATED) as archive:
                for src, dst in entries:
                    archive.write(src, f"{name}/{dst}")
        else:
            with tarfile.open(dist / (name + ".tar.gz"), "w:gz") as archive:
                for src, dst in entries:
                    info = archive.gettarinfo(str(src), f"{name}/{dst}")
                    info.uid = info.gid = 0
                    info.uname = info.gname = ""
                    info.mode = 0o755 if src == exe else 0o644
                    with src.open("rb") as f:
                        archive.addfile(info, f)


def dockerfile(dist, files, hashes):
    """A Docker build with no source checkout or GitHub registry login."""
    stages = []
    for cpu in ("amd64", "arm64"):
        name = f"access-linux-{cpu}"
        stages.append(f"FROM alpine:3 AS client-{cpu}\n"
                      f"ADD --chmod=755 --checksum=sha256:{hashes[name]} {files}/{name} /usr/local/bin/access\n")
    (dist / "access-container.Dockerfile").write_text(
        "\n".join(stages) + '\nFROM client-${TARGETARCH}\nENTRYPOINT ["access"]\nEXPOSE 7422/udp 7422/tcp\n')
