/**
 * MLTD translated-asset gateway (Cloudflare Worker).
 *
 * Serves the newest published translation release and forwards everything else
 * to the official Japanese CDN, so a client that points its asset base at this
 * host keeps working for paths the overlay does not cover.
 *
 * The compiled table maps client paths to immutable R2 content addresses.
 * Upload/checksum verification precedes committing a release manifest and
 * deploying its table. Cache keys contain only the bucket and digest, so a
 * shared artifact is reused across translations, asset versions and deploys.
 * R2 failures fall through to the official CDN, without caching the fallback
 * under a translated digest.
 */

import index from './index.json';

const NAMESPACES = new Set(['assets', 'generated-assets', 'cn']);
const DEFAULT_OFFICIAL_BASE = 'https://td-assets.bn765.com';
const DEFAULT_ASSET_PREFIX = 'production/2018/Android/';

/**
 * Normalize either compact Schema v2 (`paths`, `digests`, `pack_list`) or legacy
 * Schema v1 (`objects`, `sizes`, `packs`, `pack_sizes`) once at isolate startup.
 * On v2 the imported tables are used directly without cloning into four Maps.
 */
function initTable(raw) {
  const assetPrefix = String(raw.asset_prefix || DEFAULT_ASSET_PREFIX);
  const meta = {
    assetVersion: String(raw.asset_version || ''),
    sourceCommit: String(raw.source_commit || ''),
    repository: raw.repository,
    runtimeKeys: raw.runtime_keys,
    logicalKeys: raw.logical_keys,
    totalBytes: raw.total_bytes,
    builtAt: raw.built_at,
    build: String(raw.source_commit || '').slice(0, 12),
    assetPrefix,
  };
  if (raw.schema_version === 2 && raw.paths && Array.isArray(raw.digests)) {
    return {
      meta,
      paths: raw.paths,
      digests: raw.digests,
      packList: Array.isArray(raw.pack_list) ? raw.pack_list : [],
      pathCount: Object.keys(raw.paths).length,
    };
  }
  const sizes = raw.sizes || {};
  const packs = raw.packs || {};
  const packSizes = raw.pack_sizes || {};
  const packList = [];
  const packIds = new Map();
  for (const [packDigest, packSize] of Object.entries(packSizes)) {
    packIds.set(packDigest, packList.length);
    packList.push([packDigest, packSize]);
  }
  const digests = [];
  const digestIds = new Map();
  const paths = Object.create(null);
  let pathCount = 0;
  for (const [fullPath, digest] of Object.entries(raw.objects || {})) {
    if (!fullPath.startsWith(assetPrefix)) continue;
    let id = digestIds.get(digest);
    if (id === undefined) {
      id = digests.length;
      digestIds.set(digest, id);
      const size = sizes[digest];
      const pin = packs[digest];
      if (Array.isArray(pin) && pin.length === 2 && packIds.has(pin[0])) {
        digests.push([digest, size, packIds.get(pin[0]), pin[1]]);
      } else {
        digests.push([digest, size]);
      }
    }
    paths[fullPath.slice(assetPrefix.length)] = id;
    pathCount++;
  }
  return { meta, paths, digests, packList, pathCount };
}

const TABLE = initTable(index);
const ASSET_PREFIX = TABLE.meta.assetPrefix;
const ASSET_VERSION = TABLE.meta.assetVersion;
const PATHS = TABLE.paths;
const DIGESTS = TABLE.digests;
const PACK_LIST = TABLE.packList;
const PATH_COUNT = TABLE.pathCount;
const BUILD = TABLE.meta.build;
const PACK_INFLIGHT = new Map();
// Bounded in-isolate LRU avoids re-reading & copying full 1 MiB packs from the
// Cache API on every small-object burst inside the same isolate.
const PACK_MEM_CACHE = new Map();
const PACK_MEM_MAX_ENTRIES = 8;
// The cache address is stable across versions/deploys. Only the content hash
// changes; immutable objects are never overwritten in the private bucket.
const OBJECT_BASE = 'https://mltd-localized-assets.invalid/objects/sha256';
// The object address pins its bytes, so a cached copy cannot go stale.
const OBJECT_CACHE_SECONDS = 31536000;
// Cold byte-range misses below this bound read/cache the whole immutable
// object once; later ranges use its edge cache without extra R2 GetObject.
// Large media assets continue streaming only the requested bytes.
const RANGED_FULL_CACHE_MAX_BYTES = 2 * 1024 * 1024;
// The *client-facing* URL is not pinned: the same asset version can be
// republished with new translations (that happened on 2026-10-11, 491 lyric
// bundles changed under an unchanged version number).  So a client that caches
// by URL must ask again every time.  Asking is cheap -- the ETag is the artifact
// hash, and a match is answered without touching the network or the store.
const CLIENT_CACHE_CONTROL = 'public, max-age=0, must-revalidate';

