/* eslint-disable @typescript-eslint/no-require-imports -- mnemonist/package.json exports subpaths under the "require" condition only. */
const BiMap = require("mnemonist/bi-map.js");
const BitSet = require("mnemonist/bit-set.js");
const BitVector = require("mnemonist/bit-vector.js");
const BKTree = require("mnemonist/bk-tree.js");
const BloomFilter = require("mnemonist/bloom-filter.js");
const CircularBuffer = require("mnemonist/circular-buffer.js");
const CritBitTreeMap = require("mnemonist/critbit-tree-map.js");
const DefaultMap = require("mnemonist/default-map.js");
const DefaultWeakMap = require("mnemonist/default-weak-map.js");
const FibonacciHeap = require("mnemonist/fibonacci-heap.js");
const FixedCritBitTreeMap = require("mnemonist/fixed-critbit-tree-map.js");
const FixedDeque = require("mnemonist/fixed-deque.js");
const FixedReverseHeap = require("mnemonist/fixed-reverse-heap.js");
const FixedStack = require("mnemonist/fixed-stack.js");
const FuzzyMap = require("mnemonist/fuzzy-map.js");
const FuzzyMultiMap = require("mnemonist/fuzzy-multi-map.js");
const HashedArrayTree = require("mnemonist/hashed-array-tree.js");
const Heap = require("mnemonist/heap.js");
const InvertedIndex = require("mnemonist/inverted-index.js");
const KDTree = require("mnemonist/kd-tree.js");
const LinkedList = require("mnemonist/linked-list.js");
const LRUCache = require("mnemonist/lru-cache.js");
const LRUCacheWithDelete = require("mnemonist/lru-cache-with-delete.js");
const LRUMap = require("mnemonist/lru-map.js");
const LRUMapWithDelete = require("mnemonist/lru-map-with-delete.js");
const MultiArray = require("mnemonist/multi-array.js");
const MultiMap = require("mnemonist/multi-map.js");
const MultiSet = require("mnemonist/multi-set.js");
const PassjoinIndex = require("mnemonist/passjoin-index.js");
const Queue = require("mnemonist/queue.js");
const SemiDynamicTrie = require("mnemonist/semi-dynamic-trie.js");
const set = require("mnemonist/set.js");
const quickSort = require("mnemonist/sort/quick.js");
const SparseMap = require("mnemonist/sparse-map.js");
const SparseQueueSet = require("mnemonist/sparse-queue-set.js");
const SparseSet = require("mnemonist/sparse-set.js");
const Stack = require("mnemonist/stack.js");
const StaticDisjointSet = require("mnemonist/static-disjoint-set.js");
const StaticIntervalTree = require("mnemonist/static-interval-tree.js");
const SuffixArray = require("mnemonist/suffix-array.js");
const SymSpell = require("mnemonist/symspell.js");
const Trie = require("mnemonist/trie.js");
const TrieMap = require("mnemonist/trie-map.js");
const binarySearch = require("mnemonist/utils/binary-search.js");
const bitwise = require("mnemonist/utils/bitwise.js");
const comparators = require("mnemonist/utils/comparators.js");
const hashTables = require("mnemonist/utils/hash-tables.js");
const iterables = require("mnemonist/utils/iterables.js");
const merge = require("mnemonist/utils/merge.js");
const murmurhash3 = require("mnemonist/utils/murmurhash3.js");
const typedArrays = require("mnemonist/utils/typed-arrays.js");
const Vector = require("mnemonist/vector.js");
const VPTree = require("mnemonist/vp-tree.js");

// Strict-mode-safe insertion sort (upstream mnemonist/sort/insertion.js omits `var i`).
function inplaceInsertionSort(array: any, lo: number, hi: number) {
  let j: number;
  let current: any;
  for (let i = lo + 1; i < hi; i++) {
    current = array[i];
    j = i - 1;
    while (j >= lo && array[j] > current) {
      array[j + 1] = array[j];
      j--;
    }
    array[j + 1] = current;
  }
  return array;
}

