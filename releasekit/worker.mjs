// The device-update engine reads the static v1 format. Keep the signed manifest unchanged.
export default {
  async fetch(request, env) {
    const missing = () => new Response(null, { status: 404 });
    if (!["GET", "HEAD"].includes(request.method)) return new Response(null, { status: 405 });
    const path = new URL(request.url).pathname;
    const match = path.match(/^\/candidate\/([a-f0-9]{48})\/v1\//);
    const prefix = match ? match[0] : "/v1/";
    if (!path.startsWith(prefix)) return missing();
    const file = path.slice(prefix.length);
    const head = request.method === "HEAD";
    const candidate =
      match &&
      (await env.DB.prepare(
        "SELECT file,feed,object_key,bytes FROM candidates WHERE token = ? AND expires > unixepoch()",
      )
        .bind(match[1])
        .first());
    if (match && !candidate) return missing();
    if (file === "updates.json") {
      const row =
        candidate ||
        (await env.DB.prepare("SELECT feed FROM releases ORDER BY major DESC, minor DESC, patch DESC LIMIT 1").first());
      if (!row && head)
        return new Response(null, {
          headers: { "Content-Type": "application/json", "Cache-Control": "no-store" },
        });
      if (!row)
        return Response.json(
          {
            ok: true,
            data: {
              product: env.PRODUCT,
              platform: env.PLATFORM,
              channel: env.CHANNEL,
              current: "",
              latest: "",
              steps: [],
            },
          },
          { headers: { "Cache-Control": "no-store" } },
        );
      return new Response(head ? null : row.feed, {
        headers: { "Content-Type": "application/json", "Cache-Control": "no-store" },
      });
    }
    if (!/^\d+\.\d+\.\d+-full\.(?:tar\.gz|zip)$/.test(file)) return missing();
    const row =
      candidate || (await env.DB.prepare("SELECT object_key, bytes FROM releases WHERE file = ?").bind(file).first());
    if (!row || (candidate && candidate.file !== file)) return missing();
    const object = head ? await env.BUNDLES.head(row.object_key) : await env.BUNDLES.get(row.object_key);
    if (!object || object.size !== row.bytes) return missing();
    return new Response(head ? null : object.body, {
      headers: {
        "Content-Type": "application/octet-stream",
        "Content-Length": String(object.size),
        "Cache-Control": "private, no-store",
        ETag: object.httpEtag,
      },
    });
  },
};