// Where the newest *published official* asset version is announced.  The feed is
// a JSON array of every version the game has ever shipped (`{version, updatedAt,
// indexName}`, oldest first, about 430 KiB) and there is no lighter endpoint: the
// documented API is `/version/assets` (the whole array) and
// `/version/assets/:version` (one entry, which would need the very version we
// are trying to discover).  So the array is read and the highest `version` wins.
const ASSET_VERSION_FEED = 'https://api.matsurihi.me/api/mltd/v2/version/assets';
// The feed answers "which version is newest", and a version stays newest for
// hours; a quarter of an hour of staleness costs nothing (the value is only
// consulted after the official CDN has already refused a request) and keeps a
// 430 KiB download off the request path.
const NEWEST_VERSION_TTL_SECONDS = 900;
const NEWEST_VERSION_CACHE_KEY = 'https://mltd-asset-gateway.invalid/newest-official-version';

// Per-isolate memo in front of the Cache API: while it is warm, recovery costs
// no lookup and no subrequest at all.
let newestVersionMemo = { version: '', expiresAt: 0 };

/** The Cache API is not guaranteed everywhere; a gateway without it still works. */
function objectCache() {
  try {
    return caches.default;
  } catch {
    return null;
  }
}

/** A version is only ever put in a URL, so it must look like the pinned one. */
function usableVersion(value) {
  return /^[0-9]{1,32}$/.test(String(value ?? '').trim());
}

// Per-request R2 GetObject attempts, not Worker HTTP request count.
// No client IP, resource path, user agent, digest or request ID is logged.
export default {
  async fetch(request, env, ctx) {
    const url = new URL(request.url);
    const meter = {packGets: 0, objectGets: 0, sharedPack: false};
    let response;
    try {
      response = await gatewayFetch(request, url, env, ctx, meter);
      return response;
    } finally {
      // Only 5% of Workers requests are persisted by platform sampling.
      if (env?.GATEWAY_METRICS_ENABLED === 'true' && url.pathname !== '/healthz') {
        const headers = response?.headers;
        console.log('mltd_gateway_metrics ' + JSON.stringify({
          event: 'mltd_gateway_cache',
          schema: 1,
          colo: request.cf?.colo || 'unknown',
          method: request.method,
          status: response?.status ?? 0,
          range: request.headers.has('range'),
          asset_source: headers?.get('x-mltd-asset-source') || 'none',
          cache: headers?.get('x-mltd-cache') || 'none',
          r2_pack_gets: meter.packGets,
          r2_object_gets: meter.objectGets,
          r2_get_attempts: meter.packGets + meter.objectGets,
          shared_pack_inflight: meter.sharedPack,
        }));
      }
    }
  },
};

async function gatewayFetch(request, url, env, ctx, meter) {
    if (url.pathname === '/healthz') return healthz(env);

    if (request.method !== 'GET' && request.method !== 'HEAD') {
      return text(405, 'read-only asset gateway\n', { allow: 'GET, HEAD' });
    }

    if (!/^[0-9]{1,32}$/.test(ASSET_VERSION)) {
      return text(500, 'gateway bundle carries no usable asset version\n');
    }

    const route = routeFromPath(url.pathname, ASSET_VERSION);
    if (route === null) return text(404, 'not found\n');

    // Only one release is published here.  Another version belongs to the
    // official CDN: handing a client running version B a bundle built for
    // version A would corrupt its asset set.
    if (route.version !== ASSET_VERSION) {
      return forwardOfficial(request, env, route, 'official-other-version');
    }

    const entry = lookupEntry(route);
    if (entry !== null) {
      const served = await serveFromR2(request, env, ctx, route, entry, meter);
      if (served !== null) return served;
      return forwardOfficial(request, env, route, 'official-r2-unavailable');
    }

    return forwardOfficial(request, env, route, 'official-miss');
}

