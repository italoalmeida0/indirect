import { afterAll, describe, expect, test, beforeAll } from "bun:test";
import { existsSync } from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

import { db, type UserRow } from "../server/db";
import { insertSessionRow, prepareSessionTokens } from "../server/auth";
import { randomToken } from "../server/crypto";
import { ApiError } from "../server/http";
import {
  handleGenUiRoute,
  genUiImageCacheSize,
  genUiStoreSize,
  isBlockedAddress,
  sniffImageMime,
} from "../server/routes/gen-ui";
import { vendorGenUiLibs } from "../scripts/vendor-gen-ui-libs";
import { KIT_EXPORTS } from "../web/src/indirect-code/components/generative-ui/kit";

/**
 * Generative UI widget documents (black-box route contract, React TSX
 * widgets only).
 *
 * The gateway CSP forbids inline frames, so widget documents are served as
 * real documents under /api/indirect-code/gen-ui/. These tests pin the
 * security contract of that surface: strict sandbox CSP on every response,
 * content-addressed unguessable ids, compilation at doc build time (the
 * sandbox has no eval) and no way for model code to break out of its script
 * element.
 */
const BASE = "http://gw.test";

const APP = `import { useState } from "react";
export default function App() {
  const [x] = useState(1);
  return <div className="gu-root"><h2 className="gu-title">hi {x}</h2></div>;
}`;

let authToken = "";
let testUserId = "";

function post(path: string, body: unknown, token: string | null = authToken): Promise<Response> {
  return handleGenUiRoute(
    path,
    new Request(BASE + path, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        ...(token ? { authorization: `Bearer ${token}` } : {}),
      },
      body: JSON.stringify(body),
    }),
    new URL(BASE + path),
  ) as Promise<Response>;
}

async function get(fullPath: string): Promise<Response> {
  const url = new URL(BASE + fullPath);
  const res = await handleGenUiRoute(url.pathname, new Request(url.toString()), url);
  if (!res) throw new Error(`route not handled: ${fullPath}`);
  return res;
}