function inplaceInsertionSortIndices(values: any, indices: any, lo: number, hi: number) {
  let j: number;
  let currentIndex: number;
  let currentValue: any;
  for (let i = lo + 1; i < hi; i++) {
    currentIndex = indices[i];
    currentValue = values[currentIndex];
    j = i - 1;
    while (j >= lo && values[indices[j]] > currentValue) {
      indices[j + 1] = indices[j];
      j--;
    }
    indices[j + 1] = currentIndex;
  }
  return indices;
}

// Fast O(min(m, n))-space Levenshtein distance (mirrors run_code's mnemonist export).
function levenshtein(a: string, b: string): number {
  if (a === b) return 0;
  let la = a.length;
  let lb = b.length;
  let s = 0;
  while (s < la && s < lb && a.charCodeAt(s) === b.charCodeAt(s)) s++;
  while (la > s && lb > s && a.charCodeAt(la - 1) === b.charCodeAt(lb - 1)) {
    la--;
    lb--;
  }
  la -= s;
  lb -= s;
  if (la === 0) return lb;
  if (lb === 0) return la;
  if (lb > la) {
    const t = a;
    a = b;
    b = t;
    const tl = la;
    la = lb;
    lb = tl;
  }
  const row = new Int32Array(lb + 1);
  for (let j = 0; j <= lb; j++) row[j] = j;
  for (let i = 1; i <= la; i++) {
    let prev = row[0];
    const ca = a.charCodeAt(s + i - 1);
    row[0] = i;
    for (let j = 1; j <= lb; j++) {
      const old = row[j];
      if (ca === b.charCodeAt(s + j - 1)) {
        row[j] = prev;
      } else {
        let mn = prev;
        if (old < mn) mn = old;
        if (row[j - 1] < mn) mn = row[j - 1];
        row[j] = mn + 1;
      }
      prev = old;
    }
  }
  return row[lb];
}

// Lowrance-Wagner Damerau-Levenshtein distance (matching mnemonist/symspell.js).
function damerauLevenshtein(source: string, target: string): number {
  const m = source.length;
  const n = target.length;
  if (m === 0) return n;
  if (n === 0) return m;
  const stride = n + 2;
  const H = new Int32Array((m + 2) * stride);
  const inf = m + n;
  H[0] = inf;
  for (let i = 0; i <= m; i++) {
    H[(i + 1) * stride] = inf;
    H[(i + 1) * stride + 1] = i;
  }
  for (let j = 0; j <= n; j++) {
    H[j + 1] = inf;
    H[stride + j + 1] = j;
  }
  const sd = new Map<number, number>();
  for (let i = 1; i <= m; i++) {
    let db = 0;
    const sc = source.charCodeAt(i - 1);
    for (let j = 1; j <= n; j++) {
      const tc = target.charCodeAt(j - 1);
      const i1 = sd.get(tc) ?? 0;
      const j1 = db;
      let cost: number;
      if (sc === tc) {
        cost = H[i * stride + j];
        db = j;
      } else {
        const a = H[i * stride + j];
        const b = H[(i + 1) * stride + j];
        const c = H[i * stride + j + 1];
        cost = (a < b ? (a < c ? a : c) : b < c ? b : c) + 1;
      }
      const trans = H[i1 * stride + j1] + (i - i1 - 1) + 1 + (j - j1 - 1);
      H[(i + 1) * stride + j + 1] = trans < cost ? trans : cost;
    }
    sd.set(sc, i);
  }
  return H[(m + 1) * stride + n + 1];
}

const MinHeap = Heap.MinHeap;
const MaxHeap = Heap.MaxHeap;
const MinFibonacciHeap = FibonacciHeap.MinFibonacciHeap;
const MaxFibonacciHeap = FibonacciHeap.MaxFibonacciHeap;
const GeneralizedSuffixArray = SuffixArray.GeneralizedSuffixArray;
const {
  Uint8Vector,
  Uint8ClampedVector,
  Int8Vector,
  Uint16Vector,
  Int16Vector,
  Uint32Vector,
  Int32Vector,
  Float32Vector,
  Float64Vector,
  PointerVector,
} = Vector;
const { inplaceQuickSort, inplaceQuickSortIndices } = quickSort;
const {
  search,
  lowerBound,
  upperBound,
  lowerBoundIndices,
  searchWithComparator,
  lowerBoundWithComparator,
  upperBoundWithComparator,
} = binarySearch;