/* ------------------------------------------------------------------ routing */

/**
 * Turn a request path into `{version, hasVersion, resource}`.
 *
 * Accepted shapes (the union of the existing nginx vhost and the official CDN):
 *   /<version>/production/2018/Android/<name>     official CDN layout
 *   /assets/<version|current>/<resource>          assets_route.py layout
 *   /generated-assets/<version>/<resource>        public mirror layout
 *   /cn/<version>/<resource>                      CN namespace layout
 *   /<resource>                                   current release
 *
 * `hasVersion` records whether the *client* named a version.  Both kinds end up
 * with a version to serve, but they are not the same request: only a version-less
 * one may be re-aimed at a newer official version when the pinned one refuses it
 * (see `forwardOfficial`).
 *
 * Returns null when the path is malformed; malformed input is a 404 rather than
 * a lookup, so a traversal attempt can never reach the store or the upstream.
 */
export function routeFromPath(pathname, active) {
  const parts = decodeSegments(pathname);
  if (parts === null || parts.length === 0) return null;

  let rest = parts;
  if (NAMESPACES.has(rest[0])) rest = rest.slice(1);

  let version = active;
  let hasVersion = false;
  if (rest.length > 0 && (rest[0] === 'current' || /^[0-9]{1,32}$/.test(rest[0]))) {
    hasVersion = true;
    version = rest[0] === 'current' ? active : rest[0];
    rest = rest.slice(1);
  }

  if (rest.length === 0) return null;
  return { version, hasVersion, resource: rest.join('/') };
}

/** Percent-decode a path into segments, refusing anything ambiguous. */
function decodeSegments(pathname) {
  let decoded;
  try {
    decoded = decodeURIComponent(pathname);
  } catch {
    return null;
  }
  if (decoded.includes('\\')) return null;
  if (/[\u0000-\u001f\u007f]/.test(decoded)) return null;

  const raw = decoded.startsWith('/') ? decoded.slice(1) : decoded;
  if (raw === '') return [];
  const parts = raw.split('/');
  for (const part of parts) {
    if (part === '' || part === '.' || part === '..') return null;
  }
  return parts;
}

/**
 * The artifact digest for a request, or null when the release does not cover it.
 *
 * A bare file name also resolves under the fixed asset prefix, so
 * `/assets/current/foo.unity3d` and `/production/2018/Android/foo.unity3d` both
 * work.  Every candidate key is fully qualified before it is compared, so a
 * request can never collide with an object name by accident.
 */
function lookupEntry(route) {
  const candidates = [];
  if (route.resource.startsWith(ASSET_PREFIX)) {
    candidates.push(route.resource.slice(ASSET_PREFIX.length));
  } else if (!route.resource.includes('/')) {
    candidates.push(route.resource);
  }
  for (const rel of candidates) {
    if (!Object.hasOwn(PATHS, rel)) continue;
    const row = DIGESTS[PATHS[rel]];
    if (!Array.isArray(row) || row.length < 2) continue;
    let packDigest = null;
    let packSize = null;
    let offset = null;
    if (row.length >= 4 && Number.isSafeInteger(row[2]) && Number.isSafeInteger(row[3])) {
      const pack = PACK_LIST[row[2]];
      if (Array.isArray(pack) && pack.length === 2) {
        packDigest = pack[0];
        packSize = pack[1];
        offset = row[3];
      }
    }
    return { digest: row[0], size: row[1], packDigest, packSize, offset };
  }
  return null;
}

export function lookup(route) {
  const entry = lookupEntry(route);
  return entry ? entry.digest : null;
}

/* ------------------------------------------------ immutable R2 objects */

/**
 * Returns R2/edge bytes, or null for the official fallback. R2 bindings do not
 * automatically populate the CDN, so the Cache API stores complete objects.
 */
