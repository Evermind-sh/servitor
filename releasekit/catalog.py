"""Generate one immutable D1 row from a verified update feed."""

import json
import sys
from pathlib import Path


def statement(path, key, token=None):
    data = json.loads(path.read_text())
    major, minor, patch = map(int, data["data"]["latest"].split("."))
    (step,) = data["data"]["steps"]

    def quote(value):
        return "'" + value.replace("'", "''") + "'"

    if token:
        return (
            "DELETE FROM candidates WHERE expires <= unixepoch();\n"
            "INSERT INTO candidates(token,file,object_key,bytes,feed,expires) VALUES("
            f"{quote(token)},{quote(step['download'])},{quote(key)},"
            f"{int(step['sizeBytes'])},{quote(json.dumps(data))},unixepoch()+3600);"
        )
    return (
        "INSERT INTO releases(file,major,minor,patch,object_key,bytes,feed) VALUES("
        f"{quote(step['download'])},{major},{minor},{patch},{quote(key)},"
        f"{int(step['sizeBytes'])},{quote(json.dumps(data))});"
    )


if __name__ == "__main__":
    print(statement(Path(sys.argv[1]), *sys.argv[2:]))