describe("gen-ui widget routes", () => {
  // Library bundles are build artifacts; generate them so the lib injection
  // contract below is exercised from a clean checkout too.
  //
  // Skip the (multi-second) bundling when the artifacts are already present:
  // this hook runs under the FULL parallel suite, where re-bundling can lose
  // the CPU for longer than the hook timeout and fail a test for scheduling
  // reasons. `bun run build:web` produces them in any real build.
  beforeAll(async () => {
    const libsDir = path.join(import.meta.dir, "..", "web", "public", "vendor", "gen-ui");
    const present = [
      "d3.js",
      "three.js",
      "mnemonist.js",
      "obliterator.js",
      "pandemonium.js",
      "graphology.js",
      "talisman.js",
    ].every((file) => existsSync(path.join(libsDir, file)));
    if (!present) await vendorGenUiLibs();

    testUserId = `u_genui_${randomToken(8)}`;
    const now = Date.now();
    db.prepare(
      "INSERT INTO users (id, email, name, role, status, created_at) VALUES (?, ?, 'GenUI Test', 'user', 'active', ?)",
    ).run(testUserId, `${testUserId}@test.local`, now);
    const user = db.prepare<UserRow, [string]>("SELECT * FROM users WHERE id = ?").get(testUserId)!;
    const prepared = await prepareSessionTokens(user);
    insertSessionRow(user.id, prepared);
    authToken = prepared.accessToken;
  });

  afterAll(() => {
    if (testUserId) {
      db.prepare("DELETE FROM sessions WHERE user_id = ?").run(testUserId);
      db.prepare("DELETE FROM users WHERE id = ?").run(testUserId);
    }
  });

  test("POST rejects unauthenticated requests with 401", async () => {
    let caught: unknown;
    try {
      await post("/api/indirect-code/gen-ui/widgets", { theme: "dark", jsx: APP, stateJSON: "{}" }, null);
    } catch (e) {
      caught = e;
    }
    expect(caught).toBeInstanceOf(ApiError);
    expect((caught as ApiError).status).toBe(401);
  });

  test("POST stores a widget and returns its content-addressed URL", async () => {
    const res = await post("/api/indirect-code/gen-ui/widgets", {
      theme: "dark",
      jsx: APP,
      stateJSON: "{}",
    });
    expect(res.status).toBe(200);
    const out = await res.json();
    expect(out.success).toBe(true);
    expect(out.url).toMatch(/^\/api\/indirect-code\/gen-ui\/widgets\/[0-9a-f]{64}$/);
  });

  test("identical content deduplicates to the same id", async () => {
    const body = { theme: "dark", jsx: APP, stateJSON: "{}" };
    const a: any = await (await post("/api/indirect-code/gen-ui/widgets", body)).json();
    const b: any = await (await post("/api/indirect-code/gen-ui/widgets", body)).json();
    expect(a.id).toBe(b.id);
  });

  test("GET serves the widget with a locked-down sandbox CSP header", async () => {
    const out: any = await (await post("/api/indirect-code/gen-ui/widgets", {
      theme: "light",
      jsx: APP,
      stateJSON: '{"a":1}',
    })).json();
    const res = await get(out.url);
    expect(res.status).toBe(200);
    expect(res.headers.get("content-type")).toContain("text/html");
    const csp = res.headers.get("content-security-policy") || "";
    expect(csp).toContain("sandbox allow-scripts allow-forms");
    expect(csp).toContain("default-src 'none'");
    // Network is limited to images, https/data/blob connect and the esm.sh lib CDN.
    expect(csp).toContain("connect-src https: data: blob:");
    expect(csp).toContain("form-action 'none'");
    expect(csp).toContain("https://esm.sh");
    expect(csp).not.toMatch(/script-src[^;]*unsafe-inline/);
    // CSP script sources must be absolute (paths are rejected by the
    // browser): the served modules are pinned to the request origin.
    expect(csp).toContain(`${BASE}/api/indirect-code/gen-ui/lib/`);
    expect(csp).toContain(`${BASE}/api/indirect-code/gen-ui/modules/`);
    // No path-only source ever (CSP rejects those silently).
    expect(csp).not.toMatch(/script-src[^;]*\s\/api/);
    const html = await res.text();
    // The document carries the React runtime + the bridge; the widget code
    // lives in its own served module (referenced by the import map).
    expect(html).toContain('defineReadOnlyGlobal("React", React)');
    expect(html).toContain("window.__gu");
    expect(html).toContain('<script type="importmap"');
    expect(html).toContain("/api/indirect-code/gen-ui/modules/");
  });

  test("GET re-pins header and meta CSP to the request origin, not the POST origin", async () => {
    const POST_ORIGIN = "http://localhost:3000";
    const GET_ORIGIN = "http://127.0.0.1:3000";
    const path = "/api/indirect-code/gen-ui/widgets";
    const jsx = `export default function App() { return <div className="gu-root">origin</div>; }`;
    const created = await handleGenUiRoute(
      path,
      new Request(POST_ORIGIN + path, {
        method: "POST",
        headers: { "content-type": "application/json", authorization: `Bearer ${authToken}` },
        body: JSON.stringify({ theme: "dark", jsx, stateJSON: "{}" }),
      }),
      new URL(POST_ORIGIN + path),
    );
    if (!created) throw new Error("widget POST not handled");
    const out = (await created.json()) as { url?: string };
    expect(out.url).toMatch(/^\/api\/indirect-code\/gen-ui\/widgets\/[0-9a-f]{64}$/);

    const url = new URL(GET_ORIGIN + out.url);
    const res = await handleGenUiRoute(url.pathname, new Request(url.toString()), url);
    if (!res) throw new Error("widget GET not handled");
    expect(res.status).toBe(200);
    const csp = res.headers.get("content-security-policy") || "";
    expect(csp).toContain(`${GET_ORIGIN}/api/indirect-code/gen-ui/lib/`);
    expect(csp).toContain(`${GET_ORIGIN}/api/indirect-code/gen-ui/modules/`);
    expect(csp).not.toContain(POST_ORIGIN);

    const html = await res.text();
    const meta = /<meta http-equiv="Content-Security-Policy" content="([^"]*)"/.exec(html)?.[1] || "";
    const nonce = /'nonce-([0-9a-f]{32})'/.exec(csp)?.[1] || "";
    expect(nonce).not.toBe("");
    // The header and the meta tag must agree on BOTH nonce and origin: the
    // browser enforces the intersection, so a stale POST origin in the meta
    // would block the widget's own module.
    expect(meta).toContain(`'nonce-${nonce}'`);
    expect(meta).toContain(`${GET_ORIGIN}/api/indirect-code/gen-ui/lib/`);
    expect(meta).toContain(`${GET_ORIGIN}/api/indirect-code/gen-ui/modules/`);
    expect(meta).not.toContain(POST_ORIGIN);
  });

  test("unknown widget id 404s (ids are unguessable sha256 digests)", async () => {
    const res = await get(`/api/indirect-code/gen-ui/widgets/${"0".repeat(64)}`);
    expect(res.status).toBe(404);
  });

  test("oversized widgets are refused", async () => {
    const res = await post("/api/indirect-code/gen-ui/widgets", {
      jsx: "const a = '" + "a".repeat(1_600_000) + "';",
    });
    expect(res.status).toBe(413);
  });

  test("empty widgets are refused", async () => {
    const res = await post("/api/indirect-code/gen-ui/widgets", { jsx: "" });
    expect(res.status).toBe(400);
  });

  test("malformed stateJSON is refused", async () => {
    const res = await post("/api/indirect-code/gen-ui/widgets", {
      jsx: APP,
      stateJSON: "{not valid json",
    });
    expect(res.status).toBe(400);
    const out: any = await res.json();
    expect(out.error).toBe("invalid stateJSON");
  });

  test("sources that do not compile are refused with the compiler message", async () => {
    const res = await post("/api/indirect-code/gen-ui/widgets", {
      jsx: "export default function App( { return <div/>;",
    });
    expect(res.status).toBe(400);
    const out: any = await res.json();
    expect(String(out.error)).toContain("invalid jsx");
  });

  test("the store is bounded", () => {
    expect(genUiStoreSize()).toBeGreaterThan(0);
    expect(genUiStoreSize()).toBeLessThanOrEqual(400);
  });

  test("the import map maps every vendored lib (imports decide the fetches)", async () => {
    const out: any = await (await post("/api/indirect-code/gen-ui/widgets", {
      theme: "dark",
      jsx: APP,
      stateJSON: "{}",
    })).json();
    const html = await (await get(out.url)).text();
    // The document is tiny: the libs live in shared, cacheable modules and
    // the browser only fetches what the module actually imports.
    expect(html.length).toBeLessThan(200_000);
    expect(html).not.toContain("globalThis.THREE=");
    const map = JSON.parse(/<script type="importmap"[^>]*>([\s\S]*?)<\/script>/.exec(html)![1]);
    expect(map.imports["react"]).toMatch(/^\/api\/indirect-code\/gen-ui\/lib\/react-shim\.js\?v=[0-9a-f]{8}$/);
    expect(map.imports["react/jsx-runtime"]).toBe(map.imports["react"]);
    expect(map.imports["react-dom/client"]).toBe(map.imports["react"]);
    expect(map.imports["indirect/kit"]).toMatch(/^\/api\/indirect-code\/gen-ui\/lib\/kit\.js\?v=[0-9a-f]{8}$/);
    for (const [spec, file] of [
      ["three", "three.js"],
      ["three/addons/controls/OrbitControls.js", "three.js"],
      ["three/examples/jsm/controls/OrbitControls.js", "three.js"],
      ["three/addons/environments/RoomEnvironment.js", "three.js"],
      ["three/addons/geometries/RoundedBoxGeometry.js", "three.js"],
      ["d3", "d3.js"],
      ["gsap", "gsap.js"],
      ["chart", "chart.js"],
      ["chart.js", "chart.js"],
      ["chart.js/auto", "chart.js"],
      ["leaflet", "leaflet.js"],
      ["cannon-es", "cannon-es.js"],
      ["cannon", "cannon-es.js"],
      ["matter-js", "matter-js.js"],
      ["matter", "matter-js.js"],
      ["mnemonist", "mnemonist.js"],
      ["obliterator", "obliterator.js"],
      ["pandemonium", "pandemonium.js"],
      ["graphology", "graphology.js"],
      ["graphology-library", "graphology.js"],
      ["talisman", "talisman.js"],
    ] as const) {
      expect(map.imports[spec]).toBe(`/api/indirect-code/gen-ui/lib/${file}`);
    }
    // The module endpoint and lib endpoint are reachable and cacheable.
    const lib = await get("/api/indirect-code/gen-ui/lib/three.js");
    expect(lib.status).toBe(200);
    expect(lib.headers.get("access-control-allow-origin")).toBe("*");
    expect(lib.headers.get("cache-control")).toContain("immutable");

    // indirect/kit and react-shim helper modules are served via their cache-busted ?v=<hash> URLs
    // with the same immutable module headers and full export surface.
    const reactRes = await get(map.imports["react"]);
    expect(reactRes.status).toBe(200);
    expect(reactRes.headers.get("content-type")).toContain("text/javascript");
    expect(reactRes.headers.get("access-control-allow-origin")).toBe("*");
    expect(reactRes.headers.get("cache-control")).toContain("immutable");

    const kitRes = await get(map.imports["indirect/kit"]);
    expect(kitRes.status).toBe(200);
    expect(kitRes.headers.get("content-type")).toContain("text/javascript");
    expect(kitRes.headers.get("access-control-allow-origin")).toBe("*");
    expect(kitRes.headers.get("cache-control")).toContain("immutable");
    const kitSrc = await kitRes.text();
    for (const name of KIT_EXPORTS) {
      expect(kitSrc).toContain(`export function ${name}(`);
    }
  });

  test("every vendored lib exposes the documented API surface", async () => {
    // Regression guard for the vendor entrypoints (scripts/gen-ui-libs/):
    // the widgets are documented to use `import * as L from "leaflet"` /
    // `import * as gsap from "gsap"` and call members on the namespace, so
    // each bundle must re-export the library's named surface — a bare
    // `export default` makes every namespace call fail at runtime.
    const documented: Record<string, string[]> = {
      "three.js": [
        "Scene", "Mesh", "WebGLRenderer", "PerspectiveCamera", "TorusKnotGeometry", "DirectionalLight",
        "OrbitControls", "RoomEnvironment", "RoundedBoxGeometry",
      ],
      "d3.js": ["select", "scaleLinear", "arc"],
      "gsap.js": ["to", "from", "timeline", "killTweensOf", "set", "default"],
      "chart.js": ["Chart", "default"],
      "leaflet.js": ["map", "marker", "tileLayer", "divIcon", "polyline", "circle", "default"],
      "cannon-es.js": ["World", "Body", "Vec3", "Box", "Sphere", "default"],
      "matter-js.js": ["Engine", "Bodies", "Composite", "World", "Render", "Runner", "default"],
      "mnemonist.js": [
        "Heap", "MinHeap", "MaxHeap", "LRUCache", "BitSet", "BitVector", "BloomFilter",
        "Trie", "TrieMap", "KDTree", "StaticIntervalTree", "SuffixArray", "GeneralizedSuffixArray",
        "SymSpell", "BKTree", "VPTree", "PassjoinIndex", "InvertedIndex", "SparseSet",
        "StaticDisjointSet", "MultiSet", "MultiMap", "BiMap", "DefaultMap", "Queue", "Stack",
        "CircularBuffer", "set", "levenshtein", "damerauLevenshtein", "inplaceQuickSort",
        "lowerBound", "upperBound", "default",
      ],
      "obliterator.js": [
        "Iterator", "iter", "chain", "combinations", "consume", "every", "filter", "find",
        "forEach", "forEachWithNullKeys", "includes", "map", "match", "permutations",
        "powerSet", "range", "some", "split", "take", "takeInto", "default",
      ],
      "pandemonium.js": [
        "choice", "createChoice", "dangerouslyMutatingSample", "createDangerouslyMutatingSample",
        "FisherYatesPermutation", "fisherYatesSample", "createFisherYatesSample",
        "geometricReservoirSample", "createGeometricReservoirSample", "naiveSample", "createNaiveSample",
        "random", "createRandom", "randomInt", "createRandomInt", "randomBoolean", "createRandomBoolean",
        "randomFloat", "createRandomFloat", "randomIndex", "createRandomIndex",
        "randomPair", "createRandomPair", "randomOrderedPair", "createRandomOrderedPair",
        "randomString", "createRandomString", "randomTypedFloats", "randomTypedInts",
        "randomUint32", "createRandomUint32",
        "reservoirSample", "createReservoirSample", "ReservoirSampler", "sample", "createSample",
        "weightedReservoirSample", "createWeightedReservoirSample", "WeightedReservoirSampler",
        "samplePairs", "createSamplePairs", "sampleOrderedPairs", "createSampleOrderedPairs",
        "sampleWithReplacements", "createSampleWithReplacements", "shuffle", "createShuffle",
        "shuffleInPlace", "createShuffleInPlace", "weightedChoice", "createWeightedChoice",
        "createCachedWeightedChoice", "weightedRandomIndex", "createWeightedRandomIndex",
        "createCachedWeightedRandomIndex", "default",
      ],
      "graphology.js": [
        "Graph", "DirectedGraph", "UndirectedGraph", "MultiGraph", "MultiDirectedGraph",
        "MultiUndirectedGraph", "GraphError", "InvalidArgumentsGraphError", "NotFoundGraphError",
        "UsageGraphError", "from", "assertions", "canvas", "communitiesLouvain", "components", "generators",
        "gexf", "graphml", "indices", "layout", "layoutForce", "layoutForceAtlas2", "layoutNoverlap",
        "metrics", "operators", "shortestPath", "simplePath", "svg", "traversal", "utils", "default",
      ],
      "talisman.js": [
        "metrics", "phonetics", "stemmers", "tokenizers", "clustering", "keyers",
        "keywordExtraction", "hash", "inflectors", "parsers", "regexp", "helpers",
        "levenshtein", "damerauLevenshtein", "jaro", "jaroWinkler", "hamming", "dice", "jaccard",
        "cosine", "euclidean", "manhattan", "chebyshev", "canberra", "minkowski", "overlap",
        "sorensen", "tversky", "lcs", "ratcliffObershelp", "sift4", "smithWaterman", "mongeElkan",
        "bag", "soundex", "metaphone", "doubleMetaphone", "nysiis", "caverphone", "cologne",
        "porter", "lancaster", "fingerprint", "skeleton", "omission", "normalize", "rake", "crc32", "minhash",
        "ngrams", "bigrams", "trigrams", "skipgrams", "words", "sentences", "default",
      ],
    };
    for (const [file, members] of Object.entries(documented)) {
      const res = await get(`/api/indirect-code/gen-ui/lib/${file}`);
      expect(res.status, file).toBe(200);
      const src = await res.text();
      const exported = new Set<string>();
      for (const m of src.matchAll(/export\s*\{([^}]*)\}/g)) {
        for (const part of m[1].split(",")) {
          const name = part.trim().split(/\s+as\s+/).pop();
          if (name) exported.add(name);
        }
      }
      for (const member of members) {
        expect(exported.has(member), `${file} must export ${member} (got ${exported.size} names)`).toBe(true);
      }
    }
  });

  test("vendored graphology, talisman, and pandemonium bundles satisfy runtime parity and XML parsererror fallback", async () => {
    const libsDir = path.join(import.meta.dir, "..", "web", "public", "vendor", "gen-ui");
    const graphologyMod = await import(pathToFileURL(path.join(libsDir, "graphology.js")).href);
    const talismanMod = await import(pathToFileURL(path.join(libsDir, "talisman.js")).href);
    const pandemoniumMod = await import(pathToFileURL(path.join(libsDir, "pandemonium.js")).href);

    // Pandemonium typed-array fillers
    let seed = 424242;
    const lcg = () => {
      seed = (seed * 1664525 + 1013904223) >>> 0;
      return seed / 0x100000000;
    };
    const intBuf = new Int32Array(24);
    const intOut = pandemoniumMod.randomTypedInts(intBuf, 5, 10, lcg);
    expect(intOut).toBe(intBuf);
    for (const v of intOut) {
      expect(Number.isInteger(v)).toBe(true);
      expect(v).toBeGreaterThanOrEqual(5);
      expect(v).toBeLessThanOrEqual(10);
    }
    const floatBuf = new Float64Array(24);
    const floatOut = pandemoniumMod.randomTypedFloats(floatBuf, -2.5, 3.5, lcg);
    expect(floatOut).toBe(floatBuf);
    for (const v of floatOut) {
      expect(Number.isFinite(v)).toBe(true);
      expect(v).toBeGreaterThanOrEqual(-2.5);
      expect(v).toBeLessThan(3.5);
    }
    expect(pandemoniumMod.default.randomTypedInts).toBe(pandemoniumMod.randomTypedInts);
    expect(pandemoniumMod.default.randomTypedFloats).toBe(pandemoniumMod.randomTypedFloats);
    expect((globalThis as any).pandemonium.randomTypedInts).toBe(pandemoniumMod.randomTypedInts);
    expect((globalThis as any).pandemonium.randomTypedFloats).toBe(pandemoniumMod.randomTypedFloats);

    // Talisman top-level parity + AbstractClustering alias
    expect(talismanMod.bigrams("abcd")).toEqual(["ab", "bc", "cd"]);
    expect(talismanMod.trigrams("abcd")).toEqual(["abc", "bcd"]);
    expect(talismanMod.normalize("Café")).toBe("cafe");
    expect(talismanMod.clustering.AbstractClustering).toBe(talismanMod.clustering.abstract);
    expect(typeof talismanMod.clustering.AbstractClustering).toBe("function");
    expect(talismanMod.default.bigrams).toBe(talismanMod.bigrams);
    expect(talismanMod.default.trigrams).toBe(talismanMod.trigrams);
    expect(talismanMod.default.normalize).toBe(talismanMod.normalize);

    // Graphology indices + from + Blink <parsererror> XML fallback + case-insensitive getAttribute
    const g = new graphologyMod.DirectedGraph();
    g.addNode("a");
    g.addNode("b");
    g.addEdge("a", "b");
    const ni = new graphologyMod.indices.NeighborhoodIndex(g);
    expect(ni.nodes.length).toBe(2);
    const q = new graphologyMod.indices.BFSQueue(g);
    q.push("a");
    expect(q.shift()).toBe("a");
    const cloned = graphologyMod.from(g.export());
    expect(cloned.order).toBe(2);
    expect(cloned.size).toBe(1);
    expect((globalThis as any).graphology.indices).toBe(graphologyMod.indices);
    expect((globalThis as any).graphology.from).toBe(graphologyMod.from);

    const prevDOMParser = (globalThis as any).DOMParser;
    try {
      // Simulate Blink DOMParser returning a truncated XML error DOM containing BOTH <graph> and <parsererror>.
      (globalThis as any).DOMParser = class MockBlinkErrorDOMParser {
        parseFromString() {
          return {
            documentElement: { tagName: "gexf" },
            getElementsByTagName(tag: string) {
              if (tag === "parsererror") return [{ tagName: "parsererror" }];
              if (tag === "graph") return [{ tagName: "graph", getAttribute: () => null, childNodes: [] }];
              return [];
            },
          };
        }
      };
      const malformedVizGexf =
        '<?xml version="1.0" encoding="UTF-8"?>' +
        '<gexf version="1.2">' +
        '<meta lastModifiedDate="2026-01-01"><creator>indirect</creator></meta>' +
        '<graph defaultEdgeType="directed">' +
        '<nodes>' +
        '<node id="a" label="Alpha"><viz:position x="12" y="34"/></node>' +
        '<node id="b" label="Beta"/>' +
        '</nodes>' +
        '<edges><edge id="e0" source="a" target="b"/></edges>' +
        '</graph></gexf>';
      const recovered = graphologyMod.gexf.parse(graphologyMod.Graph, malformedVizGexf);
      expect(recovered.order).toBe(2);
      expect(recovered.size).toBe(1);
      expect(recovered.type).toBe("directed");
      expect(recovered.getAttribute("lastModifiedDate")).toBe("2026-01-01");
      expect(recovered.getNodeAttribute("a", "x")).toBe(12);
      expect(recovered.getNodeAttribute("a", "y")).toBe(34);
    } finally {
      if (prevDOMParser === undefined) delete (globalThis as any).DOMParser;
      else (globalThis as any).DOMParser = prevDOMParser;
    }
  });

  test("lib styles embed in their module (no doc css)", async () => {
    const out: any = await (await post("/api/indirect-code/gen-ui/widgets", {
      theme: "light",
      jsx: `export default function App() {
        import("https://esm.sh/canvas-confetti@1").then((m) => m.default());
        return <div className="gu-root" id="map">map</div>;
      }`,
      stateJSON: "{}",
    })).json();
    const res = await get(out.url);
    const csp = res.headers.get("content-security-policy") || "";
    expect(csp).toContain("img-src data: blob: https: http:");
    expect(csp).toContain("connect-src https: data: blob:");
    // esm.sh is the one extra script origin, on every widget.
    expect(csp).toContain("https://esm.sh");
    expect(csp).toContain("sandbox allow-scripts allow-forms");
    const html = await res.text();
    // The leaflet style (with inlined images) rides inside the lib module,
    // not the document.
    expect(html).not.toContain("url(images/");
    const leaflet = await (await get("/api/indirect-code/gen-ui/lib/leaflet.js")).text();
    expect(leaflet).toContain("leaflet"); // css text embedded
    expect(leaflet).not.toContain("url(images/");
    // The esm.sh dynamic import survives into the served module.
    const moduleUrl = /src="(\/api\/indirect-code\/gen-ui\/modules\/[0-9a-f]{64})"/.exec(html)![1];
    expect(await (await get(moduleUrl)).text()).toContain("https://esm.sh/canvas-confetti@1");
  });

  test("global-style lib usage is detected and side-effect imported", async () => {
    // A model that reads the classic global (no import) still works: the
    // compiler prepends a side-effect import so the module assigns it.
    const out: any = await (await post("/api/indirect-code/gen-ui/widgets", {
      theme: "dark",
      jsx: `export default function App() {
        const scene = new THREE.Scene();
        return <div className="gu-root">{String(!!scene)}</div>;
      }`,
      stateJSON: "{}",
    })).json();
    const html = await (await get(out.url)).text();
    const moduleUrl = /src="(\/api\/indirect-code\/gen-ui\/modules\/[0-9a-f]{64})"/.exec(html)![1];
    const code = await (await get(moduleUrl)).text();
    expect(code).toContain('import "three";');
  });

  test("optional accent stamps data-accent on served document without breaking default dedupe", async () => {
    const defA: any = await (await post("/api/indirect-code/gen-ui/widgets", {
      theme: "dark",
      jsx: APP,
      stateJSON: "{}",
    })).json();
    const defTeal: any = await (await post("/api/indirect-code/gen-ui/widgets", {
      theme: "dark",
      accent: "teal",
      jsx: APP,
      stateJSON: "{}",
    })).json();
    expect(defTeal.id).toBe(defA.id);

    const violet: any = await (await post("/api/indirect-code/gen-ui/widgets", {
      theme: "dark",
      accent: "violet",
      jsx: APP,
      stateJSON: "{}",
    })).json();
    expect(violet.id).not.toBe(defA.id);
    const html = await (await get(violet.url)).text();
    expect(html).toContain('data-theme="dark" data-accent="violet"');
  });
});