async function serveFromR2(request, env, ctx, route, entry, meter) {
  const { digest, size } = entry;
  const etag = `"${digest}"`;

  const validators = (request.headers.get('if-none-match') || '').split(',').map(value => value.trim().replace(/^W\//, ''));
  if (validators.includes(etag) || validators.includes('*')) {
    return new Response(null, { status: 304, headers: objectHeaders(route, digest, null) });
  }

  // A HEAD is answered from the table: the size is known and no bytes, no
  // subrequest and no cache lookup are needed.
  if (request.method === 'HEAD') {
    return new Response(null, {
      status: 200,
      headers: objectHeaders(route, digest, size, { 'x-mltd-cache': 'index' }),
    });
  }

  const objectUrl = `${OBJECT_BASE}/${digest}`;
  const ifRange = request.headers.get('if-range');
  const rangeHeader = !ifRange || ifRange === etag ? request.headers.get('range') : null;
  const range = parseRange(rangeHeader, size);
  if (range === false) return new Response(null, {status: 416, headers: {
    'content-range': `bytes */${size}`, 'cache-control': 'no-store',
  }});
  // Small objects share cached pack bytes. The original single-object
  // path remains a fallback if a pack is missing/corrupt/unavailable.
  if (entry.packDigest !== null) {
    const packed = await servePackedObject(env, ctx, route, entry, range, meter);
    if (packed !== null) return packed;
  }
  const rangeCacheable = range && size > 0 && size <= RANGED_FULL_CACHE_MAX_BYTES;
  const cache = rangeHeader && !rangeCacheable ? null : objectCache();
  const cacheKey = cache ? new Request(objectUrl) : null;

  if (cache) {
    try {
      const hit = await cache.match(cacheKey);
      if (hit) {
        if (rangeCacheable) {
          const full = new Uint8Array(await hit.arrayBuffer());
          if (full.byteLength === size) {
            const headers = objectHeaders(route, digest, range.length, {
              'x-mltd-cache': 'hit-range',
            });
            headers.set('content-range',
              'bytes ' + range.offset + '-' + (range.offset + range.length - 1) + '/' + size);
            return new Response(full.slice(range.offset, range.offset + range.length),
              {status: 206, headers});
          }
          console.log('ignoring malformed cached full object ' + digest);
        } else {
          return new Response(hit.body, {
            status: 200,
            headers: objectHeaders(route, digest, hit.headers.get('content-length') || size, {
              'x-mltd-cache': 'hit',
            }),
          });
        }
      }
    } catch (err) {
      console.log(`cache lookup failed for ${digest}: ${err && err.message}`);
    }
  }

  let upstream;
  let rangeBytes = null;
  const fetchFullForRange = Boolean(cache && rangeCacheable);
  try {
    meter.objectGets++;
    const object = await env.ASSETS.get('objects/sha256/' + digest,
      range && !fetchFullForRange ? {range} : undefined);
    if (!object || object.size !== size || object.customMetadata?.sha256 !== digest) return null;
    const headers = new Headers({'content-type': 'application/octet-stream'});
    if (fetchFullForRange) {
      rangeBytes = new Uint8Array(await object.arrayBuffer());
      if (rangeBytes.byteLength !== size) return null;
      headers.set('content-length', String(size));
      upstream = new Response(rangeBytes, {status: 200, headers});
    } else {
      headers.set('content-length', String(range ? range.length : object.size));
      if (range) headers.set('content-range', 'bytes ' + range.offset + '-' +
        (range.offset + range.length - 1) + '/' + object.size);
      upstream = new Response(object.body, {status: range ? 206 : 200, headers});
    }
  } catch (err) {
    console.log(`R2 read failed for ${digest}: ${err && err.message}`);
    return null;
  }

  if (upstream.status < 200 || upstream.status >= 300) {
    console.log(`R2 answered ${upstream.status} for ${digest}`);
    return null;
  }

  if (cache && upstream.status === 200) {
    // A failed store only costs the next reader an R2 read, so it must
    // not fail the response -- but it must not be silent either, which is why
    // the rejection is logged instead of being left to waitUntil.
    try {
      const storing = cache.put(cacheKey, storable(upstream.clone()));
      if (storing && typeof storing.catch === 'function') {
        storing.catch((err) => console.log(`cache store failed for ${digest}: ${err && err.message}`));
      }
      ctx.waitUntil(storing);
    } catch (err) {
      console.log(`cache store failed for ${digest}: ${err && err.message}`);
    }
  }

  const out = objectHeaders(route, digest, upstream.headers.get('content-length') || size, {
    'x-mltd-cache': cache ? 'miss' : 'bypass',
  });
  const contentType = upstream.headers.get('content-type');
  if (contentType) out.set('content-type', contentType);
  if (rangeBytes !== null) {
    out.set('content-length', String(range.length));
    out.set('content-range', 'bytes ' + range.offset + '-' +
      (range.offset + range.length - 1) + '/' + size);
    out.set('x-mltd-cache', 'miss-range');
    return new Response(rangeBytes.slice(range.offset, range.offset + range.length),
      {status: 206, headers: out});
  }
  if (upstream.status === 206) {
    const contentRange = upstream.headers.get('content-range');
    if (contentRange) out.set('content-range', contentRange);
  }
  return new Response(upstream.body, { status: upstream.status, headers: out });
}

function rememberPackInMemory(packDigest, bytes) {
  PACK_MEM_CACHE.delete(packDigest);
  PACK_MEM_CACHE.set(packDigest, bytes);
  if (PACK_MEM_CACHE.size > PACK_MEM_MAX_ENTRIES) {
    const oldest = PACK_MEM_CACHE.keys().next().value;
    PACK_MEM_CACHE.delete(oldest);
  }
}

/** One immutable pack serves many independent client URLs and range requests.
 * Concurrent misses in one isolate share the same R2 GetObject call.
 */
async function readImmutablePack(env, ctx, packDigest, expectedSize, meter) {
  const mem = PACK_MEM_CACHE.get(packDigest);
  if (mem && mem.byteLength === expectedSize) {
    PACK_MEM_CACHE.delete(packDigest);
    PACK_MEM_CACHE.set(packDigest, mem);
    return {bytes: mem, source: 'pack-hit'};
  }
  if (PACK_INFLIGHT.has(packDigest)) {
    // A concurrent request shares the original invocation's GET.
    meter.sharedPack = true;
    return PACK_INFLIGHT.get(packDigest);
  }
  const loading = (async () => {
    const cache = objectCache();
    const key = new Request(`${OBJECT_BASE}/packs/sha256/${packDigest}`);
    if (cache) {
      try {
        const hit = await cache.match(key);
        if (hit) {
          const bytes = new Uint8Array(await hit.arrayBuffer());
          if (bytes.byteLength === expectedSize) {
            rememberPackInMemory(packDigest, bytes);
            return {bytes, source: 'pack-hit'};
          }
          console.log(`invalid cached pack size for ${packDigest}`);
        }
      } catch (error) {
        console.log(`pack cache unavailable ${packDigest}: ${error && error.message}`);
      }
    }
    meter.packGets++;
    const object = await env.ASSETS.get(`packs/sha256/${packDigest}`);
    if (!object || object.size !== expectedSize ||
        object.customMetadata?.sha256 !== packDigest) return null;
    const bytes = new Uint8Array(await object.arrayBuffer());
    if (bytes.byteLength !== expectedSize) return null;
    // Never cache or serve a pack without checking its full immutable content pin.
    const actual = [...new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))]
      .map(octet => octet.toString(16).padStart(2, '0')).join('');
    if (actual !== packDigest) return null;
    rememberPackInMemory(packDigest, bytes);
    if (cache) {
      try {
        const pending = cache.put(key, storable(new Response(bytes)));
        if (pending && typeof pending.catch === 'function') {
          pending.catch(error => console.log(`pack cache store failed: ${error && error.message}`));
        }
        ctx?.waitUntil?.(pending);
      } catch (error) {
        console.log(`pack cache store failed: ${error && error.message}`);
      }
    }
    return {bytes, source: 'pack-miss'};
  })();
  PACK_INFLIGHT.set(packDigest, loading);
  loading.then(() => PACK_INFLIGHT.delete(packDigest), () => PACK_INFLIGHT.delete(packDigest));
  return loading;
}

