import base64
import hashlib
import json
import re
import shutil
import subprocess
import tarfile
import zipfile
from dataclasses import dataclass

from cryptography.hazmat.primitives.serialization import load_pem_public_key


@dataclass(frozen=True)
class Product:
    product: str
    platform: str
    channel: str
    repo: str
    tag_prefix: str
    title: str
    extension: str = "tar.gz"

    def tag(self, version):
        validate_version(version)
        return self.tag_prefix + version


def validate_version(version):
    if not re.fullmatch(r"(?:0|[1-9][0-9]*)(?:[.](?:0|[1-9][0-9]*)){2}", version):
        raise ValueError("Expected MAJOR.MINOR.PATCH")


def git(*args):
    return subprocess.check_output(["git", *args], text=True).strip()


def check_tag(repo, tag, commit):
    if git("status", "--porcelain") or git("rev-parse", "HEAD") != commit:
        raise ValueError("Publishing requires the clean commit used to build this release")
    if git("rev-parse", f"refs/tags/{tag}^{{commit}}") != commit:
        raise ValueError(f"HEAD must match {tag}")
    ref = f"refs/tags/{tag}"
    output = git(
        "ls-remote", "--exit-code", "--tags", f"https://github.com/{repo}.git", ref, ref + "^{}"
    )
    refs = dict(line.split()[::-1] for line in output.splitlines())
    if refs.get(ref + "^{}", refs.get(ref)) != commit:
        raise ValueError(f"Push the matching {tag} to {repo} first")


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def stage(product, version, feed, key, dest):
    validate_version(version)
    if product.extension not in ("zip", "tar.gz"):
        raise ValueError("Unsupported archive type")
    name = version + "-full." + product.extension
    manifest = feed / "v1/updates.json"
    archive = feed / "v1" / name
    if archive.is_symlink() or manifest.is_symlink():
        raise ValueError("Expected regular release assets")
    dest.mkdir(parents=True, exist_ok=True)
    bundle = dest / name
    index = dest / "updates.json"
    shutil.copyfile(archive, bundle)
    shutil.copyfile(manifest, index)
    response = json.loads(index.read_bytes())
    data = response["data"]
    (step,) = data["steps"]
    checksum = digest(bundle)
    signed = json.loads(step["manifest"])
    if not (
        response["ok"] is True
        and data["product"] == product.product
        and data["platform"] == product.platform
        and data["channel"] == product.channel
        and data["latest"] == version
        and step["kind"] == "full"
        and step["download"] == name
        and step["sizeBytes"] == bundle.stat().st_size
        and step["version"] == signed["version"] == version
        and step["sha256"] == signed["sha256"] == checksum
    ):
        raise ValueError("Feed does not match the requested product release")
    load_pem_public_key(key.read_bytes()).verify(
        base64.b64decode(signed["signature"], validate=True), checksum.encode()
    )
    if product.extension == "zip":
        with zipfile.ZipFile(bundle) as archive_zip:
            members = [m for m in archive_zip.infolist() if m.filename in ("VERSION", "./VERSION")]
            if len(members) != 1 or members[0].file_size > 128:
                raise ValueError("Missing or ambiguous archive version")
            if archive_zip.read(members[0]).decode().strip() != version:
                raise ValueError("Archive version mismatch")
    else:
        check_tar_version(bundle, version)
    sums = dest / "SHA256SUMS"
    sums.write_text(f"{checksum}  {name}\n{digest(index)}  updates.json\n")
    return bundle, index, sums


def check_tar_version(bundle, version):
    with tarfile.open(bundle) as tar:
        versions = [m for m in tar if m.name in ("VERSION", "./VERSION")]
        if len(versions) != 1 or not versions[0].isfile() or versions[0].size > 128:
            raise ValueError("Missing or ambiguous archive version")
        if tar.extractfile(versions[0]).read().decode().strip() != version:
            raise ValueError("Archive version mismatch")


def github_release(product, version, assets):
    tag = product.tag(version)
    subprocess.run(
        [
            "gh",
            "release",
            "create",
            tag,
            "--repo",
            product.repo,
            "--verify-tag",
            "--latest=false",
            "--title",
            f"{product.title} {version}",
            "--notes",
            f"Signed {product.platform} update. Verify with shasum -a 256 -c SHA256SUMS. "
            f"Place {assets[0].name} and updates.json together in feed/v1/ for USB installation.",
            *assets,
        ],
        check=True,
    )
