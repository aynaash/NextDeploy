// @ts-check
// In-memory fake of the R2 bucket surface runtime_src uses (get/head with
// range, writeHttpMetadata, httpEtag). The bodies are real workerd
// ReadableStreams, so the runtime's Response plumbing runs for real.

/**
 * @param {Record<string, { body: string | Uint8Array, contentType?: string }>} objects
 */
export function fakeR2(objects) {
  const enc = new TextEncoder();
  /** @type {string[]} */
  const gets = [];
  /** @param {string} key */
  const bytesOf = (key) => {
    const o = objects[key];
    if (!o) return null;
    return typeof o.body === "string" ? enc.encode(o.body) : o.body;
  };
  return {
    gets,
    /** @param {string} key */
    async head(key) {
      const b = bytesOf(key);
      return b ? { size: b.byteLength } : null;
    },
    /**
     * @param {string} key
     * @param {{ range?: { offset: number, length: number } }} [opts]
     */
    async get(key, opts) {
      gets.push(key);
      const all = bytesOf(key);
      if (!all) return null;
      const b = opts?.range ? all.slice(opts.range.offset, opts.range.offset + opts.range.length) : all;
      const ct = objects[key]?.contentType;
      return {
        body: new Response(b).body,
        size: all.byteLength,
        httpEtag: `"etag-${key}"`,
        /** @param {Headers} h */
        writeHttpMetadata(h) {
          if (ct) h.set("content-type", ct);
        },
      };
    },
  };
}