async function servePackedObject(env, ctx, route, entry, range, meter) {
  const { digest, size, packDigest, packSize, offset } = entry;
  if (!/^[0-9a-f]{64}$/.test(packDigest) ||
      !Number.isSafeInteger(offset) || offset < 0 ||
      !Number.isSafeInteger(size) || size <= 0 ||
      !Number.isSafeInteger(packSize) || packSize > 1024 * 1024 ||
      offset + size > packSize) return null;
  try {
    const packed = await readImmutablePack(env, ctx, packDigest, packSize, meter);
    if (!packed) return null;
    const partStart = range ? range.offset : 0;
    const partLength = range ? range.length : size;
    const body = packed.bytes.slice(offset + partStart, offset + partStart + partLength);
    if (body.byteLength !== partLength) return null;
    const headers = objectHeaders(route, digest, body.byteLength, {'x-mltd-cache': packed.source});
    if (range) headers.set('content-range',
      `bytes ${partStart}-${partStart + partLength - 1}/${size}`);
    return new Response(body, {status: range ? 206 : 200, headers});
  } catch (error) {
    console.log(`packed R2 read failed for ${digest}: ${error && error.message}`);
    return null;
  }
}

// Single byte ranges support resumes without ever caching a partial object.
// RFC multi-ranges/unknown units may be ignored and receive the full object.
export function parseRange(header, size) {
  if (!header || !/^bytes=\d*-\d*$/.test(header)) return null;
  const [start, end] = header.slice(6).split('-');
  if (!start && !end) return null;
  if (size === 0) return false;
  if (!start) {
    const length = Math.min(Number(end), size);
    return length > 0 ? {offset: size - length, length} : false;
  }
  const offset = Number(start);
  const last = end ? Math.min(Number(end), size - 1) : size - 1;
  if (offset >= size || last < offset) return false;
  return {offset, length: last - offset + 1};
}

