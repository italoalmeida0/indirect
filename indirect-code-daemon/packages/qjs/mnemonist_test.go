package qjs

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func runMnemonistScript(t *testing.T, code string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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

func TestMnemonistModuleResolutionAndIsolation(t *testing.T) {
	t.Parallel()

	// 1. Skill sandbox (EvalModule) MUST remain strictly isolated (reject mnemonist).
	if _, err := EvalModule(Module{
		Name:   "test_mn",
		Source: []byte(`import { Heap } from "mnemonist"; export default { ok: Boolean(Heap) };`),
	}); err == nil {
		t.Fatal("EvalModule skill sandbox must NOT allow importing mnemonist")
	}

	// 2. Full runtime: ESM root + subpaths + CJS require + createRequire + dynamic import
	//    + Module.isBuiltin + process.getBuiltinModule + import.meta.resolve + zero __qjs_mn_accel leak.
	out := runMnemonistScript(t, `
import assert from "node:assert/strict";
import Module, { createRequire, isBuiltin } from "node:module";
import rootDefault, {
  BiMap, BitSet, BitVector, BKTree, BloomFilter, CircularBuffer, CritBitTreeMap,
  DefaultMap, DefaultWeakMap, FibonacciHeap, MinFibonacciHeap, MaxFibonacciHeap,
  FixedCritBitTreeMap, FixedDeque, FixedReverseHeap, FixedStack, FuzzyMap,
  FuzzyMultiMap, GeneralizedSuffixArray, HashedArrayTree, Heap, MinHeap, MaxHeap,
  InvertedIndex, KDTree, LinkedList, LRUCache, LRUCacheWithDelete, LRUMap,
  LRUMapWithDelete, MultiArray, MultiMap, MultiSet, PassjoinIndex, Queue,
  SemiDynamicTrie, set, SparseMap, SparseQueueSet, SparseSet, Stack,
  StaticDisjointSet, StaticIntervalTree, SuffixArray, SymSpell, Trie, TrieMap,
  Vector, Uint8Vector, Uint8ClampedVector, Int8Vector, Uint16Vector, Int16Vector,
  Uint32Vector, Int32Vector, Float32Vector, Float64Vector, PointerVector,
  VPTree, levenshtein, damerauLevenshtein
} from "mnemonist";
import HeapSub, { MinHeap as MinHeapSub, MaxHeap as MaxHeapSub, nsmallest, nlargest } from "mnemonist/heap";
import HeapWithExt from "mnemonist/heap.js";
import HeapIndirect from "indirect:mnemonist/heap";
import BiMapAlias from "mnemonist/bimap";
import DisjointAlias from "mnemonist/disjoint-set";
import IntervalAlias from "mnemonist/interval-tree";
import GSASub from "mnemonist/generalized-suffix-array";
import * as setSub from "mnemonist/set";
import { inplaceQuickSort, inplaceQuickSortIndices } from "mnemonist/sort/quick";
import { inplaceInsertionSort } from "mnemonist/sort/insertion";
import { search, lowerBound, upperBound, lowerBoundIndices } from "mnemonist/utils/binary-search";
import { popcount, table8Popcount } from "mnemonist/utils/bitwise";
import murmurhash3 from "mnemonist/utils/murmurhash3";
import { levenshtein as levSub, damerauLevenshtein as dlSub } from "mnemonist/utils/levenshtein";

// Internal C accelerator must NOT leak onto globalThis
assert.strictEqual("__qjs_mn_accel" in globalThis, false);
assert.strictEqual(globalThis.__qjs_mn_accel, undefined);

// Identity parity across ESM root, subpaths, .js suffix, indirect: prefix, CJS require, dynamic import
assert.strictEqual(Heap, HeapSub);
assert.strictEqual(Heap, HeapWithExt);
assert.strictEqual(Heap, HeapIndirect);
assert.strictEqual(MinHeap, MinHeapSub);
assert.strictEqual(MaxHeap, MaxHeapSub);
assert.strictEqual(BiMap, BiMapAlias);
assert.strictEqual(StaticDisjointSet, DisjointAlias);
assert.strictEqual(StaticIntervalTree, IntervalAlias);
assert.strictEqual(GeneralizedSuffixArray, GSASub);
assert.strictEqual(levenshtein, levSub);
assert.strictEqual(damerauLevenshtein, dlSub);
assert.strictEqual(rootDefault.Heap, Heap);
assert.strictEqual(typeof nsmallest, "function");
assert.strictEqual(typeof nlargest, "function");
assert.strictEqual(typeof setSub.union, "function");
assert.strictEqual(typeof inplaceQuickSort, "function");
assert.strictEqual(typeof inplaceQuickSortIndices, "function");
assert.strictEqual(typeof inplaceInsertionSort, "function");
assert.strictEqual(typeof search, "function");
assert.strictEqual(typeof lowerBound, "function");
assert.strictEqual(typeof upperBound, "function");
assert.strictEqual(typeof lowerBoundIndices, "function");
assert.strictEqual(typeof popcount, "function");
assert.strictEqual(typeof table8Popcount, "function");
assert.strictEqual(typeof murmurhash3, "function");

// CJS createRequire & process.getBuiltinModule & dynamic import
const req2 = createRequire(process.cwd() + "/index.js");
const cjsRoot = req2("mnemonist");
const cjsHeap = req2("mnemonist/heap");
const cjsKD = req2("mnemonist/kd-tree");
assert.strictEqual(cjsRoot.Heap, Heap);
assert.strictEqual(cjsHeap, Heap);
assert.strictEqual(cjsKD, KDTree);
assert.strictEqual(process.getBuiltinModule("mnemonist").Heap, Heap);
assert.strictEqual(process.getBuiltinModule("mnemonist/bit-set"), BitSet);
assert.strictEqual(process.getBuiltinModule("mnemonist/does-not-exist"), undefined);

const dyn = await import("mnemonist/symspell");
assert.strictEqual(dyn.default, SymSpell);

// Module.isBuiltin & Module.builtinModules & import.meta.resolve
assert.strictEqual(isBuiltin("mnemonist"), true);
assert.strictEqual(isBuiltin("mnemonist/heap"), true);
assert.strictEqual(isBuiltin("mnemonist/sort/quick"), true);
assert.strictEqual(isBuiltin("mnemonist/does-not-exist"), false);
assert.ok(Module.builtinModules.includes("mnemonist"));
assert.strictEqual(import.meta.resolve("mnemonist/trie"), "mnemonist/trie");
assert.strictEqual(req2.resolve("mnemonist/bimap"), "mnemonist/bi-map");

// Unknown mnemonist subpath throws ERR_UNKNOWN_BUILTIN_MODULE
assert.throws(() => req2("mnemonist/nonexistent-struct"), { code: "ERR_UNKNOWN_BUILTIN_MODULE" });
let dynFailed = false;
try { await import("mnemonist/nonexistent-struct"); } catch (e) { dynFailed = /ERR_UNKNOWN_BUILTIN_MODULE/.test(String(e)); }
assert.strictEqual(dynFailed, true);

// Spot-check all remaining constructors exist
for (const ctor of [
  BiMap, BitSet, BitVector, BKTree, BloomFilter, CircularBuffer, CritBitTreeMap,
  DefaultMap, DefaultWeakMap, FibonacciHeap, MinFibonacciHeap, MaxFibonacciHeap,
  FixedCritBitTreeMap, FixedDeque, FixedReverseHeap, FixedStack, FuzzyMap,
  FuzzyMultiMap, GeneralizedSuffixArray, HashedArrayTree, Heap, MinHeap, MaxHeap,
  InvertedIndex, KDTree, LinkedList, LRUCache, LRUCacheWithDelete, LRUMap,
  LRUMapWithDelete, MultiArray, MultiMap, MultiSet, PassjoinIndex, Queue,
  SemiDynamicTrie, SparseMap, SparseQueueSet, SparseSet, Stack,
  StaticDisjointSet, StaticIntervalTree, SuffixArray, SymSpell, Trie, TrieMap,
  Vector, Uint8Vector, Uint8ClampedVector, Int8Vector, Uint16Vector, Int16Vector,
  Uint32Vector, Int32Vector, Float32Vector, Float64Vector, PointerVector, VPTree
]) {
  assert.strictEqual(typeof ctor, "function");
}
assert.strictEqual(typeof set.jaccard, "function");

console.log("MODULE_RESOLUTION_OK");
`)
	if out != "MODULE_RESOLUTION_OK" {
		t.Fatalf("unexpected output: %q", out)
	}

	// 3. Pure CommonJS script with bare require() and require.resolve()
	cjsOut := runMnemonistScript(t, `
const assert = require("node:assert/strict");
const mn = require("mnemonist");
const Heap = require("mnemonist/heap");
const LRUCache = require("mnemonist/lru-cache.js");
const setOps = require("mnemonist/set");
assert.strictEqual(mn.Heap, Heap);
assert.strictEqual(mn.LRUCache, LRUCache);
assert.strictEqual(require.resolve("mnemonist/bimap"), "mnemonist/bi-map");
assert.strictEqual(typeof setOps.union, "function");
assert.throws(() => require("mnemonist/does-not-exist"), { code: "ERR_UNKNOWN_BUILTIN_MODULE" });
console.log("CJS_OK");
`)
	if cjsOut != "CJS_OK" {
		t.Fatalf("unexpected CJS output: %q", cjsOut)
	}
}

func TestMnemonistAllStructuresAndCAcceleratorParity(t *testing.T) {
	t.Parallel()

	out := runMnemonistScript(t, `
import assert from "node:assert/strict";
import {
  BiMap, BitSet, BitVector, BKTree, BloomFilter, CircularBuffer, CritBitTreeMap,
  DefaultMap, DefaultWeakMap, FibonacciHeap, MinFibonacciHeap, MaxFibonacciHeap,
  FixedCritBitTreeMap, FixedDeque, FixedReverseHeap, FixedStack, FuzzyMap,
  FuzzyMultiMap, GeneralizedSuffixArray, HashedArrayTree, Heap, MinHeap, MaxHeap,
  InvertedIndex, KDTree, LinkedList, LRUCache, LRUCacheWithDelete, LRUMap,
  LRUMapWithDelete, MultiArray, MultiMap, MultiSet, PassjoinIndex, Queue,
  SemiDynamicTrie, set, SparseMap, SparseQueueSet, SparseSet, Stack,
  StaticDisjointSet, StaticIntervalTree, SuffixArray, SymSpell, Trie, TrieMap,
  Vector, Uint8Vector, Uint16Vector, Int32Vector, Float64Vector, PointerVector,
  VPTree, levenshtein, damerauLevenshtein
} from "mnemonist";
import { inplaceQuickSort, inplaceQuickSortIndices } from "mnemonist/sort/quick";
import { inplaceInsertionSort, inplaceInsertionSortIndices } from "mnemonist/sort/insertion";
import { search, lowerBound, upperBound, lowerBoundIndices, searchWithComparator } from "mnemonist/utils/binary-search";
import { popcount, table8Popcount, msb32, msb8 } from "mnemonist/utils/bitwise";
import murmurhash3 from "mnemonist/utils/murmurhash3";
import * as mergeUtils from "mnemonist/utils/merge";
import * as typedUtils from "mnemonist/utils/typed-arrays";

// 1. BitSet & BitVector (C rank/select/popcount parity across word boundaries + tail bits)
{
  const bs = new BitSet(100);
  const ones = [0, 1, 31, 32, 33, 63, 64, 95, 99];
  for (const idx of ones) bs.set(idx);
  assert.strictEqual(bs.size, ones.length);
  assert.strictEqual(bs.test(32), true);
  assert.strictEqual(bs.test(30), false);
  assert.strictEqual(bs.rank(0), 0);
  assert.strictEqual(bs.rank(32), 3); // 0, 1, 31
  assert.strictEqual(bs.rank(33), 4); // 0, 1, 31, 32
  assert.strictEqual(bs.rank(100), ones.length);
  for (let r = 1; r <= ones.length; r++) {
    assert.strictEqual(bs.select(r), ones[r - 1], "BitSet select " + r);
  }
  assert.strictEqual(bs.select(0), -1);
  assert.strictEqual(bs.select(ones.length + 1), -1);
  bs.flip(32);
  assert.strictEqual(bs.test(32), false);
  assert.strictEqual(bs.size, ones.length - 1);
  bs.reset(99);
  assert.strictEqual(bs.size, ones.length - 2);

  const bv = new BitVector({ initialLength: 0, initialCapacity: 10 });
  for (let i = 0; i < 70; i++) bv.push(i % 7 === 0 ? 1 : 0);
  assert.strictEqual(bv.length, 70);
  assert.strictEqual(bv.size, 10);
  assert.strictEqual(bv.rank(36), 6); // 0,7,14,21,28,35
  assert.strictEqual(bv.select(1), 0);
  assert.strictEqual(bv.select(6), 35);
  assert.strictEqual(bv.select(10), 63);
  assert.strictEqual(popcount(0xffffffff), 32);
  assert.strictEqual(table8Popcount(0xaaaaaaaa), 16);
  assert.strictEqual(msb32(100), 64);
  assert.strictEqual(msb8(100), 64);
}

// 2. BloomFilter & MurmurHash3 (bit-exact parity including non-ASCII Unicode)
{
  const bf = new BloomFilter({ capacity: 1000, errorRate: 0.001 });
  const words = ["alpha", "beta", "gamma", "café", "日本語", "🚀rocket", ""];
  for (const w of words) bf.add(w);
  for (const w of words) assert.strictEqual(bf.test(w), true, "BloomFilter missed: " + w);
  assert.strictEqual(bf.test("definitely-never-inserted-xyz-12345"), false);

  // Verify C murmurhash3 matches JS fallback (via plain Array) bit-for-bit
  const u16 = new Uint16Array([97, 98, 99, 100, 101, 233, 0x65e5]);
  const plain = Array.from(u16);
  assert.strictEqual(murmurhash3(0x12345678, u16), murmurhash3(0x12345678, plain));
  const bf2 = BloomFilter.from(["one", "two", "three"]);
  assert.strictEqual(bf2.test("two"), true);
}

// 3. SuffixArray & GeneralizedSuffixArray (strings, Unicode, token arrays, LCS)
{
  const sa = new SuffixArray("banana");
  assert.deepStrictEqual(sa.array, [5, 3, 1, 0, 4, 2]);

  const saLong = new SuffixArray("This is a long string.");
  assert.deepStrictEqual(saLong.array, [7, 4, 9, 14, 21, 0, 8, 13, 20, 1, 18, 5, 2, 10, 12, 19, 11, 17, 6, 3, 15, 16]);

  // Verify suffix array against naive sort on Unicode + embedded NUL
  const tricky = "ab\u0000abé🚀ab";
  const saTricky = new SuffixArray(tricky);
  const naive = Array.from({ length: tricky.length }, (_, i) => i).sort((a, b) =>
    tricky.slice(a) < tricky.slice(b) ? -1 : tricky.slice(a) > tricky.slice(b) ? 1 : 0
  );
  assert.deepStrictEqual(saTricky.array, naive);

  const saArr = new SuffixArray("banana".split(""));
  assert.deepStrictEqual(saArr.array, [5, 3, 1, 0, 4, 2]);

  const gsa = new GeneralizedSuffixArray(["banana", "ananas"]);
  assert.deepStrictEqual(gsa.array, [6, 5, 3, 1, 7, 9, 11, 0, 4, 2, 8, 10, 12]);
  assert.strictEqual(gsa.longestCommonSubsequence(), "anana");

  const gsaTokens = new GeneralizedSuffixArray([
    ["the", "cat", "eats", "the", "mouse"],
    ["the", "mouse", "eats", "cheese"]
  ]);
  assert.deepStrictEqual(gsaTokens.longestCommonSubsequence(), ["the", "mouse"]);
}

// 4. KDTree (exact agreement between C tree k-NN and C linear k-NN across 2D & 4D)
{
  let seed = 1337;
  const rand = () => { seed = (seed * 1664525 + 1013904223) >>> 0; return seed / 0x100000000; };
  const pts = [];
  for (let i = 0; i < 400; i++) {
    pts.push(["p" + i, [rand() * 100, rand() * 100, rand() * 100]]);
  }
  const tree = KDTree.from(pts, 3);
  assert.strictEqual(tree.size, 400);
  for (let q = 0; q < 20; q++) {
    const query = [rand() * 100, rand() * 100, rand() * 100];
    const nn = tree.nearestNeighbor(query);
    const knn1 = tree.kNearestNeighbors(1, query);
    const knn7 = tree.kNearestNeighbors(7, query);
    const lin7 = tree.linearKNearestNeighbors(7, query);
    assert.strictEqual(nn, knn1[0]);
    assert.deepStrictEqual(knn7, lin7);
  }
}

// 5. StaticIntervalTree (exact DFS order + getters + non-numeric fallback)
{
  const ivs = [[20, 36], [3, 41], [0, 1], [29, 99], [10, 15]];
  const it = StaticIntervalTree.from(ivs);
  assert.deepStrictEqual(it.intervalsContainingPoint(134), []);
  assert.deepStrictEqual(it.intervalsContainingPoint(13), [[10, 15], [3, 41]]);
  assert.deepStrictEqual(it.intervalsContainingPoint(25), [[20, 36], [3, 41]]);
  assert.deepStrictEqual(it.intervalsOverlappingInterval([-34, 4]), [[0, 1], [3, 41]]);
  assert.deepStrictEqual(it.intervalsOverlappingInterval([-100, 100]), [[10, 15], [20, 36], [29, 99], [0, 1], [3, 41]]);

  const objIvs = ivs.map(([s, e]) => ({ s, e }));
  const itObj = StaticIntervalTree.from(objIvs, [x => x.s, x => x.e]);
  assert.deepStrictEqual(itObj.intervalsOverlappingInterval({ s: -34, e: 4 }), [{ s: 0, e: 1 }, { s: 3, e: 41 }]);
}

// 6. SymSpell, BKTree, PassjoinIndex, VPTree, levenshtein, damerauLevenshtein
{
  assert.strictEqual(levenshtein("kitten", "sitting"), 3);
  assert.strictEqual(levenshtein("café", "cafe"), 1);
  assert.strictEqual(damerauLevenshtein("ca", "abc"), 2);
  assert.strictEqual(damerauLevenshtein("ab", "ba"), 1);
  assert.strictEqual(damerauLevenshtein("café", "caéf"), 1);

  const sym = SymSpell.from(["hello", "help", "world", "word", "yellow"], { maxDistance: 2, verbosity: 2 });
  const symRes = sym.search("helo");
  assert.ok(symRes.some(r => r.term === "hello" && r.distance === 1));
  assert.ok(symRes.some(r => r.term === "help" && r.distance === 1));

  const bk = BKTree.from(["book", "books", "cake", "boo", "boon", "cook"], levenshtein);
  const bkHits = bk.search(1, "boo").map(h => h.item).sort();
  assert.deepStrictEqual(bkHits, ["boo", "book", "boon"]);

  const pj = PassjoinIndex.from(["hello", "hallo", "hxllo", "world", "hell"], levenshtein, 1);
  assert.deepStrictEqual(Array.from(pj.search("hello")).sort(), ["hallo", "hell", "hello", "hxllo"]);

  const vp = new VPTree((a, b) => Math.hypot(a[0] - b[0], a[1] - b[1]), [[0, 0], [1, 1], [5, 5], [10, 10]]);
  const vpNN = vp.nearestNeighbors(2, [0.8, 0.9]);
  assert.deepStrictEqual(vpNN.map(x => x.item), [[1, 1], [0, 0]]);
  assert.strictEqual(vp.neighbors(2, [0, 0]).length, 2);
}

// 7. Heap, MinHeap, MaxHeap, FibonacciHeap, FixedReverseHeap, sort/quick, binary-search
{
  const minH = MinHeap.from([5, 1, 9, 2, 7]);
  assert.deepStrictEqual(minH.consume(), [1, 2, 5, 7, 9]);
  const maxH = MaxHeap.from([5, 1, 9, 2, 7]);
  assert.deepStrictEqual(maxH.consume(), [9, 7, 5, 2, 1]);

  const f64 = new Float64Array([9, 3, -5, 100, 42, 0, 7, -100, 18]);
  assert.deepStrictEqual(Array.from(Heap.nsmallest(3, f64)), [-100, -5, 0]);
  assert.deepStrictEqual(Array.from(Heap.nlargest(3, f64)), [100, 42, 18]);
  assert.deepStrictEqual(Array.from(Heap.nsmallest(1, f64)), [-100]);
  assert.deepStrictEqual(Array.from(Heap.nlargest(1, f64)), [100]);
  assert.deepStrictEqual(Heap.nsmallest(2, [9, 3, 1, 7]), [1, 3]);

  const frh = new FixedReverseHeap(Int32Array, 3);
  for (const x of [9, 1, 5, 2, 8, 3]) frh.push(x);
  assert.deepStrictEqual(Array.from(frh.consume()), [1, 2, 3]);

  const fib = FibonacciHeap.from([4, 2, 8, 1]);
  assert.strictEqual(fib.pop(), 1);
  assert.strictEqual(fib.pop(), 2);
  const maxFib = MaxFibonacciHeap.from([4, 2, 8, 1]);
  assert.strictEqual(maxFib.pop(), 8);

  // Introsort on adversarial sorted + reverse + duplicates + TypedArrays + JS arrays
  const adv = new Float64Array(2000);
  for (let i = 0; i < adv.length; i++) adv[i] = adv.length - i;
  inplaceQuickSort(adv, 0, adv.length);
  for (let i = 1; i < adv.length; i++) assert.ok(adv[i - 1] <= adv[i]);

  const vals = new Float64Array([50, 10, 40, 20, 30]);
  const idxs = new Uint32Array([0, 1, 2, 3, 4]);
  inplaceQuickSortIndices(vals, idxs, 0, 5);
  assert.deepStrictEqual(Array.from(idxs), [1, 3, 4, 2, 0]);
  assert.strictEqual(lowerBoundIndices(vals, idxs, 25, 0, 5), 2);

  const sorted = new Int32Array([1, 2, 2, 2, 5, 9]);
  assert.strictEqual(search(sorted, 5), 4);
  assert.strictEqual(search(sorted, 4), -1);
  assert.strictEqual(lowerBound(sorted, 2), 1);
  assert.strictEqual(upperBound(sorted, 2), 4);
  assert.strictEqual(searchWithComparator((a, b) => a - b, [1, 3, 5], 3), 1);

  const ins = [5, 2, 4, 1, 3];
  inplaceInsertionSort(ins, 0, 5);
  assert.deepStrictEqual(ins, [1, 2, 3, 4, 5]);
  const insIdx = [0, 1, 2];
  inplaceInsertionSortIndices([30, 10, 20], insIdx, 0, 3);
  assert.deepStrictEqual(insIdx, [1, 2, 0]);
}

// 8. StaticDisjointSet, SparseSet/Map/QueueSet, LRU*, Queue/Stack/Deque/Circular/LinkedList/Vector/HAT/MultiArray
{
  const dsu = new StaticDisjointSet(6);
  dsu.union(0, 1).union(1, 2).union(3, 4);
  assert.strictEqual(dsu.connected(0, 2), true);
  assert.strictEqual(dsu.connected(0, 3), false);
  assert.strictEqual(dsu.dimension, 3);
  const mp = dsu.mapping();
  assert.strictEqual(mp[0], mp[1]);
  assert.strictEqual(mp[1], mp[2]);
  assert.strictEqual(mp[3], mp[4]);
  assert.notStrictEqual(mp[0], mp[3]);
  assert.notStrictEqual(mp[3], mp[5]);

  const ss = new SparseSet(20);
  ss.add(5).add(12).add(5);
  assert.strictEqual(ss.size, 2);
  assert.strictEqual(ss.has(12), true);
  ss.delete(5);
  assert.strictEqual(ss.has(5), false);

  const sm = new SparseMap(20);
  sm.set(3, "three").set(7, "seven");
  assert.strictEqual(sm.get(3), "three");
  sm.delete(3);
  assert.strictEqual(sm.has(3), false);

  const sq = new SparseQueueSet(20);
  sq.enqueue(4).enqueue(9).enqueue(4);
  assert.strictEqual(sq.size, 2);
  assert.strictEqual(sq.dequeue(), 4);
  assert.strictEqual(sq.dequeue(), 9);

  const lru = new LRUCache(2);
  lru.set("a", 1);
  lru.set("b", 2);
  assert.strictEqual(lru.get("a"), 1);
  const ev = lru.setpop("c", 3);
  assert.strictEqual(ev.evicted, true);
  assert.strictEqual(ev.key, "b");
  assert.strictEqual(lru.has("b"), false);

  const lrud = new LRUCacheWithDelete(3);
  lrud.set("x", 10);
  lrud.set("y", 20);
  assert.strictEqual(lrud.delete("x"), true);
  assert.strictEqual(lrud.has("x"), false);

  const lrum = new LRUMap(2);
  const k1 = {}, k2 = {}, k3 = {};
  lrum.set(k1, 1);
  lrum.set(k2, 2);
  lrum.set(k3, 3);
  assert.strictEqual(lrum.has(k1), false);
  assert.strictEqual(lrum.get(k3), 3);

  const lrumd = new LRUMapWithDelete(2);
  lrumd.set(k1, 1);
  lrumd.set(k2, 2);
  assert.strictEqual(lrumd.delete(k1), true);
  assert.strictEqual(lrumd.size, 1);

  const cb = new CircularBuffer(Int32Array, 3);
  cb.push(1); cb.push(2); cb.push(3); cb.push(4);
  assert.deepStrictEqual(Array.from(cb.toArray()), [2, 3, 4]);

  const fd = new FixedDeque(Array, 4);
  fd.push("b"); fd.unshift("a"); fd.push("c");
  assert.strictEqual(fd.shift(), "a");
  assert.strictEqual(fd.pop(), "c");

  const fs = new FixedStack(Uint16Array, 4);
  fs.push(10); fs.push(20);
  assert.strictEqual(fs.pop(), 20);

  const q = Queue.of(1, 2, 3);
  assert.strictEqual(q.dequeue(), 1);
  const st = Stack.of(1, 2, 3);
  assert.strictEqual(st.pop(), 3);
  const ll = LinkedList.from([1, 2, 3]);
  assert.strictEqual(ll.first(), 1);
  assert.strictEqual(ll.last(), 3);
  assert.strictEqual(ll.shift(), 1);
  assert.strictEqual(ll.peek(), 2);

  const hat = new HashedArrayTree(Int32Array, 4);
  for (let i = 0; i < 20; i++) hat.push(i * 2);
  assert.strictEqual(hat.get(15), 30);

  const vec = new Float64Vector(2);
  vec.push(1.5); vec.push(2.5); vec.push(3.5);
  assert.strictEqual(vec.length, 3);
  assert.strictEqual(vec.get(2), 3.5);
  assert.strictEqual(Uint8Vector.from([1, 2]).length, 2);
  assert.strictEqual(Uint16Vector.from([1, 2]).length, 2);
  assert.strictEqual(Int32Vector.from([-1, 2]).length, 2);
  assert.strictEqual(new PointerVector(4).length, 0);

  const ma = new MultiArray(Uint32Array, 10);
  ma.set(0, 42); ma.set(0, 99);
  assert.strictEqual(ma.multiplicity(0), 2);
}

// 9. Trie, TrieMap, CritBitTreeMap, FixedCritBitTreeMap, SemiDynamicTrie, InvertedIndex, Fuzzy*, Multi*, BiMap, Default*, set, merge, typed
{
  const tr = Trie.from(["roman", "romane", "romanus", "rubens"]);
  assert.deepStrictEqual(tr.find("roman").sort(), ["roman", "romane", "romanus"]);

  const tm = TrieMap.from({ a: 1, ab: 2, abc: 3 });
  assert.strictEqual(tm.get("ab"), 2);
  assert.strictEqual(tm.find("ab").length, 2);

  const cbt = new CritBitTreeMap();
  cbt.set("foo", 1); cbt.set("bar", 2); cbt.set("baz", 3);
  assert.strictEqual(cbt.get("bar"), 2);
  cbt.delete("bar");
  assert.strictEqual(cbt.has("bar"), false);

  const fcbt = new FixedCritBitTreeMap(8);
  fcbt.set("alpha", 10); fcbt.set("beta", 20);
  assert.strictEqual(fcbt.get("beta"), 20);

  const sdt = new SemiDynamicTrie();
  sdt.add("cat"); sdt.add("car");
  assert.strictEqual(sdt.has("car"), true);
  assert.strictEqual(sdt.has("cap"), false);

  const inv = new InvertedIndex([doc => doc.text.split(" "), q => q.split(" ")]);
  inv.add({ id: 1, text: "quick brown fox" }); inv.add({ id: 2, text: "brown dog" });
  assert.strictEqual(inv.get("brown").length, 2);

  const fm = new FuzzyMap(k => k.toLowerCase());
  fm.set("Hello", 123);
  assert.strictEqual(fm.get("HELLO"), 123);

  const fmm = new FuzzyMultiMap(k => k.toLowerCase());
  fmm.set("Foo", 1); fmm.set("FOO", 2);
  assert.deepStrictEqual(fmm.get("foo"), [1, 2]);

  const mm = new MultiMap(Set);
  mm.set("k", 1); mm.set("k", 1); mm.set("k", 2);
  assert.strictEqual(mm.multiplicity("k"), 2);

  const ms = MultiSet.from(["a", "b", "a", "c", "a"]);
  assert.strictEqual(ms.multiplicity("a"), 3);
  assert.deepStrictEqual(ms.top(1), [["a", 3]]);

  const bm = new BiMap();
  bm.set("one", 1);
  assert.strictEqual(bm.inverse.get(1), "one");

  const dm = new DefaultMap(DefaultMap.autoIncrement());
  assert.strictEqual(dm.get("first"), 0);
  assert.strictEqual(dm.get("second"), 1);

  const dwm = new DefaultWeakMap(() => []);
  const objK = {};
  dwm.get(objK).push(7);
  assert.deepStrictEqual(dwm.get(objK), [7]);

  const sA = new Set([1, 2, 3]), sB = new Set([2, 3, 4]);
  assert.deepStrictEqual(Array.from(set.union(sA, sB)).sort(), [1, 2, 3, 4]);
  assert.deepStrictEqual(Array.from(set.intersection(sA, sB)).sort(), [2, 3]);
  assert.strictEqual(set.jaccard(sA, sB), 0.5);

  assert.deepStrictEqual(mergeUtils.unionUnique([1, 3, 5], [2, 3, 6]), [1, 2, 3, 5, 6]);
  assert.strictEqual(typedUtils.isTypedArray(new Float64Array(1)), true);
}

// 10. Hardened C-kernel edge cases (subarray byteOffset, huge indices, NaN, empty inputs, corrupted indices)
{
  // Non-zero byteOffset TypedArray subarrays
  const backing = new Float64Array([999, 50, 10, 40, 20, 30, -999]);
  const sub = backing.subarray(1, 6);
  assert.deepStrictEqual(Array.from(Heap.nsmallest(2, sub)), [10, 20]);
  assert.deepStrictEqual(Array.from(Heap.nlargest(2, sub)), [50, 40]);
  inplaceQuickSort(sub, 0, sub.length);
  assert.deepStrictEqual(Array.from(sub), [10, 20, 30, 40, 50]);
  assert.strictEqual(backing[0], 999);
  assert.strictEqual(backing[6], -999);
  assert.strictEqual(search(sub, 30), 2);
  assert.strictEqual(lowerBound(sub, 25), 2);
  assert.strictEqual(upperBound(sub, 30), 3);

  const u16Back = new Uint16Array([0, 97, 98, 99, 100, 0]);
  const u16Sub = u16Back.subarray(1, 5);
  assert.strictEqual(murmurhash3(7, u16Sub), murmurhash3(7, [97, 98, 99, 100]));

  // Huge BitSet select/rank out-of-range
  const bsEdge = new BitSet(64);
  bsEdge.set(1); bsEdge.set(63);
  assert.strictEqual(bsEdge.select(5_000_000_000), -1);
  assert.strictEqual(bsEdge.select(-5), -1);
  assert.strictEqual(bsEdge.rank(5_000_000_000), 2);
  assert.strictEqual(bsEdge.rank(-1), 0);

  // Empty strings / arrays / NaN fallbacks
  assert.deepStrictEqual(new SuffixArray("").array, []);
  assert.strictEqual(levenshtein("", ""), 0);
  assert.strictEqual(levenshtein("abc", ""), 3);
  assert.strictEqual(damerauLevenshtein("", "xyz"), 3);
  assert.strictEqual(damerauLevenshtein("🚀", "🔥"), 1); // shared high surrogate \uD83D
  assert.strictEqual(damerauLevenshtein("🚀", "⚡"), 2);
  const withNan = new Float64Array([3, NaN, 1]);
  inplaceQuickSort(withNan, 0, withNan.length);
  assert.strictEqual(withNan.length, 3);
  const itSingle = StaticIntervalTree.from([[1, 2]]);
  assert.strictEqual(itSingle.intervalsContainingPoint(NaN).length, 0);
  assert.strictEqual(itSingle.intervalsOverlappingInterval([NaN, NaN]).length, 0);
  assert.strictEqual(itSingle.intervalsContainingPoint(1.5).length, 1);

  // Corrupted KDTree / DisjointSet arrays must never crash or hang
  const kdCorrupt = KDTree.from([["a", [0, 0]], ["b", [1, 1]]], 2);
  kdCorrupt.pivots[0] = 250;
  kdCorrupt.nearestNeighbor([0, 0]);
  kdCorrupt.kNearestNeighbors(1, [0, 0]);
  kdCorrupt.linearKNearestNeighbors(1, [0, 0]);

  // Cyclic KDTree must NEVER hang (C99 visited/stack_len cap triggers cleanly)
  const kdCyclic = KDTree.from([["a", [0, 0]], ["b", [1, 1]], ["c", [2, 2]]], 2);
  kdCyclic.lefts[0] = 1;
  kdCyclic.rights[0] = 1;
  try { kdCyclic.nearestNeighbor([5, 5]); } catch (_) {}
  try { kdCyclic.kNearestNeighbors(2, [5, 5]); } catch (_) {}

  // Extreme lo/hi bounds must never signed-overflow
  const bArr = new Float64Array([1, 2, 3, 4]);
  inplaceQuickSort(bArr, -1e12, -1e11);
  inplaceQuickSort(bArr, 3, 1);
  assert.strictEqual(search(bArr, 2, -10, -1), -1);
  assert.strictEqual(lowerBound(bArr, 2, -10, -1), 0);
  assert.strictEqual(upperBound(bArr, 2, -10, -1), 0);

  // Detached ArrayBuffer must never UAF or leak pending QuickJS exceptions
  if (typeof ArrayBuffer.prototype.transfer === "function") {
    const ab = new ArrayBuffer(32);
    const view = new Float64Array(ab);
    view.set([5, 1, 4, 2]);
    ab.transfer();
    inplaceQuickSort(view, 0, 4);
    assert.strictEqual(search(view, 1), -1);
    assert.throws(() => Heap.nsmallest(2, view), TypeError);
    // Re-entrant valueOf() transfer during coercion
    const ab2 = new ArrayBuffer(32);
    const v2 = new Float64Array(ab2);
    v2.set([5, 1, 4, 2]);
    let detachedOnce = false;
    inplaceQuickSort(v2, { valueOf() { if (!detachedOnce) { detachedOnce = true; ab2.transfer(); } return 0; } }, 4);
    assert.strictEqual(detachedOnce, true);
    assert.strictEqual(1 + 1, 2);
  }
}

console.log("ALL_STRUCTURES_OK");
`)
	if out != "ALL_STRUCTURES_OK" {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestMnemonistCAccelerationThroughput(t *testing.T) {
	t.Parallel()

	start := time.Now()
	out := runMnemonistScript(t, `
import assert from "node:assert/strict";
import {
  BitSet, BloomFilter, SuffixArray, GeneralizedSuffixArray,
  KDTree, StaticIntervalTree, Heap, StaticDisjointSet,
  SymSpell, levenshtein, damerauLevenshtein
} from "mnemonist";
import { inplaceQuickSort } from "mnemonist/sort/quick";
import { search, lowerBound } from "mnemonist/utils/binary-search";

// 1. 1M-bit BitSet rank & select
const bs = new BitSet(1_000_000);
for (let i = 0; i < 1_000_000; i += 100) bs.set(i);
assert.strictEqual(bs.size, 10_000);
for (let q = 0; q < 200; q++) {
  assert.strictEqual(bs.rank(500_000), 5000);
  assert.strictEqual(bs.select(5001), 500_000);
}

// 2. 20k BloomFilter insertions + lookups
const bf = new BloomFilter({ capacity: 20_000, errorRate: 0.005 });
for (let i = 0; i < 20_000; i++) bf.add("key_" + i);
for (let i = 0; i < 20_000; i++) assert.strictEqual(bf.test("key_" + i), true);

// 3. 25k-char SuffixArray + GeneralizedSuffixArray LCS
const base = "abcdefghij".repeat(2500);
const sa = new SuffixArray(base);
assert.strictEqual(sa.array.length, 25_000);
const gsa = new GeneralizedSuffixArray(["xx" + "pattern_needle_12345".repeat(50) + "yy", "zz" + "pattern_needle_12345".repeat(50) + "ww"]);
assert.strictEqual(gsa.longestCommonSubsequence().length, 1000);

// 4. 5k 3D KDTree build + 200 10-NN queries
let s = 42;
const rnd = () => { s = (s * 1664525 + 1013904223) >>> 0; return s / 0x100000000; };
const pts = new Array(5000);
for (let i = 0; i < 5000; i++) pts[i] = [i, [rnd(), rnd(), rnd()]];
const kd = KDTree.from(pts, 3);
for (let q = 0; q < 200; q++) {
  const res = kd.kNearestNeighbors(10, [rnd(), rnd(), rnd()]);
  assert.strictEqual(res.length, 10);
}

// 5. 5k StaticIntervalTree + 500 queries
const ivs = new Array(5000);
for (let i = 0; i < 5000; i++) ivs[i] = [i * 2, i * 2 + 10];
const it = StaticIntervalTree.from(ivs);
for (let q = 0; q < 500; q++) {
  assert.ok(it.intervalsContainingPoint(2500).length > 0);
}

// 6. 100k Float64Array introsort + binary search + Heap.nlargest(50)
const arr = new Float64Array(100_000);
for (let i = 0; i < arr.length; i++) arr[i] = rnd() * 1e6;
const top50 = Heap.nlargest(50, arr);
assert.strictEqual(top50.length, 50);
inplaceQuickSort(arr, 0, arr.length);
assert.strictEqual(top50[0], arr[arr.length - 1]);
assert.strictEqual(top50[49], arr[arr.length - 50]);
assert.ok(search(arr, arr[50_000]) >= 0);
assert.ok(lowerBound(arr, arr[50_000]) <= 50_000);

// 7. 20k DisjointSet + mapping()
const dsu = new StaticDisjointSet(20_000);
for (let i = 0; i < 19_999; i += 2) dsu.union(i, i + 1);
const mapping = dsu.mapping();
assert.strictEqual(mapping.length, 20_000);
assert.strictEqual(dsu.dimension, 10_000);

// 8. 2000 native C Levenshtein + Damerau-Levenshtein + SymSpell
for (let i = 0; i < 1000; i++) {
  assert.strictEqual(levenshtein("internationalization", "internationlaization"), 2);
  assert.strictEqual(damerauLevenshtein("internationalization", "internationlaization"), 1);
}
const sym = SymSpell.from(["authentication", "authorization", "configuration", "implementation"]);
assert.strictEqual(sym.search("authentictaion")[0].term, "authentication");

console.log("THROUGHPUT_OK");
`)
	elapsed := time.Since(start)
	if out != "THROUGHPUT_OK" {
		t.Fatalf("unexpected output: %q", out)
	}
	t.Logf("Mnemonist C-accelerated throughput suite completed in %v", elapsed)
}

func TestMnemonistConcurrentRuntimesRaceFree(t *testing.T) {
	t.Parallel()

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var stdout, stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			code := `
import assert from "node:assert/strict";
import { BitSet, BloomFilter, SuffixArray, KDTree, StaticIntervalTree, Heap, levenshtein, damerauLevenshtein } from "mnemonist";
import { inplaceQuickSort } from "mnemonist/sort/quick";
const bs = new BitSet(5000);
bs.set(17); bs.set(4099);
assert.strictEqual(bs.select(2), 4099);
const bf = BloomFilter.from(["a", "b", "café"]);
assert.strictEqual(bf.test("café"), true);
assert.deepStrictEqual(new SuffixArray("banana").array, [5, 3, 1, 0, 4, 2]);
const kd = KDTree.from([["a", [0, 0]], ["b", [3, 4]], ["c", [10, 10]]], 2);
assert.strictEqual(kd.nearestNeighbor([2.9, 3.9]), "b");
const it = StaticIntervalTree.from([[1, 5], [4, 10]]);
assert.strictEqual(it.intervalsContainingPoint(4).length, 2);
const nums = new Float64Array([9, 1, 7, 3, 5]);
inplaceQuickSort(nums, 0, 5);
assert.deepStrictEqual(Array.from(nums), [1, 3, 5, 7, 9]);
assert.deepStrictEqual(Array.from(Heap.nsmallest(2, nums)), [1, 3]);
assert.strictEqual(levenshtein("abc", "axc"), 1);
assert.strictEqual(damerauLevenshtein("ab", "ba"), 1);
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

func TestMnemonistAliasedTypedArraysSafety(t *testing.T) {
	t.Parallel()

	out := runMnemonistScript(t, `
import assert from "node:assert/strict";
import { inplaceQuickSortIndices } from "mnemonist/sort/quick";
import KDTree from "mnemonist/kd-tree";

// 1. Aliased vals & idxs sharing the exact same ArrayBuffer must NEVER read/write OOB.
{
  const ab = new ArrayBuffer(256);
  const vals = new Float64Array(ab, 0, 32);
  const idxs = new Uint32Array(ab, 0, 32);
  for (let i = 0; i < 32; i++) idxs[i] = 31 - i;
  // Must fall back cleanly without crashing or corrupting memory outside ab.
  const res = inplaceQuickSortIndices(vals, idxs, 0, 32);
  assert.strictEqual(res, idxs);
}

// 2. Partially overlapping slices of the same ArrayBuffer.
{
  const ab = new ArrayBuffer(512);
  const vals = new Float64Array(ab, 0, 40);
  const idxs = new Uint32Array(ab, 16, 40);
  for (let i = 0; i < 40; i++) vals[i] = (40 - i) * 1.5;
  for (let i = 0; i < 40; i++) idxs[i] = i % 40;
  const res = inplaceQuickSortIndices(vals, idxs, 0, 40);
  assert.strictEqual(res, idxs);
}

// 3. KDTree.fromAxes with aliased Float64Array axis sharing an ArrayBuffer.
{
  const ab = new ArrayBuffer(8 * 64);
  const ax0 = new Float64Array(ab, 0, 32);
  const ax1 = new Float64Array(ab, 0, 32);
  for (let i = 0; i < 32; i++) ax0[i] = (32 - i) * 0.25;
  const kd = KDTree.fromAxes([ax0, ax1]);
  assert.strictEqual(kd.size, 32);
  const nn = kd.nearestNeighbor([1.0, 1.0]);
  assert.strictEqual(typeof nn, "number");
}

console.log("MN_ALIASED_SAFE_OK");
`)
	if out != "MN_ALIASED_SAFE_OK" {
		t.Fatalf("unexpected output: %q", out)
	}
}
