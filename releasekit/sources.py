"""Archive only the compiled first-party Python sources on their Sentry release."""

import hashlib
import json
import re
import subprocess
from dataclasses import dataclass
from pathlib import Path
from uuid import uuid4


@dataclass(frozen=True)
class SourceArchive:
    project: str
    prefix: str
    name: str
    entrypoints: frozenset[str]
    native: frozenset[str]
    root: Path = Path("dist/debug")

    def api(self, path, *args, body=None):
        return subprocess.run(
            ["sentry", "api", self.project + path, *args],
            input=body,
            stdout=subprocess.PIPE,
            check=True,
        ).stdout

    def endpoint(self, release):
        if not re.fullmatch(re.escape(self.prefix) + r"@\d+\.\d+\.\d+", release):
            raise ValueError("Invalid release")
        return f"/releases/{release}/files/"

    def find(self, release):
        files = json.loads(self.api(self.endpoint(release)))
        return next((f for f in files if f["name"] == self.name), None)

    def archive(self, folder):
        files = {}
        for path in sorted(folder.glob("*.py")):
            if path.is_symlink() or not path.with_suffix(".so.debug").is_file():
                raise ValueError(f"Unexpected source {path}")
            files[path.name] = path.read_text()
        if not self.entrypoints <= files.keys():
            raise ValueError("Missing Python entry point")
        expected = {
            p.name.removesuffix(".so.debug") + ".py"
            for p in folder.glob("*.so.debug")
            if p.name not in self.native
        }
        if files.keys() != expected:
            raise ValueError("Incomplete Python source snapshot")
        return json.dumps(files, sort_keys=True, separators=(",", ":")).encode()

    def upload(self, version):
        release = self.prefix + "@" + version
        path = self.endpoint(release)
        data = self.archive(self.root / version)
        existing = self.find(release)
        if not existing:
            boundary = uuid4().hex
            body = (
                (
                    f'--{boundary}\r\nContent-Disposition: form-data; name="name"\r\n\r\n'
                    f"{self.name}\r\n"
                    f"--{boundary}\r\n"
                    f'Content-Disposition: form-data; name="file"; filename="{self.name}"\r\n'
                    "Content-Type: application/json\r\n\r\n"
                ).encode()
                + data
                + f"\r\n--{boundary}--\r\n".encode()
            )
            self.api(
                path,
                "-X",
                "POST",
                "-H",
                f"Content-Type:multipart/form-data; boundary={boundary}",
                "--input",
                "-",
                body=body,
            )
            existing = self.find(release)
        if not existing or existing["sha1"] != hashlib.sha1(data).hexdigest():
            raise ValueError("Sentry source artifact missing or different from this build")
        if self.download(release, existing) != json.loads(data):
            raise ValueError("Sentry source download failed verification")
        print(f"Verified {release} Python sources on Sentry")

    def download(self, release, artifact):
        file_id = int(artifact["id"])
        return json.loads(self.api(f"{self.endpoint(release)}{file_id}/?download=1"))

    def show(self, event_id):
        if not re.fullmatch("[0-9a-f]{32}", event_id):
            raise ValueError("Expected a Sentry event ID")
        event = json.loads(self.api(f"/events/{event_id}/"))
        release = event["release"]["version"]
        artifact = self.find(release)
        if not artifact:
            raise ValueError(f"No private source archive for {release}")
        sources = self.download(release, artifact)
        print(release)
        for frame in frames(event):
            for text in context(frame, sources):
                print(text)


def frames(event):
    for entry in event["entries"]:
        if entry["type"] == "exception":
            for value in entry["data"]["values"]:
                yield from (value.get("stacktrace") or {}).get("frames", [])


def context(frame, sources):
    filename = frame.get("filename")
    line = frame.get("lineNo")
    if not frame.get("inApp") or filename not in sources or not isinstance(line, int):
        return
    lines = sources[filename].splitlines()
    if not 1 <= line <= len(lines):
        return
    yield f"{filename}:{line} in {frame.get('function')}"
    for n in range(max(1, line - 5), min(len(lines), line + 5) + 1):
        yield f"{'>' if n == line else ' '} {n:4d} {lines[n - 1]}"