/** Rewrite a response into the shape the Cache API is allowed to keep. */
function storable(response) {
  const headers = new Headers(response.headers);
  headers.set('cache-control', `public, max-age=${OBJECT_CACHE_SECONDS}, immutable`);
  headers.delete('set-cookie');
  headers.delete('vary');
  return new Response(response.body, { status: response.status, headers });
}

function objectHeaders(route, digest, contentLength, extra) {
  const headers = new Headers({
    'content-type': 'application/octet-stream',
    'cache-control': CLIENT_CACHE_CONTROL,
    'etag': `"${digest}"`,
    'accept-ranges': 'bytes',
    'x-mltd-object-store': 'r2',
    'x-mltd-asset-source': 'generated-release',
    'x-mltd-asset-version': route.version,
    'x-mltd-build': BUILD,
    'x-content-type-options': 'nosniff',
    'access-control-allow-origin': '*',
  });
  if (contentLength !== undefined && contentLength !== null) headers.set('content-length', String(contentLength));
  for (const [name, value] of Object.entries(extra || {})) headers.set(name, String(value));
  return headers;
}

/* --------------------------------------------------------- official mirror */

/**
 * Pure pass-through.  The official bytes are not stored anywhere on the way
 * through: this gateway only decides *which* origin answers a request.
 *
 * A version-less request is answered at the gateway's own pinned version, which
 * is right until the game publishes a new one.  Then the client asks for the new
 * version's *index* file on a path that carries no version, the official CDN has
 * no such object under the pinned version, and the client waits on "Now Loading"
 * forever.  Such a refusal is retried once against the newest published version
 * before it is passed on -- never instead of it, so a client can only gain.
 */
async function forwardOfficial(request, env, route, reason) {
  const base = String((env && env.OFFICIAL_BASE) || DEFAULT_OFFICIAL_BASE).replace(/\/+$/, '');
  const headers = officialRequestHeaders(request);

  const first = await officialFetch(request, base, route.version, route.resource, headers);
  if (first.response === null) {
    return text(502, `official upstream unreachable: ${first.error && first.error.message}\n`, {
      'x-mltd-asset-source': 'official-error',
    });
  }

  // Only a request that named no version may be re-aimed: a version the client
  // asked for itself is never second-guessed.  And only a *refusal* (4xx) is
  // retried -- a 5xx is the CDN being unhappy, not a missing pairing, and
  // answering it from another version could hand out the wrong bytes.
  if (route.hasVersion !== true && first.response.status >= 400 && first.response.status < 500) {
    const newer = await retryAtNewestVersion(request, env, route, base, headers);
    if (newer !== null) return newer;
  }

  return officialResponse(first.response, route.version, reason);
}