describe("gen-ui image proxy", () => {
  const PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3, 4]);
  const realFetch = globalThis.fetch;
  let fetchCalls: string[] = [];

  function stub(handler: (url: string) => Response | Promise<Response>): void {
    fetchCalls = [];
    (globalThis as any).fetch = async (input: unknown) => {
      const url = String((input as { url?: string }).url ?? input);
      fetchCalls.push(url);
      return handler(url);
    };
  }

  function img(u: string): Promise<Response> {
    return handleGenUiRoute(
      "/api/indirect-code/gen-ui/img",
      new Request(`${BASE}/api/indirect-code/gen-ui/img?u=${encodeURIComponent(u)}`),
      new URL(`${BASE}/api/indirect-code/gen-ui/img?u=${encodeURIComponent(u)}`),
    ) as Promise<Response>;
  }

  test("sniffImageMime trusts the bytes, not the header", () => {
    expect(sniffImageMime(PNG)).toBe("image/png");
    expect(sniffImageMime(new TextEncoder().encode("<html>oops</html>"))).toBeNull();
    expect(sniffImageMime(new TextEncoder().encode('<?xml version="1.0"?><svg xmlns="x"><rect/></svg>'))).toBe("image/svg+xml");
    expect(sniffImageMime(new Uint8Array(4))).toBeNull();
  });

  test("isBlockedAddress covers loopback, RFC1918, link-local, metadata and IPv4-mapped IPv6", () => {
    for (const host of [
      "127.0.0.1", "0.0.0.0", "10.1.2.3", "172.16.9.9", "192.168.1.1",
      "169.254.169.254", "100.100.100.100", "224.0.0.1", "::1", "[::1]",
      "fe80::1", "fd00::1", "localhost", "db.internal", "printer.local",
      // WHATWG canonicalizes a dotted quad inside an IPv6 literal into two
      // hex groups; the dotted-decimal check alone would miss all of these.
      "[::ffff:7f00:1]", "::ffff:7f00:1", "[::ffff:a9fe:a9fe]",
      "[::ffff:a00:1]", "[::ffff:c0a8:101]", "::ffff:127.0.0.1",
      "0:0:0:0:0:ffff:7f00:1",
      // IPv4-compatible, NAT64, 6to4 and other non-global ranges.
      "::127.0.0.1", "[64:ff9b::7f00:1]", "64:ff9b::a9fe:a9fe",
      "2002:7f00:1::", "2001:db8::1", "ff02::1", "fec0::1",
    ]) {
      expect(isBlockedAddress(host)).toBe(true);
    }
    for (const host of [
      "8.8.8.8", "1.1.1.1", "example.com", "2606:4700::1111", "cdn.example.org",
      // Only the embedded IPv4 target decides for tunnel prefixes: a public
      // quad stays allowed.
      "[::ffff:808:808]", "64:ff9b::808:808",
    ]) {
      expect(isBlockedAddress(host)).toBe(false);
    }
  });

  test("SSRF targets are refused without ever fetching", async () => {
    stub(() => { throw new Error("fetch must not be called"); });
    for (const u of [
      "http://127.0.0.1/x.png",
      "http://169.254.169.254/latest/meta-data/",
      "http://10.0.0.5/admin",
      "http://[::ffff:127.0.0.1]:3000/x.png",
      "http://[::ffff:169.254.169.254]/latest/meta-data/",
      "http://[::ffff:10.0.0.1]/x.png",
      "http://[::ffff:192.168.1.1]/x.png",
      "https://db.internal/secret.png",
    ]) {
      const res = await img(u);
      expect(res.status, u).toBe(403);
      expect(fetchCalls.length).toBe(0);
    }
    for (const u of [
      "javascript:alert(1)",
      "file:///etc/passwd",
    ]) {
      const res = await img(u);
      expect(res.status, u).toBe(400);
      expect(fetchCalls.length).toBe(0);
    }
    const missing = await img("");
    expect(missing.status).toBe(400);
  });

  test("images are served by their binary signature with hardening headers", async () => {
    // Upstream lies with a text/plain header; the bytes are what count.
    stub(() => new Response(PNG, { status: 200, headers: { "content-type": "text/plain" } }));
    const res = await img("https://8.8.8.8/pic.png");
    expect(res.status).toBe(200);
    expect(res.headers.get("content-type")).toBe("image/png");
    expect(res.headers.get("x-content-type-options")).toBe("nosniff");
    expect(res.headers.get("content-security-policy")).toBe("sandbox");
    expect(res.headers.get("access-control-allow-origin")).toBe("*");
    expect(new Uint8Array(await res.arrayBuffer())).toEqual(PNG);
    // Cached: the second request never re-fetches.
    const before = fetchCalls.length;
    const again = await img("https://8.8.8.8/pic.png");
    expect(again.status).toBe(200);
    expect(fetchCalls.length).toBe(before);
    expect(genUiImageCacheSize()).toBeGreaterThan(0);
  });

  test("documents and oversized payloads are refused", async () => {
    stub(() => new Response("<html>error page</html>", { status: 200, headers: { "content-type": "text/html" } }));
    const doc = await img("https://8.8.8.8/landing");
    expect(doc.status).toBe(415);

    stub(() => new Response(PNG, { status: 200, headers: { "content-type": "image/png", "content-length": "99999999999" } }));
    const big = await img("https://8.8.8.8/huge.png");
    expect(big.status).toBe(413);

    stub(() => new Response("nope", { status: 404 }));
    const missing = await img("https://8.8.8.8/gone.png");
    expect(missing.status).toBe(400);
  });

  test("redirect hops are re-validated and bounded", async () => {
    stub((url) => {
      if (url === "https://8.8.8.8/start.png") {
        return new Response(null, { status: 302, headers: { location: "https://1.1.1.1/final.png" } });
      }
      return new Response(PNG, { status: 200, headers: { "content-type": "image/png" } });
    });
    const ok = await img("https://8.8.8.8/start.png");
    expect(ok.status).toBe(200);
    expect(fetchCalls).toEqual(["https://8.8.8.8/start.png", "https://1.1.1.1/final.png"]);

    stub((url) => {
      if (url.startsWith("https://cdn.example.com")) {
        return new Response(null, { status: 302, headers: { location: "http://169.254.169.254/latest/" } });
      }
      throw new Error("fetch must not follow a blocked hop");
    });
    const ssrf = await img("https://8.8.8.8/trap.png");
    expect(ssrf.status).toBe(400);

    stub((url) => new Response(null, { status: 302, headers: { location: url + "/again" } }));
    const loop = await img("https://8.8.8.8/loop.png");
    expect(loop.status).toBe(400);
    expect(fetchCalls.length).toBeLessThanOrEqual(4); // initial + 3 redirects
  });

  test("teardown", () => {
    globalThis.fetch = realFetch;
    expect(true).toBe(true);
  });
});