const Mnemonist = {
  BiMap,
  BitSet,
  BitVector,
  BKTree,
  BloomFilter,
  CircularBuffer,
  CritBitTreeMap,
  DefaultMap,
  DefaultWeakMap,
  FibonacciHeap,
  MinFibonacciHeap,
  MaxFibonacciHeap,
  FixedCritBitTreeMap,
  FixedDeque,
  FixedReverseHeap,
  FixedStack,
  FuzzyMap,
  FuzzyMultiMap,
  GeneralizedSuffixArray,
  HashedArrayTree,
  Heap,
  MinHeap,
  MaxHeap,
  InvertedIndex,
  KDTree,
  LinkedList,
  LRUCache,
  LRUCacheWithDelete,
  LRUMap,
  LRUMapWithDelete,
  MultiArray,
  MultiMap,
  MultiSet,
  PassjoinIndex,
  Queue,
  SemiDynamicTrie,
  set,
  SparseMap,
  SparseQueueSet,
  SparseSet,
  Stack,
  StaticDisjointSet,
  StaticIntervalTree,
  SuffixArray,
  SymSpell,
  Trie,
  TrieMap,
  Vector,
  Uint8Vector,
  Uint8ClampedVector,
  Int8Vector,
  Uint16Vector,
  Int16Vector,
  Uint32Vector,
  Int32Vector,
  Float32Vector,
  Float64Vector,
  PointerVector,
  VPTree,
  levenshtein,
  damerauLevenshtein,
  inplaceQuickSort,
  inplaceQuickSortIndices,
  inplaceInsertionSort,
  inplaceInsertionSortIndices,
  search,
  lowerBound,
  upperBound,
  lowerBoundIndices,
  searchWithComparator,
  lowerBoundWithComparator,
  upperBoundWithComparator,
  binarySearch,
  bitwise,
  comparators,
  hashTables,
  iterables,
  merge,
  murmurhash3,
  typedArrays,
};

(globalThis as any).mnemonist = Mnemonist;

export {
  BiMap,
  BitSet,
  BitVector,
  BKTree,
  BloomFilter,
  CircularBuffer,
  CritBitTreeMap,
  DefaultMap,
  DefaultWeakMap,
  FibonacciHeap,
  MinFibonacciHeap,
  MaxFibonacciHeap,
  FixedCritBitTreeMap,
  FixedDeque,
  FixedReverseHeap,
  FixedStack,
  FuzzyMap,
  FuzzyMultiMap,
  GeneralizedSuffixArray,
  HashedArrayTree,
  Heap,
  MinHeap,
  MaxHeap,
  InvertedIndex,
  KDTree,
  LinkedList,
  LRUCache,
  LRUCacheWithDelete,
  LRUMap,
  LRUMapWithDelete,
  MultiArray,
  MultiMap,
  MultiSet,
  PassjoinIndex,
  Queue,
  SemiDynamicTrie,
  set,
  SparseMap,
  SparseQueueSet,
  SparseSet,
  Stack,
  StaticDisjointSet,
  StaticIntervalTree,
  SuffixArray,
  SymSpell,
  Trie,
  TrieMap,
  Vector,
  Uint8Vector,
  Uint8ClampedVector,
  Int8Vector,
  Uint16Vector,
  Int16Vector,
  Uint32Vector,
  Int32Vector,
  Float32Vector,
  Float64Vector,
  PointerVector,
  VPTree,
  levenshtein,
  damerauLevenshtein,
  inplaceQuickSort,
  inplaceQuickSortIndices,
  inplaceInsertionSort,
  inplaceInsertionSortIndices,
  search,
  lowerBound,
  upperBound,
  lowerBoundIndices,
  searchWithComparator,
  lowerBoundWithComparator,
  upperBoundWithComparator,
  binarySearch,
  bitwise,
  comparators,
  hashTables,
  iterables,
  merge,
  murmurhash3,
  typedArrays,
};

export default Mnemonist;
