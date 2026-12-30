import assert from "node:assert/strict";
import test from "node:test";
import worker from "../releasekit/worker.mjs";

const token = "a".repeat(48);
const preview = "/candidate/" + token + "/v1/";
function client(release, candidate) {
  const env = {
    PRODUCT: "reader",
    CHANNEL: "beta",
    PLATFORM: "linux",
    DB: {
      prepare(sql) {
        return {
          bind(value) {
            this.value = value;
            return this;
          },
          async first() {
            if (sql.includes("FROM candidates")) {
              assert.match(sql, /expires > unixepoch/);
              return this.value === token ? candidate : null;
            }
            return this.value && this.value !== release?.file ? null : release;
          },
        };
      },
    },
    BUNDLES: {
      async get(key) {
        assert.equal(key, "blob");
        return { size: 3, body: "abc", httpEtag: '"etag"' };
      },
      async head(key) {
        return this.get(key);
      },
    },
  };
  return (path, method = "GET") => worker.fetch(new Request("https://example.org" + path, { method }), env);
}

test("empty feed identifies the product and HEAD has no body", async () => {
  const get = client();
  const path = "/v1/updates.json";
  assert.deepEqual((await (await get(path)).json()).data, {
    product: "reader",
    channel: "beta",
    platform: "linux",
    current: "",
    latest: "",
    steps: [],
  });
  assert.equal((await get(path, "HEAD")).body, null);
  assert.equal((await get(path, "POST")).status, 405);
});

for (const ext of ["zip", "tar.gz"]) {
  test("isolates candidate and published " + ext, async () => {
    const stable = { file: "1.0.0-full." + ext, object_key: "blob", bytes: 3, feed: "stable" };
    const next = { ...stable, file: "2.0.0-full." + ext, feed: "next" };
    const get = client(stable, next);
    assert.equal(await (await get("/v1/updates.json")).text(), "stable");
    assert.equal(await (await get(preview + "updates.json")).text(), "next");
    assert.equal(await (await get(preview + next.file)).text(), "abc");
    assert.equal((await get("/v1/" + stable.file, "HEAD")).headers.get("content-length"), "3");
    assert.equal((await get("/v1/" + next.file)).status, 404);
    assert.equal((await get(preview + stable.file)).status, 404);
    assert.equal((await client(stable)(preview + "updates.json")).status, 404);
    assert.equal((await client({ ...stable, bytes: 4 })("/v1/" + stable.file)).status, 404);
  });
}
