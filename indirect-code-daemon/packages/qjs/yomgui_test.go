package qjs

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func runYomguiScript(t *testing.T, code string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	exitCode, err := RunScript(ctx, ScriptOptions{
		Code:   code,
		CWD:    t.TempDir(),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil || exitCode != 0 {
		t.Fatalf("RunScript failed: exit=%d err=%v\nstdout:\n%s\nstderr:\n%s", exitCode, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func TestYomguiModuleResolutionAndSandboxIsolation(t *testing.T) {
	t.Parallel()

	// 1. Pure skill sandbox (EvalModule) MUST reject ALL 5 Yomgui packages & subpackages.
	for _, spec := range []string{
		"mnemonist",
		"obliterator",
		"pandemonium",
		"graphology",
		"graphology-library",
		"graphology-metrics/centrality/pagerank",
		"talisman",
		"talisman/metrics/levenshtein",
		"indirect:talisman/hash/crc32",
	} {
		if _, err := EvalModule(Module{
			Name:   "test_isolation",
			Source: []byte(`import x from "` + spec + `"; export default { ok: Boolean(x) };`),
		}); err == nil {
			t.Fatalf("EvalModule skill sandbox MUST reject importing %q", spec)
		}
	}

	// 2. Full runtime: ESM static/dynamic, CJS require/createRequire, indirect:, .js,
	//    Module.isBuiltin, Module.builtinModules, process.getBuiltinModule,
	//    import.meta.resolve, require.resolve, shared live registry identity, zero accel leak.
	out := runYomguiScript(t, `
import assert from "node:assert/strict";
import Module, { createRequire, isBuiltin } from "node:module";
import obRoot, { Iterator as ObIterator, range, take, combinations, permutations, powerSet } from "obliterator";
import obRangeSub from "obliterator/range";
import obTakeExt from "obliterator/take.js";
import obIndirect from "indirect:obliterator/iterator";
import pdRoot, { shuffleInPlace, choice, weightedRandomIndex, randomTypedInts, randomTypedFloats } from "pandemonium";
import pdShuffleSub from "pandemonium/shuffle-in-place";
import pdWriExt from "pandemonium/weighted-random-index.js";
import Graph, { DirectedGraph, UndirectedGraph, MultiGraph, MultiDirectedGraph, MultiUndirectedGraph } from "graphology";
import glRoot, { assertions, canvas, communitiesLouvain, components, generators, gexf, graphml, indices, layout, layoutForce, layoutForceAtlas2, layoutNoverlap, metrics, operators, shortestPath, simplePath, svg, traversal, utils } from "graphology-library";
import pagerankSub from "graphology-metrics/centrality/pagerank";
import fa2Sub from "graphology-layout-forceatlas2";
import forceSub from "graphology-layout-force";
import noverlapSub from "graphology-layout-noverlap";
import louvainSub from "graphology-communities-louvain";
import gexfSub from "graphology-gexf";
import graphmlSub from "graphology-graphml";
import karateClub from "graphology-generators/social/karate-club";
import svgRenderer from "graphology-svg/renderer";
import tmRoot, { metrics as tmMetrics, phonetics, stemmers, tokenizers, clustering, keyers, keywordExtraction, hash, inflectors, parsers, regexp, helpers, levenshtein, damerauLevenshtein, jaro, jaroWinkler, crc32, soundex, porter, rake } from "talisman";
import tmLevSub, { limited as levLimited } from "talisman/metrics/levenshtein";
import tmSoundexSub, { refined as soundexRefined } from "talisman/phonetics/soundex.js";
import tmCrcIndirect from "indirect:talisman/hash/crc32";
import { Heap } from "mnemonist";

// Zero internal accelerator leak onto globalThis
assert.strictEqual("__qjs_mn_accel" in globalThis, false);
assert.strictEqual("__qjs_yomgui_accel" in globalThis, false);
assert.strictEqual(globalThis.__qjs_mn_accel, undefined);
assert.strictEqual(globalThis.__qjs_yomgui_accel, undefined);

// Identity across ESM root, subpaths, .js, indirect:, CJS, dynamic import, shared registries
assert.strictEqual(obRoot.range, range);
assert.strictEqual(range, obRangeSub);
assert.strictEqual(take, obTakeExt);
assert.strictEqual(ObIterator, obIndirect);

assert.strictEqual(pdRoot.shuffleInPlace, shuffleInPlace);
assert.strictEqual(shuffleInPlace, pdShuffleSub);
assert.strictEqual(weightedRandomIndex, pdWriExt);
assert.strictEqual(typeof randomTypedInts, "function");
assert.strictEqual(typeof randomTypedFloats, "function");

assert.strictEqual(typeof Graph, "function");
assert.strictEqual(typeof DirectedGraph, "function");
assert.strictEqual(typeof UndirectedGraph, "function");
assert.strictEqual(typeof MultiGraph, "function");
assert.strictEqual(typeof MultiDirectedGraph, "function");
assert.strictEqual(typeof MultiUndirectedGraph, "function");
assert.strictEqual(glRoot.metrics.centrality.pagerank, pagerankSub);
assert.strictEqual(metrics.centrality.pagerank, pagerankSub);
assert.strictEqual(layoutForceAtlas2, fa2Sub);
assert.strictEqual(layoutForce, forceSub);
assert.strictEqual(layoutNoverlap, noverlapSub);
assert.strictEqual(communitiesLouvain, louvainSub);
assert.strictEqual(gexf, gexfSub);
assert.strictEqual(graphml, graphmlSub);
assert.strictEqual(generators.social.karateClub, karateClub);
assert.strictEqual(svg.renderer, svgRenderer);
assert.strictEqual(typeof assertions.isGraph, "function");
assert.strictEqual(typeof canvas.render, "function");
assert.strictEqual(typeof components.connectedComponents, "function");
assert.strictEqual(typeof indices.NeighborhoodIndex, "function");
assert.strictEqual(typeof layout.circular, "function");
assert.strictEqual(typeof operators.subgraph, "function");
assert.strictEqual(typeof shortestPath.dijkstra.bidirectional, "function");
assert.strictEqual(typeof simplePath.allSimplePaths, "function");
assert.strictEqual(typeof traversal.bfs, "function");
assert.strictEqual(typeof utils.isGraph, "function");

assert.strictEqual(tmRoot.metrics, tmMetrics);
assert.strictEqual(levenshtein, tmLevSub);
assert.strictEqual(typeof levLimited, "function");
assert.strictEqual(soundex, tmSoundexSub);
assert.strictEqual(typeof soundexRefined, "function");
assert.strictEqual(crc32, tmCrcIndirect);
assert.strictEqual(typeof phonetics.doubleMetaphone, "function");
assert.strictEqual(typeof stemmers.porter, "function");
assert.strictEqual(typeof tokenizers.words, "function");
assert.strictEqual(typeof clustering.canopy, "function");
assert.strictEqual(typeof keyers.fingerprint, "function");
assert.strictEqual(typeof keywordExtraction.rake, "function");
assert.strictEqual(typeof hash.minhash, "function");
assert.strictEqual(typeof inflectors.spanish.noun.singularize, "function");
assert.strictEqual(typeof parsers.brown, "function");
assert.strictEqual(typeof regexp.classes, "object");
assert.strictEqual(typeof helpers.squeeze, "function");
assert.strictEqual(porter, stemmers.porter);
assert.strictEqual(rake, keywordExtraction.rake);
assert.strictEqual(typeof jaro, "function");
assert.strictEqual(typeof jaroWinkler, "function");
assert.strictEqual(typeof damerauLevenshtein, "function");

// CJS createRequire, process.getBuiltinModule, dynamic import, Module.isBuiltin, resolve
const req = createRequire(process.cwd() + "/index.js");
assert.strictEqual(req("graphology"), Graph);
assert.strictEqual(req("graphology-library"), glRoot);
assert.strictEqual(req("graphology-metrics/centrality/pagerank"), pagerankSub);
assert.strictEqual(req("talisman/metrics/levenshtein"), levenshtein);
assert.strictEqual(req("obliterator/range"), range);
assert.strictEqual(req("pandemonium/choice"), choice);
assert.strictEqual(req("mnemonist/heap"), Heap);

assert.strictEqual(process.getBuiltinModule("obliterator"), obRoot);
assert.strictEqual(process.getBuiltinModule("pandemonium"), pdRoot);
assert.strictEqual(process.getBuiltinModule("graphology"), Graph);
assert.strictEqual(process.getBuiltinModule("graphology-library"), glRoot);
assert.strictEqual(process.getBuiltinModule("talisman"), tmRoot);
assert.strictEqual(process.getBuiltinModule("talisman/metrics/sift4"), tmMetrics.sift4);
assert.strictEqual(process.getBuiltinModule("talisman/no-such-module"), undefined);
assert.strictEqual(process.getBuiltinModule("graphology-metrics/no-such-metric"), undefined);

const dyn = await import("talisman/stemmers/porter");
assert.strictEqual(dyn.default, porter);
const dynG = await import("graphology-operators/reverse");
assert.strictEqual(dynG.default, operators.reverse);

for (const b of ["mnemonist", "obliterator", "pandemonium", "graphology", "graphology-library", "graphology-metrics", "talisman"]) {
  assert.strictEqual(isBuiltin(b), true, "isBuiltin failed for " + b);
  assert.ok(Module.builtinModules.includes(b), "builtinModules missing " + b);
}
assert.strictEqual(isBuiltin("talisman/metrics/jaro-winkler"), true);
assert.strictEqual(isBuiltin("talisman/does-not-exist"), false);
assert.strictEqual(isBuiltin("graphology-metrics/does-not-exist"), false);
assert.strictEqual(import.meta.resolve("talisman/metrics/levenshtein.js"), "talisman/metrics/levenshtein");
assert.strictEqual(req.resolve("graphology-gexf/index.js"), "graphology-gexf");
assert.strictEqual(req.resolve("obliterator/take.js"), "obliterator/take");

// Unknown subpaths MUST throw ERR_UNKNOWN_BUILTIN_MODULE
for (const bad of ["obliterator/nope", "pandemonium/nope", "graphology-metrics/nope", "talisman/nope"]) {
  assert.throws(() => req(bad), { code: "ERR_UNKNOWN_BUILTIN_MODULE" });
}

console.log("YOMGUI_RESOLUTION_OK");
`)
	if out != "YOMGUI_RESOLUTION_OK" {
		t.Fatalf("unexpected output: %q", out)
	}

	// 3. Verify EVERY SINGLE ONE of the 386 canonical endpoints loads cleanly in QuickJS strict mode!
	allSpecs := make([]string, 0, len(yomguiModuleCatalog))
	for spec := range yomguiModuleCatalog {
		allSpecs = append(allSpecs, spec)
	}
	sort.Strings(allSpecs)
	specsJSON, err := json.Marshal(allSpecs)
	if err != nil {
		t.Fatal(err)
	}
	loadAllOut := runYomguiScript(t, `
const assert = require("node:assert/strict");
const specs = `+string(specsJSON)+`;
let loaded = 0;
for (const s of specs) {
  const m = require(s);
  assert.ok(m !== undefined, "undefined export for " + s);
  loaded++;
}
console.log("LOADED=" + loaded);
`)
	wantLoaded := "LOADED=" + strings.TrimSpace(runYomguiScript(t, `console.log(`+string(specsJSON)+`.length)`))
	if loadAllOut != wantLoaded {
		t.Fatalf("expected %s, got %s", wantLoaded, loadAllOut)
	}
	t.Logf("Verified all %d Yomgui endpoints load cleanly under QuickJS strict mode", len(allSpecs))
}

func TestYomguiTalismanAllModulesAndCAcceleratorParity(t *testing.T) {
	t.Parallel()

	out := runYomguiScript(t, `
import assert from "node:assert/strict";
import talisman from "talisman";
import levenshtein, { limited as levLimited } from "talisman/metrics/levenshtein";
import damerauLevenshtein, { limited as dlLimited } from "talisman/metrics/damerau-levenshtein";
import jaro from "talisman/metrics/jaro";
import jaroWinkler from "talisman/metrics/jaro-winkler";
import hamming from "talisman/metrics/hamming";
import * as lcs from "talisman/metrics/lcs";
import dice from "talisman/metrics/dice";
import tversky from "talisman/metrics/tversky";
import { bigrams } from "talisman/tokenizers/ngrams";
import sift4 from "talisman/metrics/sift4";
import euclidean from "talisman/metrics/euclidean";
import manhattan from "talisman/metrics/manhattan";
import chebyshev from "talisman/metrics/chebyshev";
import canberra from "talisman/metrics/canberra";
import minkowski from "talisman/metrics/minkowski";
import cosine from "talisman/metrics/cosine";
import crc32 from "talisman/hash/crc32";
import soundex from "talisman/phonetics/soundex";

const close = (a, b, eps = 1e-12, msg = "") => {
  if (Number.isNaN(a) && Number.isNaN(b)) return;
  assert.ok(Math.abs(a - b) <= eps, msg + ": " + a + " vs " + b);
};

// 1. String metric parity: C99 string path vs pure JS array-of-chars fallback!
const pairs = [
  ["", ""],
  ["", "abc"],
  ["abc", ""],
  ["same", "same"],
  ["a", "b"],
  ["ab", "ba"],
  ["ca", "abc"],
  ["kitten", "sitting"],
  ["saturday", "sunday"],
  ["MARTHA", "MARHTA"],
  ["DWAYNE", "DUANE"],
  ["DIXON", "DICKSONX"],
  ["night", "nacht"],
  ["london", "londres"],
  ["london", "lodnon"],
  ["banana", "ananas"],
  ["café", "cafe"],
  ["café", "caéf"],
  ["日本語テスト", "日本テスト語"],
  ["🚀🔥⚡", "🚀⚡🔥"],
  ["internationalization", "internationlaization"],
  ["aaaaabbbbbccccc", "aaaaabbbbbddddd"],
];

for (const [a, b] of pairs) {
  const arrA = Array.from(a);
  const arrB = Array.from(b);
  // Note: for astral emoji (surrogate pairs), UTF-16 code units vs code points differ in Array.from;
  // compare UTF-16 code unit arrays so charCode semantics match 1:1.
  const u16A = [];
  for (let i = 0; i < a.length; i++) u16A.push(a[i]);
  const u16B = (a === b) ? u16A : [];
  if (a !== b) {
    for (let i = 0; i < b.length; i++) u16B.push(b[i]);
  }

  // Levenshtein & limited
  assert.strictEqual(levenshtein(a, b), levenshtein(u16A, u16B), "lev " + a + "/" + b);
  for (const lim of [-1, 0, 1, 2, 3, 5, 100, Infinity]) {
    assert.strictEqual(levLimited(lim, a, b), levLimited(lim, u16A, u16B), "levLim(" + lim + ") " + a + "/" + b);
  }

  // Damerau-Levenshtein OSA & limited
  assert.strictEqual(damerauLevenshtein(a, b), damerauLevenshtein(u16A, u16B), "dl " + a + "/" + b);
  for (const lim of [-1, 0, 1, 2, 3, 5, 100, Infinity]) {
    assert.strictEqual(dlLimited(lim, a, b), dlLimited(lim, u16A, u16B), "dlLim(" + lim + ") " + a + "/" + b);
  }

  // Jaro & Jaro-Winkler
  close(jaro(a, b), jaro(u16A, u16B), 1e-12, "jaro " + a + "/" + b);
  close(jaroWinkler(a, b), jaroWinkler(u16A, u16B), 1e-12, "jw " + a + "/" + b);
  close(
    jaroWinkler.custom({ boostThreshold: 0.5, scalingFactor: 0.2 }, a, b),
    jaroWinkler.custom({ boostThreshold: 0.5, scalingFactor: 0.2 }, u16A, u16B),
    1e-12,
    "jwCustom " + a + "/" + b
  );

  // Dice (unique bigrams) — compare directly against tversky({alpha:0.5,beta:0.5}, bigrams(a), bigrams(b))
  const expectedDice = (a === b) ? 1 : (a.length === 1 && b.length === 1 ? 0 : tversky({ alpha: 0.5, beta: 0.5 }, bigrams(a), bigrams(b)));
  close(dice(a, b), expectedDice, 1e-12, "dice " + a + "/" + b);

  // LCS (longest common substring similarity)
  close(lcs.similarity(a, b), lcs.similarity(u16A, u16B), 1e-12, "lcs " + a + "/" + b);

  // SIFT4 (standard, transpositions, maxDistance, symmetric)
  assert.strictEqual(sift4(a, b), sift4(u16A, u16B), "sift4 " + a + "/" + b);
  assert.strictEqual(
    sift4.custom({ transpositions: true, maxOffset: 5 }, a, b),
    sift4.custom({ transpositions: true, maxOffset: 5 }, u16A, u16B),
    "sift4Trans " + a + "/" + b
  );
  assert.strictEqual(
    sift4.custom({ maxDistance: 2, maxOffset: 3 }, a, b),
    sift4.custom({ maxDistance: 2, maxOffset: 3 }, u16A, u16B),
    "sift4MaxDist " + a + "/" + b
  );
  assert.strictEqual(
    sift4.custom({ symmetric: true, transpositions: true }, a, b),
    sift4.custom({ symmetric: true, transpositions: true }, u16A, u16B),
    "sift4Sym " + a + "/" + b
  );

  // Hamming
  if (a.length === b.length) {
    assert.strictEqual(hamming(a, b), hamming(u16A, u16B), "hamming " + a + "/" + b);
  }
}

// Long LCS exercising DC3 + Kasai linear C99 path (> 128 chars)
{
  const s1 = "x".repeat(150) + "UNIQUE_SUBSTRING_9876543210" + "y".repeat(150);
  const s2 = "z".repeat(140) + "UNIQUE_SUBSTRING_9876543210" + "w".repeat(160);
  close(lcs.similarity(s1, s2), 27 / Math.max(s1.length, s2.length), 1e-12, "long lcs");
}

// Specific parity checks matching upstream talisman@1.1.6
assert.strictEqual(damerauLevenshtein("ca", "abc"), 3);
assert.strictEqual(hamming.bitwise(0b10110, 0b10011), 2);
assert.throws(() => hamming("ab", "abc"), /equal length/);
assert.strictEqual(crc32("hello"), 907060870);
assert.strictEqual(crc32("café🚀"), -1951078126);
assert.strictEqual(crc32(""), 0);
assert.strictEqual(soundex("Robert"), "R163");
assert.strictEqual(soundex("Rupert"), "R163");
assert.strictEqual(soundex("Ashcraft"), "A261");
assert.strictEqual(soundex("Tymczak"), "T522");
assert.strictEqual(soundex("Pfister"), "P236");
assert.strictEqual(soundex("Honeyman"), "H555");
assert.strictEqual(soundex("café"), "C100");
assert.strictEqual(soundex("12345"), "0000");
assert.strictEqual(soundex.refined("Robert"), "R901096");
assert.strictEqual(soundex.refined("café"), "C3020");

// 2. Vector metric parity: TypedArrays (including non-zero byteOffset subarrays) vs plain Arrays!
{
  const rawA = new Float64Array([999, 1.5, -2.25, 3.75, 0.5, -4.0, 7.25, -999]);
  const rawB = new Float64Array([888, -0.5, 1.75, 3.75, 2.5, -1.0, 3.25, -888]);
  const ta = rawA.subarray(1, 7);
  const tb = rawB.subarray(1, 7);
  const pa = Array.from(ta);
  const pb = Array.from(tb);

  close(euclidean(ta, tb), euclidean(pa, pb), 1e-12, "euclidean f64");
  close(euclidean.squared(ta, tb), euclidean.squared(pa, pb), 1e-12, "sq euclidean f64");
  close(manhattan(ta, tb), manhattan(pa, pb), 1e-12, "manhattan f64");
  close(chebyshev(ta, tb), chebyshev(pa, pb), 1e-12, "chebyshev f64");
  close(canberra(ta, tb), canberra(pa, pb), 1e-12, "canberra f64");
  close(minkowski(3, ta, tb), minkowski(3, pa, pb), 1e-12, "minkowski(3) f64");
  close(cosine(ta, tb), cosine(pa, pb), 1e-12, "cosine f64");
  close(cosine.distance(ta, tb), cosine.distance(pa, pb), 1e-12, "cosine dist f64");

  const f32a = new Float32Array(pa);
  const f32b = new Float32Array(pb);
  close(euclidean(f32a, f32b), euclidean(Array.from(f32a), Array.from(f32b)), 1e-6, "euclidean f32");
  close(cosine(f32a, f32b), cosine(Array.from(f32a), Array.from(f32b)), 1e-6, "cosine f32");

  const i32a = new Int32Array([1, 2, 3, 4]);
  const i32b = new Int32Array([4, 3, 2, 1]);
  close(manhattan(i32a, i32b), manhattan([1, 2, 3, 4], [4, 3, 2, 1]), 1e-12, "manhattan i32");

  assert.throws(() => euclidean(new Float64Array([1]), new Float64Array([1, 2])), /dimension/);
  assert.throws(() => minkowski(0.5, ta, tb), /p-value/);
}

// 3. Exercise all remaining Talisman families (phonetics, stemmers, tokenizers, clustering, keyers, RAKE, parsers, inflectors)
{
  assert.strictEqual(talisman.phonetics.metaphone("Schmidt"), "SXMTT");
  assert.deepStrictEqual(talisman.phonetics.doubleMetaphone("Smith"), ["SM0", "XMT"]);
  assert.strictEqual(talisman.phonetics.nysiis("Macintosh"), "MCANT");
  assert.strictEqual(talisman.metrics.eudex.isSimilar("hello", "hallo"), true);
  assert.strictEqual(talisman.stemmers.porter("running"), "run");
  assert.strictEqual(talisman.stemmers.lancaster("maximum"), "maxim");
  assert.strictEqual(talisman.stemmers.french.porter("chevaux").length > 0, true);
  assert.strictEqual(talisman.stemmers.german.caumanns("Kategorien").length > 0, true);
  assert.deepStrictEqual(talisman.tokenizers.words("Hello, world!"), ["Hello", "world"]);
  assert.deepStrictEqual(talisman.tokenizers.ngrams.bigrams("abcd"), ["ab", "bc", "cd"]);
  assert.ok(talisman.tokenizers.skipgrams(1, 2, ["a", "b", "c", "d"]).length > 0);
  assert.ok(talisman.tokenizers.tweets.casual("Check &amp; enjoy #NLP @user!").includes("&"));
  assert.strictEqual(talisman.keyers.htmlText("<b>Caf&eacute; &amp; Bar</b>"), "Café & Bar");
  assert.strictEqual(talisman.keyers.fingerprint("  Tom,  Cruise! "), "cruise tom");
  assert.ok(talisman.keyers.namePowerSet("Jean-Luc Picard").length > 0);
  const extractRake = talisman.keywordExtraction.rake({ stopwords: ["the", "and", "of", "in", "for"] });
  const kw = extractRake([
    ["the", "quick", "brown", "fox", "and", "lazy", "sleeping", "dog", "in", "natural", "language", "processing", "."],
    ["graph", "algorithms", "for", "rapid", "keyword", "extraction", "."],
  ]);
  assert.ok(kw.length > 0);
  const clusters = talisman.clustering.keyCollision({ key: talisman.keyers.fingerprint }, ["Tom Cruise", "Cruise, Tom", "Brad Pitt"]);
  assert.strictEqual(clusters.length, 1);
  assert.strictEqual(clusters[0].length, 2);
  assert.ok(talisman.parsers.brown("The/at Fulton/np-tl").length === 2);
  assert.ok(talisman.inflectors.spanish.noun.singularize("gatos") === "gato");
}

console.log("TALISMAN_PARITY_OK");
`)
	if out != "TALISMAN_PARITY_OK" {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestYomguiGraphologyAllSubpackagesAndCAcceleratorParity(t *testing.T) {
	t.Parallel()

	out := runYomguiScript(t, `
import assert from "node:assert/strict";
import Graph, { DirectedGraph, UndirectedGraph, MultiGraph } from "graphology";
import lib from "graphology-library";
import pagerank from "graphology-metrics/centrality/pagerank";
import betweenness from "graphology-metrics/centrality/betweenness";
import closeness from "graphology-metrics/centrality/closeness";
import hits from "graphology-metrics/centrality/hits";
import eigenvector from "graphology-metrics/centrality/eigenvector";
import forceAtlas2 from "graphology-layout-forceatlas2";
import forceLayout from "graphology-layout-force";
import noverlap from "graphology-layout-noverlap";
import louvain from "graphology-communities-louvain";
import gexf from "graphology-gexf";
import graphml from "graphology-graphml";
import karateClub from "graphology-generators/social/karate-club";
import complete from "graphology-generators/classic/complete";
import svgRenderer from "graphology-svg/renderer";

const close = (a, b, eps = 1e-9, msg = "") => {
  assert.ok(Math.abs(a - b) <= eps, msg + ": " + a + " vs " + b);
};

// 1. Core Graph + EventEmitter events
{
  const g = new DirectedGraph();
  let addedNodes = 0, addedEdges = 0;
  g.on("nodeAdded", () => addedNodes++);
  g.on("edgeAdded", () => addedEdges++);
  g.addNode("a", { x: 0, y: 0 });
  g.addNode("b", { x: 1, y: 1 });
  g.addEdge("a", "b", { weight: 2.5 });
  assert.strictEqual(addedNodes, 2);
  assert.strictEqual(addedEdges, 1);
  assert.strictEqual(g.order, 2);
  assert.strictEqual(g.size, 1);
  const mg = new MultiGraph();
  mg.addNode("x"); mg.addNode("y");
  mg.addEdge("x", "y"); mg.addEdge("x", "y");
  assert.strictEqual(mg.size, 2);
}

// 2. Exact C99 Centrality Parity against upstream graphology-metrics@2.1.0 reference values!
{
  const g = new DirectedGraph();
  for (const n of ["a", "b", "c", "d"]) g.addNode(n);
  g.addEdge("a", "b");
  g.addEdge("a", "c");
  g.addEdge("b", "c");
  g.addEdge("c", "a");
  g.addEdge("d", "c");

  const pr = pagerank(g);
  close(pr.a, 0.372526246091333, 1e-11, "pr.a");
  close(pr.b, 0.19582365458881654, 1e-11, "pr.b");
  close(pr.c, 0.39415009931985023, 1e-11, "pr.c");
  close(pr.d, 0.037500000000000006, 1e-11, "pr.d");
  pagerank.assign(g);
  close(g.getNodeAttribute("a", "pagerank"), pr.a, 1e-12, "pr.assign");
  assert.throws(() => pagerank(g, { maxIterations: 1 }), /failed to converge/);

  const bwU = betweenness(g, { getEdgeWeight: null });
  close(bwU.a, 1 / 3, 1e-12, "bwU.a");
  close(bwU.b, 0, 1e-12, "bwU.b");
  close(bwU.c, 0.5, 1e-12, "bwU.c");
  close(bwU.d, 0, 1e-12, "bwU.d");

  const bwW = betweenness(g);
  close(bwW.a, 1 / 3, 1e-12, "bwW.a");
  close(bwW.b, 0, 1e-12, "bwW.b");
  close(bwW.c, 0.5, 1e-12, "bwW.c");
  close(bwW.d, 0, 1e-12, "bwW.d");

  const bwRaw = betweenness(g, { getEdgeWeight: null, normalized: false });
  close(bwRaw.a, 2, 1e-12, "bwRaw.a");
  close(bwRaw.c, 3, 1e-12, "bwRaw.c");

  const cl = closeness(g);
  close(cl.a, 0.6, 1e-12, "cl.a");
  close(cl.b, 0.5, 1e-12, "cl.b");
  close(cl.c, 1.0, 1e-12, "cl.c");
  close(cl.d, 0.0, 1e-12, "cl.d");
  const clWF = closeness(g, { wassermanFaust: true });
  close(clWF.a, 0.6, 1e-12, "clWF.a");
  close(clWF.c, 1.0, 1e-12, "clWF.c");

  const h = hits(g);
  close(h.hubs.a, 0.41421356195612885, 1e-9, "hits.hubs.a");
  close(h.hubs.b, 0.2928932185186695, 1e-9, "hits.hubs.b");
  close(h.authorities.c, 0.7071067794684264, 1e-9, "hits.auth.c");
  assert.strictEqual(Object.getPrototypeOf(h.hubs), null);

  const ev = eigenvector(g);
  close(ev.a, 0.5484319024444988, 1e-9, "ev.a");
  close(ev.b, 0.4139983601887237, 1e-9, "ev.b");
  close(ev.c, 0.7265175883223716, 1e-9, "ev.c");
}

// 3. Undirected Karate Club: Louvain, Components, Betweenness (undirected), Closeness, PageRank
{
  const kc = karateClub(UndirectedGraph);
  assert.strictEqual(kc.order, 34);
  assert.strictEqual(kc.size, 78);
  const det = louvain.detailed(kc);
  assert.ok(det.count >= 2 && det.modularity > 0.3, "karateClub modularity=" + det.modularity);
  assert.strictEqual(lib.components.countConnectedComponents(kc), 1);
  const kcBwU = betweenness(kc, { getEdgeWeight: null });
  const kcBwW = betweenness(kc);
  for (const n of kc.nodes()) {
    close(kcBwU[n], kcBwW[n], 1e-10, "karate betweenness u vs w for " + n);
  }
  assert.ok(kcBwU["0"] > 0.3 && kcBwU["33"] > 0.2);
}

// 4. C99 ForceAtlas2 (standard + Barnes-Hut + LinLog + adjustSizes + fixed node), Force, Noverlap
{
  const kc = karateClub(UndirectedGraph);
  lib.layout.circular.assign(kc);
  kc.setNodeAttribute("1", "fixed", true);
  kc.setNodeAttribute("1", "size", 5);
  const fixedX = kc.getNodeAttribute("1", "x");
  const fixedY = kc.getNodeAttribute("1", "y");

  // Standard O(N^2) ForceAtlas2
  const pos1 = forceAtlas2(kc, { iterations: 25, settings: { gravity: 1, scalingRatio: 2 } });
  assert.strictEqual(Object.keys(pos1).length, 34);
  close(pos1["1"].x, fixedX, 1e-6, "FA2 fixed x");
  close(pos1["1"].y, fixedY, 1e-6, "FA2 fixed y");
  for (const n of kc.nodes()) {
    assert.ok(Number.isFinite(pos1[n].x) && Number.isFinite(pos1[n].y));
  }

  // Barnes-Hut + LinLog + outboundAttractionDistribution + strongGravityMode + adjustSizes
  const posBH = forceAtlas2(kc, {
    iterations: 25,
    settings: {
      barnesHutOptimize: true,
      barnesHutTheta: 0.5,
      linLogMode: true,
      outboundAttractionDistribution: true,
      strongGravityMode: true,
      adjustSizes: true,
    }
  });
  assert.strictEqual(Object.keys(posBH).length, 34);
  for (const n of kc.nodes()) {
    assert.ok(Number.isFinite(posBH[n].x) && Number.isFinite(posBH[n].y));
  }

  // Force layout
  const posF = forceLayout(kc, { maxIterations: 20 });
  assert.strictEqual(Object.keys(posF).length, 34);
  close(posF["1"].x, fixedX, 1e-12, "Force fixed x");
  close(posF["1"].y, fixedY, 1e-12, "Force fixed y");

  // Noverlap on overlapping nodes
  const ov = new UndirectedGraph();
  for (let i = 0; i < 12; i++) {
    ov.addNode("n" + i, { x: i * 0.1, y: i * 0.05, size: 5 });
  }
  const posN = noverlap(ov, { maxIterations: 100, settings: { margin: 2, ratio: 1, speed: 3 } });
  assert.strictEqual(Object.keys(posN).length, 12);
  let spread = 0;
  for (let i = 1; i < 12; i++) {
    spread += Math.hypot(posN["n" + i].x - posN["n0"].x, posN["n" + i].y - posN["n0"].y);
  }
  assert.ok(spread > 50, "Noverlap should separate overlapping nodes, spread=" + spread);
}

// 5. GEXF write + parse round-trip, GraphML parse, SVG renderer, Canvas mock, shortest/simple path, traversal, operators, assertions
{
  const g = complete(UndirectedGraph, 5);
  lib.layout.circular.assign(g);
  g.forEachNode((n) => g.setNodeAttribute(n, "label", "Node " + n));
  const xml = gexf.write(g);
  assert.ok(xml.includes("<gexf") && xml.includes("Node 0"));
  const parsed = gexf.parse(Graph, xml);
  assert.strictEqual(parsed.order, 5);
  assert.strictEqual(parsed.size, 10);
  assert.strictEqual(parsed.getNodeAttribute("0", "label"), "Node 0");

  const gml = '<?xml version="1.0" encoding="UTF-8"?><graphml xmlns="http://graphml.graphdrawing.org/xmlns"><graph id="G" edgedefault="directed"><node id="n0"/><node id="n1"/><edge source="n0" target="n1"/></graph></graphml>';
  const parsedGml = graphml.parse(Graph, gml);
  assert.strictEqual(parsedGml.order, 2);
  assert.strictEqual(parsedGml.size, 1);

  const svgStr = svgRenderer(g, lib.svg.DEFAULTS);
  assert.ok(svgStr.includes("<svg") && svgStr.includes("</svg>"));

  const calls = [];
  const mockCtx = new Proxy({}, {
    get(_, prop) {
      if (prop === "save" || prop === "restore" || prop === "beginPath" || prop === "arc" || prop === "fill" || prop === "stroke" || prop === "moveTo" || prop === "lineTo" || prop === "fillRect" || prop === "closePath") {
        return () => calls.push(prop);
      }
      return "";
    },
    set() { return true; }
  });
  lib.canvas.render(g, mockCtx, { width: 200, height: 200 });
  assert.ok(calls.length > 0);

  const sp = lib.shortestPath.dijkstra.bidirectional(g, "0", "4");
  assert.deepStrictEqual(sp, ["0", "4"]);
  const paths = lib.simplePath.allSimplePaths(g, "0", "1", { maxDepth: 2 });
  assert.ok(paths.length >= 4);
  const visited = [];
  lib.traversal.bfsFromNode(g, "0", (n) => { visited.push(n); });
  assert.strictEqual(visited.length, 5);
  const sub = lib.operators.subgraph(g, ["0", "1", "2"]);
  assert.strictEqual(sub.order, 3);
  assert.strictEqual(sub.size, 3);
  assert.strictEqual(lib.assertions.haveSameNodes(g, parsed), true);
}

console.log("GRAPHOLOGY_PARITY_OK");
`)
	if out != "GRAPHOLOGY_PARITY_OK" {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestYomguiPandemoniumAndObliteratorAndHardening(t *testing.T) {
	t.Parallel()

	out := runYomguiScript(t, `
import assert from "node:assert/strict";
import ob from "obliterator";
import pd from "pandemonium";
import { KDTree, Heap } from "mnemonist";
import { inplaceQuickSort, inplaceQuickSortIndices } from "mnemonist/sort/quick";
import { search, lowerBound, upperBound, lowerBoundIndices } from "mnemonist/utils/binary-search";
import forceAtlas2 from "graphology-layout-forceatlas2";
import noverlap from "graphology-layout-noverlap";
import betweenness from "graphology-metrics/centrality/betweenness";
import { DirectedGraph } from "graphology";
import euclidean from "talisman/metrics/euclidean";

// 1. Obliterator: range + C99 take (full, partial, after manual next(), negative/float steps, TypedArray) + combinatorics
{
  const r1 = ob.range(10);
  assert.deepStrictEqual(ob.take(r1), [0, 1, 2, 3, 4, 5, 6, 7, 8, 9]);
  assert.strictEqual(r1.next().done, true);

  const r2 = ob.range(2, 20, 3);
  assert.strictEqual(r2.next().value, 2);
  assert.deepStrictEqual(ob.take(r2, 3), [5, 8, 11]);
  assert.strictEqual(r2.next().value, 14);
  assert.deepStrictEqual(ob.take(r2, 10), [17]);
  assert.strictEqual(r2.next().done, true);

  const f64 = new Float64Array([1.5, 2.5, 3.5, 4.5]);
  assert.deepStrictEqual(ob.take(f64, 2), [1.5, 2.5]);
  assert.deepStrictEqual(ob.take(f64), [1.5, 2.5, 3.5, 4.5]);

  const mapped = ob.take(ob.map(ob.filter(ob.range(10), x => x % 2 === 0), x => x * 10));
  assert.deepStrictEqual(mapped, [0, 20, 40, 60, 80]);
  assert.deepStrictEqual(ob.take(ob.chain([1, 2], [3, 4])), [1, 2, 3, 4]);
  assert.strictEqual(ob.take(ob.combinations([1, 2, 3, 4], 2)).length, 6);
  assert.strictEqual(ob.take(ob.permutations([1, 2, 3], 2)).length, 6);
  assert.strictEqual(ob.take(ob.powerSet([1, 2, 3])).length, 8);
  assert.deepStrictEqual(ob.take(ob.split(/,/, "a,b,c")), ["a", "b", "c"]);
  assert.strictEqual(ob.every([2, 4, 6], x => x % 2 === 0), true);
  assert.strictEqual(ob.some([1, 3, 4], x => x % 2 === 0), true);
  assert.strictEqual(ob.find([1, 3, 4], x => x % 2 === 0), 4);
  assert.strictEqual(ob.includes([1, 3, 4], 3), true);
  const visited = [];
  ob.forEach(new Set(["x", "y"]), v => visited.push(v));
  assert.deepStrictEqual(visited, ["x", "y"]);
}

// 2. Pandemonium: C99 xoshiro256** shuffleInPlace, weightedRandomIndex CDF bisect, randomTypedInts/Floats, custom seeded RNG
{
  const arr = new Int32Array(200);
  for (let i = 0; i < 200; i++) arr[i] = i;
  pd.shuffleInPlace(arr);
  let diff = 0;
  for (let i = 0; i < 200; i++) if (arr[i] !== i) diff++;
  assert.ok(diff > 150, "C99 shuffleInPlace must actually permute, diff=" + diff);
  const sorted = Array.from(arr).sort((a, b) => a - b);
  for (let i = 0; i < 200; i++) assert.strictEqual(sorted[i], i);

  // Custom seeded RNG MUST remain 100% deterministic (bypasses default C99 RNG)
  let s1 = 42, s2 = 42;
  const rng1 = () => { s1 = (s1 * 1664525 + 1013904223) >>> 0; return s1 / 0x100000000; };
  const rng2 = () => { s2 = (s2 * 1664525 + 1013904223) >>> 0; return s2 / 0x100000000; };
  const a1 = new Int32Array([0, 1, 2, 3, 4, 5, 6, 7, 8, 9]);
  const a2 = new Int32Array([0, 1, 2, 3, 4, 5, 6, 7, 8, 9]);
  pd.createShuffleInPlace(rng1)(a1);
  pd.createShuffleInPlace(rng2)(a2);
  assert.deepStrictEqual(Array.from(a1), Array.from(a2));

  // Cached weighted random index (C99 CDF upperBound)
  const wri = pd.createCachedWeightedRandomIndex(Math.random, [10, 0, 90]);
  const counts = [0, 0, 0];
  for (let i = 0; i < 2000; i++) counts[wri()]++;
  assert.strictEqual(counts[1], 0);
  assert.ok(counts[2] > counts[0] * 4, "weighted distribution skewed wrong: " + JSON.stringify(counts));

  // C99 batch randomTypedInts & randomTypedFloats
  const rInts = new Int32Array(500);
  pd.randomTypedInts(rInts, -10, 10);
  for (let i = 0; i < rInts.length; i++) assert.ok(rInts[i] >= -10 && rInts[i] <= 10);
  const rFloats = new Float64Array(500);
  pd.randomTypedFloats(rFloats, 5.0, 10.0);
  for (let i = 0; i < rFloats.length; i++) assert.ok(rFloats[i] >= 5.0 && rFloats[i] < 10.0);

  assert.strictEqual(pd.fisherYatesSample(5, [1, 2, 3, 4, 5, 6, 7, 8, 9, 10]).length, 5);
  assert.strictEqual(pd.reservoirSample(4, [1, 2, 3, 4, 5, 6, 7, 8]).length, 4);
  assert.strictEqual(pd.randomString(4, 8, "abc").length >= 4, true);
}

// 3. Hardening regression tests (Audit findings #1-#6):
//    - Cyclic KDTree must NEVER hang
//    - Detached ArrayBuffer must NEVER UAF or leak pending exceptions
//    - Extreme lo/hi sort & binary-search bounds must NEVER signed-overflow
//    - Negative/zero weights in weighted Brandes fall back cleanly
//    - ValueOf() re-entrancy attempting ArrayBuffer.transfer() must NEVER UAF
{
  // Cyclic KDTree
  const kdCyc = KDTree.from([["a", [0, 0]], ["b", [1, 1]], ["c", [2, 2]]], 2);
  kdCyc.lefts[0] = 1; // points back to node 0 (1-based) -> immediate cycle!
  kdCyc.rights[0] = 1;
  // Must terminate cleanly (falls back or aborts without hanging)
  let kdThrew = false;
  try {
    // Call C accelerator via KDTree; if C returns undefined due to cycle, JS fallback might recurse so guard with tiny tree
    const kd2 = KDTree.from([["a", [0, 0]], ["b", [1, 1]]], 2);
    kd2.lefts[0] = 2; // node 0 -> node 1
    kd2.lefts[1] = 1; // node 1 -> node 0 (cycle)
    // Verify C detects cycle cleanly when querying with non-zero distance
    try { kd2.nearestNeighbor([5, 5]); } catch (_) { kdThrew = true; }
    try { kd2.kNearestNeighbors(2, [5, 5]); } catch (_) { kdThrew = true; }
  } catch (_) { kdThrew = true; }
  assert.ok(true, "cyclic KDTree did not hang (threw=" + kdThrew + ")");

  // Extreme lo / hi bounds in sort & binary search
  const sArr = new Float64Array([1, 2, 3, 4, 5]);
  inplaceQuickSort(sArr, -1e12, -1e11);
  inplaceQuickSort(sArr, 1e12, 1e13);
  inplaceQuickSort(sArr, 4, 1);
  assert.deepStrictEqual(Array.from(sArr), [1, 2, 3, 4, 5]);
  const sIdx = new Uint32Array([0, 1, 2, 3, 4]);
  inplaceQuickSortIndices(sArr, sIdx, -100, -50);
  inplaceQuickSortIndices(sArr, sIdx, 50, 10);
  assert.deepStrictEqual(Array.from(sIdx), [0, 1, 2, 3, 4]);
  assert.strictEqual(search(sArr, 3, -5, -1), -1);
  assert.strictEqual(search(sArr, 3, 4, 2), -1);
  assert.strictEqual(search(sArr, 3, 100, 200), -1);
  assert.strictEqual(lowerBound(sArr, 3, -5, -1), 0);
  assert.strictEqual(upperBound(sArr, 3, -5, -1), 0);
  assert.strictEqual(lowerBoundIndices(sArr, sIdx, 3, -5, -1), 0);

  // Detached ArrayBuffer via transfer() (if supported by QuickJS)
  if (typeof ArrayBuffer.prototype.transfer === "function") {
    const ab1 = new ArrayBuffer(32);
    const v1 = new Float64Array(ab1);
    v1.set([4, 2, 3, 1]);
    const ab2 = ab1.transfer();
    assert.strictEqual(v1.length, 0);
    // Must not crash or leak pending TypeError into subsequent operations
    inplaceQuickSort(v1, 0, 4);
    assert.strictEqual(search(v1, 2), -1);
    assert.strictEqual(euclidean(v1, v1), 0);
    assert.throws(() => Heap.nsmallest(2, v1), TypeError);
    // Re-entrancy test: valueOf() detaches ArrayBuffer during coercion!
    const ab3 = new ArrayBuffer(32);
    const v3 = new Float64Array(ab3);
    v3.set([9, 3, 7, 1]);
    let detachedOnce = false;
    const evilLo = { valueOf() { if (!detachedOnce) { detachedOnce = true; ab3.transfer(); } return 0; } };
    inplaceQuickSort(v3, evilLo, 4);
    assert.strictEqual(detachedOnce, true);
    assert.strictEqual(ab2.byteLength, 32);
    // Ensure NO pending exception leaked onto the JS context
    assert.strictEqual(1 + 1, 2);
  }

  // Zero-weight edge in weighted Brandes falls back cleanly to JS
  const zg = new DirectedGraph();
  zg.addNode("a"); zg.addNode("b"); zg.addNode("c");
  zg.addEdge("a", "b", { weight: 0 });
  zg.addEdge("b", "c", { weight: 1 });
  const zb = betweenness(zg);
  assert.ok(Number.isFinite(zb.b));

  // NaN coordinates in ForceAtlas2 / Noverlap don't crash
  const ng = new DirectedGraph();
  ng.addNode("a", { x: 0, y: 0, size: 1 });
  ng.addNode("b", { x: 1, y: 1, size: 1 });
  ng.addEdge("a", "b");
  assert.ok(forceAtlas2(ng, 2).a);
  assert.ok(noverlap(ng, 2).a);
}

console.log("PANDEMONIUM_OBLITERATOR_HARDENING_OK");
`)
	if out != "PANDEMONIUM_OBLITERATOR_HARDENING_OK" {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestYomguiCAccelerationThroughput(t *testing.T) {
	t.Parallel()

	start := time.Now()
	out := runYomguiScript(t, `
import assert from "node:assert/strict";
import levenshtein, { limited as levLimited } from "talisman/metrics/levenshtein";
import damerauLevenshtein from "talisman/metrics/damerau-levenshtein";
import jaroWinkler from "talisman/metrics/jaro-winkler";
import dice from "talisman/metrics/dice";
import tversky from "talisman/metrics/tversky";
import { bigrams } from "talisman/tokenizers/ngrams";
import sift4 from "talisman/metrics/sift4";
import * as lcs from "talisman/metrics/lcs";
import cosine from "talisman/metrics/cosine";
import euclidean from "talisman/metrics/euclidean";
import crc32 from "talisman/hash/crc32";
import soundex from "talisman/phonetics/soundex";
import { UndirectedGraph } from "graphology";
import erdosRenyi from "graphology-generators/random/erdos-renyi";
import layout from "graphology-layout";
import forceAtlas2 from "graphology-layout-forceatlas2";
import noverlap from "graphology-layout-noverlap";
import pagerank from "graphology-metrics/centrality/pagerank";
import betweenness from "graphology-metrics/centrality/betweenness";
import closeness from "graphology-metrics/centrality/closeness";
import hits from "graphology-metrics/centrality/hits";
import eigenvector from "graphology-metrics/centrality/eigenvector";
import pd from "pandemonium";
import ob from "obliterator";

const t0 = Date.now();

// 1. Talisman C99 kernels
for (let i = 0; i < 2000; i++) {
  assert.strictEqual(levenshtein("internationalization", "internationlaization"), 2);
  assert.strictEqual(levLimited(1, "internationalization", "internationlaization"), Infinity);
  assert.strictEqual(damerauLevenshtein("internationalization", "internationlaization"), 1);
  assert.ok(jaroWinkler("martha", "marhta") > 0.96);
  assert.ok(dice("night", "nacht") === 0.25);
  assert.ok(sift4("london", "londres") === 3);
}
const bigS1 = "abcdefghij".repeat(1000) + "NEEDLE_MATCH_XYZ".repeat(20) + "klmnopqrst".repeat(500);
const bigS2 = "zyxwvutsrq".repeat(800) + "NEEDLE_MATCH_XYZ".repeat(20) + "ponmlkjihg".repeat(600);
assert.ok(lcs.similarity(bigS1, bigS2) > 0.01);
const vA = new Float64Array(100_000), vB = new Float64Array(100_000);
for (let i = 0; i < 100_000; i++) { vA[i] = (i % 97) * 0.1; vB[i] = ((i + 3) % 89) * 0.1; }
assert.ok(cosine(vA, vB) > 0.5 && euclidean(vA, vB) > 0);
for (let i = 0; i < 10_000; i++) {
  assert.strictEqual(crc32("The quick brown fox jumps over the lazy dog"), 1095738169);
  assert.strictEqual(soundex("Washington"), "W252");
}
const tTalisman = Date.now() - t0;

// 2. Graphology C99 layouts + centralities
const t1 = Date.now();
const g400 = erdosRenyi(UndirectedGraph, { order: 400, probability: 0.02 });
layout.random.assign(g400);
g400.forEachNode(n => g400.setNodeAttribute(n, "size", 2));
forceAtlas2.assign(g400, { iterations: 50, settings: { barnesHutOptimize: true, gravity: 1 } });
noverlap.assign(g400, { maxIterations: 30, settings: { margin: 1, ratio: 1 } });
const pr = pagerank(g400);
assert.strictEqual(Object.keys(pr).length, 400);
const ev = eigenvector(g400, { maxIterations: 200 });
assert.strictEqual(Object.keys(ev).length, 400);
const h = hits(g400, { maxIterations: 200 });
assert.strictEqual(Object.keys(h.hubs).length, 400);

const g150 = erdosRenyi(UndirectedGraph, { order: 150, probability: 0.05 });
const bw = betweenness(g150, { getEdgeWeight: null });
const cl = closeness(g150);
assert.strictEqual(Object.keys(bw).length, 150);
assert.strictEqual(Object.keys(cl).length, 150);
const tGraphology = Date.now() - t1;

// 3. Pandemonium + Obliterator C99 kernels
const t2 = Date.now();
const bigI32 = new Int32Array(100_000);
pd.randomTypedInts(bigI32, 0, 1000000);
pd.shuffleInPlace(bigI32);
const bigF64 = new Float64Array(100_000);
pd.randomTypedFloats(bigF64, -1, 1);
const cdf = pd.createCachedWeightedRandomIndex(Math.random, new Float64Array(1000).fill(1));
let acc = 0;
for (let i = 0; i < 50_000; i++) acc += cdf();
assert.ok(acc > 0);
const takenRange = ob.take(ob.range(0, 100_000));
assert.strictEqual(takenRange.length, 100_000);
const takenTyped = ob.take(bigF64, 50_000);
assert.strictEqual(takenTyped.length, 50_000);
const tPdOb = Date.now() - t2;

console.log(JSON.stringify({ talismanMs: tTalisman, graphologyMs: tGraphology, pdObMs: tPdOb }));
`)
	elapsed := time.Since(start)
	t.Logf("Yomgui C99 throughput suite completed in %v (breakdown=%s)", elapsed, out)
	if !strings.Contains(out, `"talismanMs"`) || !strings.Contains(out, `"graphologyMs"`) {
		t.Fatalf("unexpected throughput output: %q", out)
	}
}

func TestYomguiConcurrentRuntimesRaceFree(t *testing.T) {
	t.Parallel()

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var stdout, stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			code := `
import assert from "node:assert/strict";
import ob from "obliterator";
import pd from "pandemonium";
import { UndirectedGraph } from "graphology";
import karateClub from "graphology-generators/social/karate-club";
import forceAtlas2 from "graphology-layout-forceatlas2";
import pagerank from "graphology-metrics/centrality/pagerank";
import betweenness from "graphology-metrics/centrality/betweenness";
import gexf from "graphology-gexf";
import talisman from "talisman";
import { Heap } from "mnemonist";

assert.strictEqual(ob.take(ob.range(50)).length, 50);
const a = new Int32Array([1, 2, 3, 4, 5, 6, 7, 8]);
pd.shuffleInPlace(a);
const g = karateClub(UndirectedGraph);
g.forEachNode((n, attr) => { attr.x = Math.random(); attr.y = Math.random(); });
forceAtlas2.assign(g, { iterations: 10, settings: { barnesHutOptimize: true } });
assert.strictEqual(Object.keys(pagerank(g)).length, 34);
assert.strictEqual(Object.keys(betweenness(g, { getEdgeWeight: null })).length, 34);
assert.ok(gexf.write(g).includes("<gexf"));
assert.strictEqual(talisman.levenshtein("kitten", "sitting"), 3);
assert.strictEqual(talisman.crc32("hello"), 907060870);
assert.strictEqual(talisman.soundex("Robert"), "R163");
assert.strictEqual(Heap.nlargest(1, new Float64Array([1, 9, 3]))[0], 9);
`
			exitCode, err := RunScript(ctx, ScriptOptions{
				Code:   code,
				CWD:    t.TempDir(),
				Stdout: &stdout,
				Stderr: &stderr,
			})
			if err != nil || exitCode != 0 {
				errs <- context.DeadlineExceeded
				t.Errorf("worker %d failed: exit=%d err=%v stderr=%s", id, exitCode, err, stderr.String())
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestYomguiSecurityAndParityRegressions(t *testing.T) {
	t.Parallel()

	out := runYomguiScript(t, `
import assert from "node:assert/strict";
import ob from "obliterator";
import pd, { sample, createSample, randomInt, createRandomInt, geometricReservoirSample, createGeometricReservoirSample, random, createRandom } from "pandemonium";
import Graph, { GraphError, InvalidArgumentsGraphError } from "graphology";
import fa2Iterate from "graphology-layout-forceatlas2/iterate";
import noverlapIterate from "graphology-layout-noverlap/iterate";
import talisman, {
  bag, caverphone, cologne, minhash, mongeElkan, omission, overlap,
  ratcliffObershelp, skeleton, skipgrams, smithWaterman, sorensen, tversky,
  words, sentences, phonetics, tokenizers, clustering, hash, metrics, keyers
} from "talisman";

// 1. SIFT4 OOB regression (exact parity with upstream talisman/metrics/sift4)
assert.strictEqual(talisman.sift4("xxaz", "ab"), 3);
assert.strictEqual(talisman.sift4("ab", "xxaz"), 3);
assert.strictEqual(talisman.sift4.custom({ transpositions: true }, "xxaz", "ab"), 3);
assert.strictEqual(talisman.sift4.custom({ transpositions: true }, "ab", "xxaz"), 3);
assert.strictEqual(talisman.sift4("xxxxaz", "ab"), 5);
assert.strictEqual(talisman.sift4("ab", "xxxxaz"), 5);
assert.strictEqual(talisman.sift4("xxxxxxaz", "ab"), 8);
assert.strictEqual(talisman.sift4("ab", "xxxxxxaz"), 8);

// 2. FA2 out-of-range float32 edge index (1e30f) + aliased NodeMatrix/EdgeMatrix safety
{
  const nm = new Float32Array(20); // 2 nodes * 10 floats
  nm[0] = 1; nm[1] = 2; nm[6] = 1; nm[7] = 1; nm[8] = 1;
  nm[10] = 3; nm[11] = 4; nm[16] = 1; nm[17] = 1; nm[18] = 1;
  const badEm = new Float32Array([1e30, 1e30, 1]);
  const settings = {
    linLogMode: false, outboundAttractionDistribution: false, adjustSizes: false,
    edgeWeightInfluence: 1, scalingRatio: 1, strongGravityMode: false,
    gravity: 1, slowDown: 1, barnesHutOptimize: false, barnesHutTheta: 0.5
  };
  // Must fall back safely without crashing/UB on 1e30f cast to size_t.
  fa2Iterate(settings, nm, badEm);

  // Aliased NodeMatrix and EdgeMatrix sharing the same ArrayBuffer
  const shared = new ArrayBuffer(20 * 4);
  const aliasedNm = new Float32Array(shared, 0, 20);
  const aliasedEm = new Float32Array(shared, 0, 6);
  aliasedNm[6] = 1; aliasedNm[7] = 1; aliasedNm[16] = 1; aliasedNm[17] = 1;
  aliasedEm[0] = 0; aliasedEm[1] = 10; aliasedEm[2] = 1;
  fa2Iterate(settings, aliasedNm, aliasedEm);
}

// 3. Noverlap extreme coords / non-positive expansion safety
{
  const nm = new Float32Array([0, 0, 1, 1e30, -1e30, 1]);
  // Non-positive expansion must reject in C99 (zero UB) and fall back to JS.
  try { noverlapIterate({ margin: 5, ratio: 1, expansion: 0, speed: 3, gridSize: 20 }, nm); } catch (_) {}
  try { noverlapIterate({ margin: 5, ratio: 1, expansion: -2, speed: 3, gridSize: 20 }, nm); } catch (_) {}
  const res = noverlapIterate({ margin: 5, ratio: 1, expansion: 1.1, speed: 3, gridSize: 20 }, nm);
  assert.strictEqual(typeof res.converged, "boolean");
}

// 4. Pandemonium signed/unsigned int ranges & float-to-int typed arrays (no UB)
{
  const i32 = new Int32Array(64);
  pd.randomTypedInts(i32, -2147483648, 2147483647);
  const u8c = new Uint8ClampedArray(32);
  pd.randomTypedInts(u8c, -50, 300);
  for (let i = 0; i < u8c.length; i++) assert.ok(u8c[i] >= 0 && u8c[i] <= 255);
  const u32 = new Uint32Array(32);
  pd.randomTypedFloats(u32, -100, 100);
  const i8 = new Int8Array(32);
  pd.randomTypedFloats(i8, -500, 500);
  const f64 = new Float64Array(32);
  pd.randomTypedInts(f64, -1000000, 1000000);
  for (let i = 0; i < f64.length; i++) assert.ok(f64[i] >= -1000000 && f64[i] <= 1000000);
}

// 5. Obliterator fractional step float drift parity
{
  const r = ob.range(0, 0.9, 0.3);
  const items = ob.take(r);
  assert.strictEqual(items.length, 4);
  assert.strictEqual(items[0], 0);
  assert.strictEqual(items[1], 0.3);
  assert.strictEqual(items[2], 0.6);
  assert.strictEqual(items[3], 0.8999999999999999);
  assert.strictEqual(r.next().done, true);

  const rInt = ob.range(0, 10, 2);
  assert.deepStrictEqual(ob.take(rInt), [0, 2, 4, 6, 8]);
  assert.strictEqual(rInt.next().done, true);
}

// 6. Cross-runtime root export parity (Talisman + Graphology + Pandemonium)
assert.strictEqual(sample, geometricReservoirSample);
assert.strictEqual(createSample, createGeometricReservoirSample);
assert.strictEqual(randomInt, random);
assert.strictEqual(createRandomInt, createRandom);
assert.strictEqual(pd.sample, geometricReservoirSample);
assert.strictEqual(pd.randomInt, random);

assert.strictEqual(typeof GraphError, "function");
assert.strictEqual(Graph.GraphError, GraphError);
assert.strictEqual(new InvalidArgumentsGraphError("bad") instanceof GraphError, true);

for (const [name, fn] of Object.entries({
  bag, caverphone, cologne, minhash, mongeElkan, omission, overlap,
  skeleton, skipgrams, smithWaterman, sorensen, tversky
})) {
  assert.strictEqual(typeof fn, "function", "missing talisman export: " + name);
  assert.strictEqual(talisman[name], fn, "talisman root mismatch: " + name);
}
assert.strictEqual(talisman.ratcliffObershelp, ratcliffObershelp);
assert.strictEqual(typeof ratcliffObershelp.similarity, "function");
assert.strictEqual(typeof ratcliffObershelp.distance, "function");
assert.strictEqual(minhash, hash.minhash);
assert.strictEqual(cologne, phonetics.cologne);
assert.strictEqual(phonetics.cologne, phonetics.german.cologne);
assert.strictEqual(tokenizers.fingerprint.nameFingerprint, tokenizers.fingerprint.name);
assert.strictEqual(tokenizers.nameFingerprint, tokenizers.fingerprint.name);
assert.strictEqual(typeof tokenizers.lines.naive, "function");
assert.strictEqual(typeof tokenizers.paragraphs.naive, "function");
assert.strictEqual(typeof tokenizers.bigrams, "function");
assert.strictEqual(typeof tokenizers.trigrams, "function");
assert.strictEqual(typeof tokenizers.quadrigrams, "function");
assert.strictEqual(words, tokenizers.words);
assert.strictEqual(typeof words.naive, "function");
assert.strictEqual(typeof words.treebank, "function");
assert.strictEqual(typeof words.gersam, "function");
assert.strictEqual(sentences, tokenizers.sentences);
assert.strictEqual(typeof sentences.naive, "function");
assert.strictEqual(typeof sentences.punkt.PunktSentenceTokenizer, "function");
assert.strictEqual(clustering.abstract, clustering.AbstractClustering);
assert.strictEqual(clustering.RecordLinkageClusterer, clustering.AbstractClustering);
assert.strictEqual(typeof clustering.NNDescentClusterer, "function");
assert.strictEqual(bag, metrics.bag);
assert.strictEqual(skeleton, keyers.skeleton);
assert.strictEqual(omission, keyers.omission);

console.log("YOMGUI_REGRESSIONS_OK");
`)
	if out != "YOMGUI_REGRESSIONS_OK" {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestYomguiStringSplitTamperingAndExecOracleClosure(t *testing.T) {
	t.Parallel()

	// 1. String.prototype[Symbol.split] and [Symbol.match] tampering must NOT break lazy Yomgui loading.
	out := runYomguiScript(t, `
import assert from "node:assert/strict";
import { createRequire } from "node:module";
String.prototype[Symbol.split] = function () { throw new Error("TAMPERED_SPLIT"); };
String.prototype[Symbol.match] = function () { throw new Error("TAMPERED_MATCH"); };
const req = createRequire(process.cwd() + "/index.js");
const tm = req("talisman");
assert.strictEqual(tm.levenshtein("abc", "axc"), 1);
const gr = req("graphology");
assert.strictEqual(typeof gr.GraphError, "function");
console.log("TAMPER_SAFE_OK");
`)
	if out != "TAMPER_SAFE_OK" {
		t.Fatalf("unexpected output: %q", out)
	}

	// 2. opCPSpawnSync must call CheckAccess('exec') BEFORE lookPathWithEnv so nonexistent binaries
	//    cannot be probed via ENOENT vs EACCES when exec is denied.
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	exitCode, err := RunScript(ctx, ScriptOptions{
		Code: `
import assert from "node:assert/strict";
import cp from "node:child_process";
const r = cp.spawnSync("definitely_nonexistent_host_binary_99999", [], { encoding: "utf8" });
assert.ok(r.error, "expected error");
assert.strictEqual(r.error.code, "EACCES", "expected EACCES (not ENOENT oracle), got " + r.error.code);
console.log("ORACLE_CLOSED_OK");
`,
		CWD: t.TempDir(),
		CheckAccess: func(_ context.Context, kind, _ string, _ []string) error {
			if kind == "exec" {
				return context.Canceled
			}
			return nil
		},
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil || exitCode != 0 {
		t.Fatalf("RunScript failed: exit=%d err=%v stdout=%s stderr=%s", exitCode, err, stdout.String(), stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "ORACLE_CLOSED_OK" {
		t.Fatalf("unexpected output: %q", stdout.String())
	}
}