async function officialFetch(request, base, version, resource, headers) {
  const target = `${base}/${encodeURIComponent(version)}/${encodePath(resource)}`;
  try {
    return { target, response: await fetch(target, { method: request.method, headers, redirect: 'follow' }) };
  } catch (err) {
    return { target, response: null, error: err };
  }
}

function officialRequestHeaders(request) {
  const headers = new Headers({ 'user-agent': 'mltd-asset-gateway/1' });
  for (const name of ['range', 'if-none-match', 'if-modified-since', 'if-match']) {
    const value = request.headers.get(name);
    if (value) headers.set(name, value);
  }
  return headers;
}

function officialResponse(upstream, version, reason) {
  const out = new Headers({
    'cache-control': CLIENT_CACHE_CONTROL,
    'x-mltd-asset-source': reason,
    'x-mltd-asset-version': version,
    'x-mltd-build': BUILD,
    'x-mltd-upstream-status': String(upstream.status),
    'x-content-type-options': 'nosniff',
    'access-control-allow-origin': '*',
  });
  for (const name of ['content-type', 'content-length', 'accept-ranges', 'last-modified', 'etag']) {
    const value = upstream.headers.get(name);
    if (value) out.set(name, value);
  }
  if (upstream.status === 206) {
    const value = upstream.headers.get('content-range');
    if (value) out.set('content-range', value);
  }
  if (!out.has('content-type')) out.set('content-type', 'application/octet-stream');

  return new Response(upstream.body, { status: upstream.status, headers: out });
}

/**
 * Answer `route` from the newest published official version, or return null so
 * the caller keeps the refusal it already has.
 *
 * Bounded by construction: one version (the newest one the feed lists) and at
 * most the two shapes `retryCandidates` allows.  Every outcome other than a 2xx
 * leaves the caller with the response it was going to send anyway, which is what
 * makes this incapable of making a request worse than it is today.
 */
async function retryAtNewestVersion(request, env, route, base, headers) {
  const newest = await newestOfficialVersion(env);
  if (!newest || newest === route.version) return null;

  for (const resource of retryCandidates(route.resource)) {
    const attempt = await officialFetch(request, base, newest, resource, headers);
    if (attempt.response === null) {
      console.log(`newest-version retry unreachable (${attempt.target}): ${attempt.error && attempt.error.message}`);
      return null;
    }
    if (attempt.response.status >= 200 && attempt.response.status < 300) {
      console.log(`served ${attempt.target} (official version ${newest}, ${attempt.response.status})`);
      return officialResponse(attempt.response, newest, 'official-newest-version');
    }
    discard(attempt.response);
  }
  return null;
}

/**
 * The shapes a retry may use for one resource.
 *
 * The first entry is the request as it arrived, with only a different version in
 * front of it.  A *bare* file name gets one more: the official CDN keeps every
 * object under `production/2018/Android/` and has nothing at a version root, so
 * for a bare name the first shape can only ever be refused.  Measured against the
 * live CDN: `<version>/<sha1>.data` is 403 for every version (even the pinned
 * version's own index name), while `<version>/production/2018/Android/<sha1>.data`
 * is 200.  It is also the alias the release table already answers for a bare name
 * -- see `lookup`.
 */
function retryCandidates(resource) {
  if (resource.includes('/')) return [resource];
  return [resource, ASSET_PREFIX + resource];
}

/** Let go of a body this request is not going to read. */
function discard(response) {
  try {
    const cancelling = response.body && typeof response.body.cancel === 'function' ? response.body.cancel() : null;
    if (cancelling && typeof cancelling.catch === 'function') cancelling.catch(() => {});
  } catch (err) {
    console.log(`could not discard a retry response: ${err && err.message}`);
  }
}

/* -------------------------------------------- newest published official version */

/**
 * The newest published official asset version, or '' when it cannot be found.
 *
 * Called only on the recovery path, so no failure here is reported to the
 * client: a missing answer simply means "no retry".  The value is memoised per
 * isolate and parked in the Cache API for the other isolates, so the feed is
 * read at most once per TTL and datacentre, never per request.
 */
