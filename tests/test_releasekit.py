import base64
import io
import json
import sqlite3
import tarfile
import tempfile
import unittest
import zipfile
from dataclasses import replace
from pathlib import Path
from unittest.mock import patch

from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

from releasekit import artifacts, catalog, sources


class Releases(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.feed = self.root / "v1"
        self.feed.mkdir()
        self.target = artifacts.Product(
            "reader", "linux-amd64", "beta", "example/app", "reader-v", "Reader"
        )
        self.signer = Ed25519PrivateKey.generate()
        self.key = self.root / "public.pem"
        self.key.write_bytes(
            self.signer.public_key().public_bytes(Encoding.PEM, PublicFormat.SubjectPublicKeyInfo)
        )

    def build(self, version="1.0.0", embedded=None):
        path = self.feed / (version + "-full." + self.target.extension)
        data = (embedded or version).encode()
        if self.target.extension == "zip":
            with zipfile.ZipFile(path, "w") as archive:
                archive.writestr("VERSION", data)
        else:
            with tarfile.open(path, "w:gz") as archive:
                info = tarfile.TarInfo("./VERSION")
                info.size = len(data)
                archive.addfile(info, io.BytesIO(data))
        sha = artifacts.digest(path)
        sig = base64.b64encode(self.signer.sign(sha.encode())).decode()
        step = dict(
            kind="full",
            version=version,
            download=path.name,
            sizeBytes=path.stat().st_size,
            sha256=sha,
            manifest=json.dumps(dict(version=version, sha256=sha, signature=sig)),
        )
        feed = dict(
            product="reader", platform="linux-amd64", channel="beta", latest=version, steps=[step]
        )
        index = self.feed / "updates.json"
        index.write_text(json.dumps(dict(ok=True, data=feed)))
        return index

    def stage(self, **kw):
        return artifacts.stage(
            replace(self.target, **kw), "1.0.0", self.root, self.key, self.root / "out"
        )

    def test_archives(self):
        for ext in ("zip", "tar.gz"):
            self.target = replace(self.target, extension=ext)
            self.build()
            files = self.stage()
            self.assertEqual(files[0].name, f"1.0.0-full.{ext}")
            self.assertEqual(len(files[2].read_text().splitlines()), 2)
            self.build(embedded="0.9.9")
            with self.assertRaises(ValueError):
                self.stage()

    def test_identity_and_trust(self):
        self.build()
        for field in ("product", "channel", "platform"):
            with self.assertRaises(ValueError):
                self.stage(**{field: "other"})
        self.signer = Ed25519PrivateKey.generate()
        self.build()
        with self.assertRaises(InvalidSignature):
            self.stage()

    def test_candidates_and_monotonic_promotion(self):
        db = sqlite3.connect(":memory:")
        self.addCleanup(db.close)
        db.executescript(Path(catalog.__file__).with_name("schema.sql").read_text())
        db.executescript(catalog.statement(self.build(), "key", "token"))
        self.assertEqual(db.execute("SELECT count(*) FROM releases").fetchone(), (0,))
        for version in ("1.9.0", "1.10.0"):
            db.executescript(catalog.statement(self.build(version), version))
        with self.assertRaises(sqlite3.IntegrityError):
            db.executescript(catalog.statement(self.build("1.9.1"), "older"))

    def test_tag_and_asset_allowlist(self):
        self.build()
        with patch("subprocess.run") as run:
            artifacts.github_release(self.target, "1.0.0", self.stage())
            command = run.call_args.args[0]
            self.assertIn("reader-v1.0.0", command)
            self.assertIn("--verify-tag", command)
            self.assertEqual(
                [p.name for p in command[-3:]], ["1.0.0-full.tar.gz", "updates.json", "SHA256SUMS"]
            )

    def test_debug_source(self):
        config = sources.SourceArchive(
            "/projects/org/reader", "reader", "source.json", frozenset({"main.py"}), frozenset()
        )
        (self.root / "main.py").write_text("test")
        (self.root / "main.so.debug").touch()
        self.assertEqual(json.loads(config.archive(self.root)), {"main.py": "test"})
        with self.assertRaises(ValueError):
            config.endpoint("other@1.0.0")
