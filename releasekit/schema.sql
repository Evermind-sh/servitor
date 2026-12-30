CREATE TABLE IF NOT EXISTS releases (
 file TEXT PRIMARY KEY,
 major INTEGER NOT NULL, minor INTEGER NOT NULL, patch INTEGER NOT NULL,
 object_key TEXT NOT NULL UNIQUE, bytes INTEGER NOT NULL,
 feed TEXT NOT NULL CHECK(json_valid(feed)),
 UNIQUE (major, minor, patch)
);

CREATE TABLE IF NOT EXISTS candidates (
 token TEXT PRIMARY KEY, file TEXT NOT NULL, object_key TEXT NOT NULL,
 bytes INTEGER NOT NULL, feed TEXT NOT NULL CHECK(json_valid(feed)),
 expires INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS increasing_releases BEFORE INSERT ON releases
WHEN EXISTS (SELECT 1 FROM releases WHERE (major,minor,patch) >= (NEW.major,NEW.minor,NEW.patch))
BEGIN
 SELECT RAISE(ABORT, 'A release must be newer than the current stable version');
END;