async function newestOfficialVersion(env) {
  const now = Date.now();
  if (newestVersionMemo.version && now < newestVersionMemo.expiresAt) return newestVersionMemo.version;

  const remembered = await readNewestVersionCache();
  if (remembered) {
    rememberNewestVersion(remembered, now);
    return remembered;
  }

  const fetched = await fetchNewestVersion();
  if (fetched) {
    rememberNewestVersion(fetched, now);
    await writeNewestVersionCache(fetched);
  }
  return fetched;
}

function rememberNewestVersion(version, now) {
  newestVersionMemo = { version, expiresAt: now + NEWEST_VERSION_TTL_SECONDS * 1000 };
}

/** Any problem reading the cache means "not cached", never an error. */
async function readNewestVersionCache() {
  const cache = objectCache();
  if (!cache) return '';
  try {
    const hit = await cache.match(new Request(NEWEST_VERSION_CACHE_KEY));
    if (!hit) return '';
    const version = (await hit.text()).trim();
    return usableVersion(version) ? version : '';
  } catch (err) {
    console.log(`newest-version cache lookup failed: ${err && err.message}`);
    return '';
  }
}

/** A failed store only costs the next isolate a feed read, so it is logged, not raised. */
async function writeNewestVersionCache(version) {
  const cache = objectCache();
  if (!cache) return;
  try {
    await cache.put(
      new Request(NEWEST_VERSION_CACHE_KEY),
      new Response(version, {
        headers: {
          'content-type': 'text/plain; charset=utf-8',
          'cache-control': `public, max-age=${NEWEST_VERSION_TTL_SECONDS}`,
        },
      }),
    );
  } catch (err) {
    console.log(`newest-version cache store failed: ${err && err.message}`);
  }
}

/** Read the feed and take the highest version it lists. */
async function fetchNewestVersion() {
  let response;
  try {
    response = await fetch(ASSET_VERSION_FEED, {
      method: 'GET',
      headers: { accept: 'application/json', 'user-agent': 'mltd-asset-gateway/1' },
      redirect: 'follow',
    });
  } catch (err) {
    console.log(`version feed unreachable: ${err && err.message}`);
    return '';
  }

  if (!response || response.status !== 200) {
    console.log(`version feed answered ${response && response.status}`);
    return '';
  }

  let entries;
  try {
    entries = await response.json();
  } catch (err) {
    console.log(`version feed is not JSON: ${err && err.message}`);
    return '';
  }
  if (!Array.isArray(entries)) {
    console.log('version feed is not the expected array');
    return '';
  }

  // The feed lists versions oldest first, but the *highest* number is taken
  // rather than the last row: a feed that grows a different order (or a trailing
  // malformed row) must not be able to turn into a wrong answer.
  let newest = '';
  for (const entry of entries) {
    const candidate = entry && entry.version;
    if (!usableVersion(candidate)) continue;
    if (newest === '' || Number(candidate) > Number(newest)) newest = String(candidate);
  }
  if (!newest) console.log('version feed carried no usable version');
  return newest;
}

function encodePath(resource) {
  return resource.split('/').map((part) => encodeURIComponent(part)).join('/');
}

/* -------------------------------------------------------------------- misc */

function healthz(env) {
  return new Response(
    `${JSON.stringify(
      {
        ok: true,
        kind: 'mltd-asset-gateway',
        asset_version: ASSET_VERSION,
        source_commit: TABLE.meta.sourceCommit,
        repository: TABLE.meta.repository,
        indexed_paths: PATH_COUNT,
        runtime_keys: TABLE.meta.runtimeKeys,
        logical_keys: TABLE.meta.logicalKeys,
        release_bytes: TABLE.meta.totalBytes,
        built_at: TABLE.meta.builtAt,
        official_base: String((env && env.OFFICIAL_BASE) || DEFAULT_OFFICIAL_BASE),
        object_base: OBJECT_BASE,
        object_store: 'r2',
        bucket: 'mltd-localized-assets',
        object_cache_seconds: OBJECT_CACHE_SECONDS,
      },
      null,
      2,
    )}\n`,
    { status: 200, headers: { 'content-type': 'application/json; charset=utf-8' } },
  );
}

function text(status, body, extra) {
  const headers = new Headers({ 'content-type': 'text/plain; charset=utf-8' });
  for (const [name, value] of Object.entries(extra || {})) headers.set(name, value);
  return new Response(body, { status, headers });
}
