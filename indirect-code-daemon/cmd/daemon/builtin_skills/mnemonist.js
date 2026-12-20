export default {
  name: "mnemonist",
  displayName: "Mnemonist Data Structures",
  icon: "iconoven:database",
  base: false,
  usable: "yolo",
  provides: ["mnemonist"],
  description:
    "Activate when writing non-trivial JavaScript in run_code or interactive Generative UI widgets that benefit from high-performance data structures or indexing algorithms (priority queues/heaps/A*, O(1) LRU caches, BitSet/BitVector rank & select, BloomFilter, Trie/TrieMap/CritBitTreeMap, KDTree spatial k-NN, StaticIntervalTree overlap queries, SuffixArray/LCS, SymSpell/BKTree/PassjoinIndex/VPTree fuzzy & metric search, InvertedIndex, SparseSet/SparseMap, StaticDisjointSet union-find, TypedArray vectors, introsort, binary search, or Set algebra). Skip for simple edits, short scripts, or basic widgets.",
  permissions: {},
  body: `## Mnemonist — Built-In High-Performance Data Structures

Indirect Code ships the **complete \`mnemonist\` library** offline in **both** JavaScript runtimes (zero \`npm install\`, zero network access):
1. **\`run_code\` / \`--js\` (Agentic QuickJS):** 57 lazy-loaded modules backed by **native C99 accelerators** compiled directly into the QuickJS VM.
2. **Generative UI widgets (\`widget_set\` — Talk & Agentic):** vendored browser ESM bundle served offline via the widget import map.

### Importing & Usage Modes

- **Generative UI widgets (\`widget_set\`):**
  Always import from the root \`"mnemonist"\` specifier (**never** subpath specifiers like \`"mnemonist/heap"\` in widgets — widgets use the unified offline ESM bundle):
  \`\`\`tsx
  import {
    Heap, MinHeap, MaxHeap, LRUCache, BitSet, BloomFilter, Trie, TrieMap,
    KDTree, StaticIntervalTree, SuffixArray, SymSpell, BKTree, VPTree,
    PassjoinIndex, InvertedIndex, SparseSet, StaticDisjointSet, MultiSet,
    MultiMap, BiMap, DefaultMap, Queue, Stack, CircularBuffer, set,
    levenshtein, damerauLevenshtein, inplaceQuickSort, lowerBound, upperBound,
  } from "mnemonist";
  // Or namespace / global: import * as mnemonist from "mnemonist";
  \`\`\`
  Great for: A*/Dijkstra pathfinding (\`MinHeap\`), 2D/3D spatial k-NN & broadphase (\`KDTree\`, \`StaticIntervalTree\`), real-time autocomplete & typo-tolerant search (\`Trie\`, \`SymSpell\`, \`BKTree\`, \`InvertedIndex\`), connected components / mazes / clustering (\`StaticDisjointSet\`), LRU cache & Bloom filter interactive simulators, and fast typed-array buffers (\`CircularBuffer\`, \`BitSet\`, \`SparseSet\`).

- **Full \`run_code\` / \`--js\` (Agentic ESM — preferred):**
  \`\`\`js
  // Named imports from unified entry (all 61 exports):
  import { Heap, MinHeap, MaxHeap, LRUCache, BitSet, BloomFilter, Trie, KDTree, StaticIntervalTree, SuffixArray, SymSpell, BKTree, PassjoinIndex, levenshtein, set } from "mnemonist";

  // Direct modular subpath imports (only instantiates that module):
  import Heap, { MinHeap, MaxHeap, nsmallest, nlargest } from "mnemonist/heap";
  import LRUCache from "mnemonist/lru-cache";
  import * as setOps from "mnemonist/set";
  import { inplaceQuickSort, inplaceQuickSortIndices } from "mnemonist/sort/quick";
  import { search, lowerBound, upperBound } from "mnemonist/utils/binary-search";
  import { levenshtein, damerauLevenshtein } from "mnemonist/utils/levenshtein";
  \`\`\`
- **CommonJS (\`run_code\` \`require\`):** \`const { Heap, LRUCache } = require("mnemonist");\` or \`const Heap = require("mnemonist/heap");\` (optional \`.js\` suffix and \`indirect:mnemonist/*\` prefix also work).
- **Read-only PTC mode (\`run_code\` with \`readonly: true\` + \`tools.*\`):**
  \`import\`/\`require\` are disabled in PTC, so access the frozen lazy global directly:
  \`\`\`js
  const { Trie, InvertedIndex, MultiSet, BitSet, BloomFilter, Heap } = mnemonist;
  const files = tools.glob({ pattern: "**/*.ts" }).trim().split("\\n").filter(Boolean);
  \`\`\`

### Native C-Accelerated Fast Paths (In \`run_code\` QuickJS)

Prefer TypedArrays (\`Float64Array\`, \`Uint32Array\`, \`Int32Array\`, \`Uint16Array\`, \`Uint8Array\`) and string inputs where supported to hit zero-copy C99 kernels automatically:
- **\`BitSet\` / \`BitVector\`**: hardware \`popcount\` + word-skipping \`rank(i)\` and \`select(r)\` directly on \`Uint32Array\`.
- **\`BloomFilter\` & \`utils/murmurhash3\`**: zero-allocation UTF-16 C MurmurHash3 + multi-probe bit test/set directly on \`Uint8Array\`.
- **\`SuffixArray\` & \`GeneralizedSuffixArray\`**: O(n) linear-time Karkkainen-Sanders DC3 suffix sorting + C LCP scan for \`longestCommonSubsequence()\`.
- **\`KDTree\`**: native C build, \`nearestNeighbor\`, \`kNearestNeighbors\`, and \`linearKNearestNeighbors\` over \`Float64Array\` axes.
- **\`StaticIntervalTree\`**: native C DFS for \`intervalsContainingPoint(x)\` and \`intervalsOverlappingInterval([lo, hi])\` on numeric intervals.
- **\`SymSpell\` & \`utils/levenshtein\`**: native C Lowrance-Wagner \`damerauLevenshtein(a, b)\` and O(min(m, n))-space \`levenshtein(a, b)\` — pass \`levenshtein\` directly to \`BKTree\`, \`PassjoinIndex\`, or \`VPTree\` for C-speed metric/fuzzy search.
- **\`sort/quick\` & \`utils/binary-search\`**: native C introsort (guaranteed O(n log n), zero stack overflow) for \`inplaceQuickSort\` / \`inplaceQuickSortIndices\` + C \`search\` / \`lowerBound\` / \`upperBound\` / \`lowerBoundIndices\` on TypedArrays.
- **\`Heap.nsmallest(n, typedArr)\` / \`Heap.nlargest(n, typedArr)\`**: native C top-K binary heap selection on numeric TypedArrays.
- **\`StaticDisjointSet\`**: native C parent initialization and \`mapping()\` path-compressed component numbering.

---

### Quick Selection Matrix

| Problem | Best Structure | Import Subpath |
|---|---|---|
| Priority queue / Dijkstra / A* / Top-K | \`Heap\`, \`MinHeap\`, \`MaxHeap\`, \`FixedReverseHeap\`, \`FibonacciHeap\` | \`mnemonist/heap\`, \`fixed-reverse-heap\`, \`fibonacci-heap\` |
| Bounded O(1) cache (no GC churn) | \`LRUCache\`, \`LRUCacheWithDelete\`, \`LRUMap\`, \`LRUMapWithDelete\` | \`mnemonist/lru-cache\`, \`lru-cache-with-delete\`, \`lru-map\`, \`lru-map-with-delete\` |
| FIFO queue / LIFO stack / ring buffer | \`Queue\`, \`Stack\`, \`FixedStack\`, \`FixedDeque\`, \`CircularBuffer\`, \`LinkedList\` | \`mnemonist/queue\`, \`stack\`, \`fixed-stack\`, \`fixed-deque\`, \`circular-buffer\`, \`linked-list\` |
| Prefix autocomplete / routing / token tries | \`Trie\`, \`TrieMap\`, \`CritBitTreeMap\`, \`FixedCritBitTreeMap\`, \`SemiDynamicTrie\` | \`mnemonist/trie\`, \`trie-map\`, \`critbit-tree-map\`, \`fixed-critbit-tree-map\`, \`semi-dynamic-trie\` |
| Typo / edit-distance / fuzzy search | \`SymSpell\`, \`PassjoinIndex\`, \`BKTree\`, \`VPTree\`, \`FuzzyMap\`, \`FuzzyMultiMap\` | \`mnemonist/symspell\`, \`passjoin-index\`, \`bk-tree\`, \`vp-tree\`, \`fuzzy-map\`, \`fuzzy-multi-map\` |
| Document / keyword inverted search | \`InvertedIndex\` | \`mnemonist/inverted-index\` |
| Substring search / longest common substring | \`SuffixArray\`, \`GeneralizedSuffixArray\` | \`mnemonist/suffix-array\` (\`generalized-suffix-array\`) |
| Spatial k-NN (2D/3D/N-D points) | \`KDTree\` | \`mnemonist/kd-tree\` |
| Time / coordinate interval overlaps | \`StaticIntervalTree\` | \`mnemonist/static-interval-tree\` |
| Connected components / union-find | \`StaticDisjointSet\` | \`mnemonist/static-disjoint-set\` |
| Dense flags / succinct rank & select | \`BitSet\`, \`BitVector\` | \`mnemonist/bit-set\`, \`bit-vector\` |
| Fast probabilistic membership | \`BloomFilter\` | \`mnemonist/bloom-filter\` |
| O(1) clearable integer sets/maps (0..N-1) | \`SparseSet\`, \`SparseMap\`, \`SparseQueueSet\` | \`mnemonist/sparse-set\`, \`sparse-map\`, \`sparse-queue-set\` |
| Growable TypedArray / chunked array | \`Vector\` (\`Uint32Vector\`, \`Float64Vector\`, ...), \`HashedArrayTree\`, \`MultiArray\` | \`mnemonist/vector\`, \`hashed-array-tree\`, \`multi-array\` |
| Frequency counting / multi-value maps | \`MultiSet\`, \`MultiMap\` | \`mnemonist/multi-set\`, \`multi-map\` |
| Bi-directional / auto-default maps | \`BiMap\`, \`DefaultMap\`, \`DefaultWeakMap\` | \`mnemonist/bi-map\`, \`default-map\`, \`default-weak-map\` |
| Set algebra & similarity metrics | \`set\` (\`union\`, \`intersection\`, \`difference\`, \`jaccard\`, \`overlap\`, ...) | \`mnemonist/set\` |

---

### Complete API Reference by Category

#### 1. Classics
- **\`Heap\` / \`MinHeap\` / \`MaxHeap\`** (\`mnemonist/heap\`):
  - \`new Heap(comparator?)\`, \`new MinHeap(cmp?)\`, \`new MaxHeap(cmp?)\`, \`.size\`, \`.push(x)\`, \`.pop()\`, \`.peek()\`, \`.replace(x)\`, \`.pushpop(x)\`, \`.consume()\` (drains sorted), \`.clear()\`.
  - Statics: \`Heap.from(iter, cmp?)\`, \`Heap.nsmallest(n, iter)\` / \`Heap.nsmallest(cmp, n, iter)\`, \`Heap.nlargest(n, iter)\` / \`Heap.nlargest(cmp, n, iter)\`, \`Heap.heapify(cmp, arr)\`, \`Heap.push/pop/replace/pushpop/consume\`.
- **\`LRUCache\` / \`LRUCacheWithDelete\` / \`LRUMap\` / \`LRUMapWithDelete\`** (\`mnemonist/lru-cache\`, \`lru-cache-with-delete\`, \`lru-map\`, \`lru-map-with-delete\`):
  - \`new LRUCache(capacity)\` or \`new LRUCache(KeyArrayClass, ValueArrayClass, capacity)\` (TypedArray backing = zero GC!).
  - \`.set(k, v)\`, \`.setpop(k, v)\` (returns \`{ evicted, key, value } | null\`), \`.get(k)\`, \`.peek(k)\` (no touch), \`.has(k)\`, \`.clear()\`, \`.keys()\`, \`.values()\`, \`.entries()\`, \`LRUCache.from(iter, cap)\`.
  - \`*WithDelete\` adds \`.delete(k)\` (returns bool) and \`.remove(k, defaultVal?)\`. Use \`LRUMap\` (backed by \`Map\`) when keys are non-strings/objects; \`LRUCache\` uses a plain \`{}\` object optimized for string/int keys.
- **\`Queue\` / \`Stack\` / \`LinkedList\`** (\`mnemonist/queue\`, \`stack\`, \`linked-list\`):
  - \`Queue\`: \`.enqueue(x)\`, \`.dequeue()\`, \`.peek()\`, \`.toArray()\`, \`Queue.from(iter)\`, \`Queue.of(...)\`.
  - \`Stack\`: \`.push(x)\`, \`.pop()\`, \`.peek()\`, \`.toArray()\`, \`Stack.from(iter)\`, \`Stack.of(...)\`.
  - \`LinkedList\`: \`.push(x)\`, \`.unshift(x)\`, \`.shift()\`, \`.peek()\`, \`.first()\`, \`.last()\`, \`.toArray()\`, \`LinkedList.from(iter)\` (singly linked).
- **\`MultiMap\`** (\`mnemonist/multi-map\`):
  - \`new MultiMap(Container = Array)\` (pass \`Set\` for deduplicated values).
  - \`.set(k, v)\`, \`.get(k)\`, \`.has(k)\`, \`.delete(k)\`, \`.remove(k, v)\`, \`.multiplicity(k)\`, \`.associations()\`, \`.containers()\`, \`.forEachAssociation(fn)\`, \`MultiMap.from(iter, Container?)\`.
- **\`MultiSet\`** (\`mnemonist/multi-set\`):
  - Frequency bag: \`.add(k, count = 1)\`, \`.set(k, count)\`, \`.remove(k, count = 1)\`, \`.delete(k)\`, \`.edit(oldKey, newKey)\`, \`.multiplicity(k)\` / \`.count(k)\` / \`.get(k)\`, \`.frequency(k)\`, \`.top(n)\` → \`[[key, count], ...]\`, \`.forEachMultiplicity(fn)\`, \`MultiSet.from(iter)\`, \`MultiSet.isSubset(a, b)\`, \`MultiSet.isSuperset(a, b)\`.
- **\`Trie\` / \`TrieMap\`** (\`mnemonist/trie\`, \`trie-map\`):
  - \`new Trie(Token = String)\` (pass \`Array\` for token-sequence tries like \`["src", "api", "users"]\`).
  - \`Trie\`: \`.add(prefix)\`, \`.has(prefix)\`, \`.delete(prefix)\`, \`.find(prefix)\` → matching keys, \`.prefixes()\`, \`Trie.from(iter)\`.
  - \`TrieMap\`: \`.set(k, v)\`, \`.get(k)\`, \`.update(k, fn)\`, \`.has(k)\`, \`.delete(k)\`, \`.find(prefix)\` → \`[[key, val], ...]\`, \`TrieMap.from(iter)\`.
- **\`set\` helpers** (\`mnemonist/set\`):
  - Pure: \`union(a, b, ...)\`, \`intersection(a, b, ...)\`, \`difference(a, b)\`, \`symmetricDifference(a, b)\`, \`isSubset(a, b)\`, \`isSuperset(a, b)\`, \`intersectionSize(a, b)\`, \`unionSize(a, b)\`, \`jaccard(a, b)\`, \`overlap(a, b)\`.
  - In-place mutating \`a\`: \`add(a, b)\`, \`subtract(a, b)\`, \`intersect(a, b)\`, \`disjunct(a, b)\`.

#### 2. Low-Level, Fixed-Capacity & Typed Structures
- **\`CircularBuffer\` / \`FixedDeque\` / \`FixedStack\`** (\`mnemonist/circular-buffer\`, \`fixed-deque\`, \`fixed-stack\`):
  - \`new CircularBuffer(ArrayClass, capacity)\` (overwrites oldest on overflow; \`Array\` or any TypedArray like \`Float64Array\`).
  - \`new FixedDeque(ArrayClass, capacity)\` (throws on overflow): \`.push\`, \`.unshift\`, \`.pop\`, \`.shift\`, \`.peekFirst\`, \`.peekLast\`, \`.get(i)\`, \`.toArray()\`.
  - \`new FixedStack(ArrayClass, capacity)\`: \`.push\`, \`.pop\`, \`.peek\`, \`.clear()\`.
- **\`FixedReverseHeap\`** (\`mnemonist/fixed-reverse-heap\`):
  - Streaming top-K min-collector in fixed memory: \`new FixedReverseHeap(ArrayClass, comparator?, capacity)\` → \`.push(x)\`, \`.peek()\`, \`.consume()\` (ascending sorted top-K).
- **\`FibonacciHeap\` / \`MinFibonacciHeap\` / \`MaxFibonacciHeap\`** (\`mnemonist/fibonacci-heap\`):
  - O(1) amortized \`.push(x)\`, \`.peek()\`, \`.pop()\`, \`FibonacciHeap.from(iter, cmp?)\`.
- **\`Vector\` & Typed Vectors** (\`mnemonist/vector\`):
  - \`new Vector(TypedArrayClass, capacityOrOpts)\` or concrete \`Uint8Vector\`, \`Uint8ClampedVector\`, \`Int8Vector\`, \`Uint16Vector\`, \`Int16Vector\`, \`Uint32Vector\`, \`Int32Vector\`, \`Float32Vector\`, \`Float64Vector\`, \`PointerVector\`.
  - \`.push(v)\`, \`.pop()\`, \`.get(i)\`, \`.set(i, v)\`, \`.grow(cap?)\`, \`.resize(len)\` (use \`.resize(0)\` to reset — \`Vector\` has no \`.clear()\`), \`.reallocate(cap)\`, \`.array\`.
- **\`HashedArrayTree\` / \`MultiArray\`** (\`mnemonist/hashed-array-tree\`, \`multi-array\`):
  - \`new HashedArrayTree(ArrayClass, capacity?)\`: O(sqrt(N)) waste dynamic array (\`.push\`, \`.pop\`, \`.get\`, \`.set\`).
  - \`new MultiArray(Container, capacity)\`: fixed-capacity indexed multi-bucket array (\`.set(idx, item)\`, \`.get(idx)\`, \`.values(idx)\`, \`.multiplicity(idx)\`).
- **\`SparseSet\` / \`SparseMap\` / \`SparseQueueSet\`** (\`mnemonist/sparse-set\`, \`sparse-map\`, \`sparse-queue-set\`):
  - Integer domain \`[0, length)\` with O(1) \`.add\`/\`.has\`/\`.delete\`/\`.clear()\` and dense iteration: \`new SparseSet(length)\`, \`new SparseMap(ValueArrayClass?, length)\`, \`new SparseQueueSet(length)\` (FIFO unique integer BFS queue!).
- **\`StaticDisjointSet\`** (\`mnemonist/static-disjoint-set\`):
  - \`new StaticDisjointSet(size)\`: \`.union(x, y)\`, \`.find(x)\`, \`.connected(x, y)\`, \`.dimension\` (component count), \`.mapping()\` (C-accelerated TypedArray of component IDs), \`.compile()\` (array of component arrays).
- **\`SuffixArray\` / \`GeneralizedSuffixArray\`** (\`mnemonist/suffix-array\`):
  - \`new SuffixArray(strOrArray)\` → \`.array\` (C-accelerated O(n) DC3 suffix indices).
  - \`new GeneralizedSuffixArray([s1, s2, ...])\` → \`.longestCommonSubsequence()\` (C-accelerated LCP scan).
- **\`CritBitTreeMap\` / \`FixedCritBitTreeMap\` / \`SemiDynamicTrie\`** (\`mnemonist/critbit-tree-map\`, \`fixed-critbit-tree-map\`, \`semi-dynamic-trie\`):
  - Compact prefix-compressed string maps/tries: \`CritBitTreeMap\` (\`.set\`, \`.get\`, \`.has\`, \`.delete\`, \`.clear\`), \`FixedCritBitTreeMap\` (fixed capacity; \`.set\`, \`.get\`, \`.has\`, \`.clear\` — no \`.delete\`), \`SemiDynamicTrie\` (\`.add\`, \`.has\`, \`.clear\`).

#### 3. Information Retrieval, NLP & Metric / Spatial Indexation
- **\`SymSpell\`** (\`mnemonist/symspell\`):
  - Ultra-fast typo correction (C-accelerated Damerau-Levenshtein): \`new SymSpell({ maxDistance: 2, verbosity: 2 })\` (verbosity \`0\`=top, \`1\`=closest distance, \`2\`=all), \`.add(word)\`, \`.search(query)\` → \`[{ term, distance, count }]\`, \`SymSpell.from(words, opts)\`.
- **\`PassjoinIndex\`** (\`mnemonist/passjoin-index\`):
  - Partition-based edit-distance join/search: \`new PassjoinIndex(levenshtein, maxDist)\`, \`.add(str)\`, \`.search(query)\` → \`Set<string>\`.
- **\`BKTree\`** (\`mnemonist/bk-tree\`):
  - Discrete metric tree: \`new BKTree(levenshtein)\` or \`BKTree.from(words, levenshtein)\`, \`.add(item)\`, \`.search(maxDist, query)\` → \`[{ item, distance }]\`.
- **\`VPTree\`** (\`mnemonist/vp-tree\`):
  - Continuous/arbitrary metric space: \`new VPTree(distanceFn, items)\` → \`.nearestNeighbors(k, query)\` & \`.neighbors(radius, query)\` → \`[{ item, distance }]\`.
- **\`InvertedIndex\`** (\`mnemonist/inverted-index\`):
  - \`new InvertedIndex(tokenizerOrPair)\` (pass \`[docTokenizer, queryTokenizer]\` when documents are objects and queries are strings), \`.add(doc)\`, \`.get(query)\` → matching docs, \`.tokens()\`, \`.documents()\`.
- **\`FuzzyMap\` / \`FuzzyMultiMap\`** (\`mnemonist/fuzzy-map\`, \`fuzzy-multi-map\`):
  - Normalized-key map (\`new FuzzyMap(key => key.toLowerCase().trim())\`): \`.set(k, v)\`, \`.add(v)\`, \`.get(k)\`, \`.has(k)\`.
- **\`KDTree\`** (\`mnemonist/kd-tree\`):
  - \`KDTree.from([[label, [x, y, ...]], ...], dims)\` or \`KDTree.fromAxes([xsFloat64, ysFloat64], labels)\` → C-accelerated \`.nearestNeighbor(point)\`, \`.kNearestNeighbors(k, point)\`, \`.linearKNearestNeighbors(k, point)\`.
- **\`StaticIntervalTree\`** (\`mnemonist/static-interval-tree\`):
  - \`StaticIntervalTree.from(intervals, [startFn, endFn]?)\` → C-accelerated \`.intervalsContainingPoint(x)\`, \`.intervalsOverlappingInterval(interval)\`.

#### 4. Probabilistic, Succinct & Utility Structures
- **\`BitSet\` / \`BitVector\`** (\`mnemonist/bit-set\`, \`bit-vector\`):
  - \`new BitSet(length)\`, \`new BitVector(initialLengthOrOpts)\` (dynamic with \`.push\`, \`.pop\`, \`.resize\`, \`.grow\`).
  - \`.set(i, v = 1)\`, \`.reset(i)\`, \`.flip(i)\`, \`.get(i)\` (0|1), \`.test(i)\` (bool), \`.size\` (1-bit count), C-accelerated \`.rank(i)\` & \`.select(r)\`.
- **\`BloomFilter\`** (\`mnemonist/bloom-filter\`):
  - \`new BloomFilter(capacity)\` or \`new BloomFilter({ capacity, errorRate: 0.005 })\` → C-accelerated \`.add(str)\`, \`.test(str)\`, \`BloomFilter.from(iter, opts?)\`.
- **\`BiMap\` / \`DefaultMap\` / \`DefaultWeakMap\`** (\`mnemonist/bi-map\`, \`default-map\`, \`default-weak-map\`):
  - \`BiMap\`: bidirectional map via \`.set(k, v)\`, \`.get(k)\`, \`.inverse.get(v)\`, \`BiMap.from(iter)\`.
  - \`DefaultMap\`: \`new DefaultMap((key, idx) => ...)\` (plus \`DefaultMap.autoIncrement()\`), \`.get(k)\` auto-creates, \`.peek(k)\` reads without creating.
  - \`DefaultWeakMap\`: same with object keys and GC-safe \`WeakMap\`; factory receives \`(key)\` only (no \`idx\` second argument).

#### 5. Sorting & Low-Level Helpers
- **\`mnemonist/sort/quick\`**: \`inplaceQuickSort(arr, lo, hi)\`, \`inplaceQuickSortIndices(vals, indices, lo, hi)\` (C introsort on TypedArrays).
- **\`mnemonist/sort/insertion\`**: \`inplaceInsertionSort\`, \`inplaceInsertionSortIndices\`.
- **\`mnemonist/utils/binary-search\`**: \`search\`, \`lowerBound\`, \`upperBound\`, \`lowerBoundIndices\`, \`searchWithComparator\`, \`lowerBoundWithComparator\`, \`upperBoundWithComparator\`.
- **\`mnemonist/utils/levenshtein\`**: \`levenshtein(a, b)\`, \`damerauLevenshtein(a, b)\` (native C).
- **\`mnemonist/utils/bitwise\`**: \`popcount\`, \`table8Popcount\`, \`msb32\`, \`msb8\`, \`test\`, \`criticalBit8\`, \`criticalBit8Mask\`, \`criticalBit32Mask\`.
- **\`mnemonist/utils/murmurhash3\`**, **\`utils/typed-arrays\`** (\`getPointerArray\`, \`concat\`, \`isTypedArray\`), **\`utils/comparators\`**, **\`utils/merge\`**, **\`utils/iterables\`**, **\`utils/hash-tables\`**.

### Practical High-Performance Recipes
\`\`\`js
// 1. C-speed fuzzy symbol search across a codebase (BKTree + native C levenshtein)
import { BKTree, levenshtein } from "mnemonist";
const idx = BKTree.from(symbols, levenshtein);
const hits = idx.search(2, "getUserProflie"); // [{ item: "getUserProfile", distance: 2 }]

// 2. Top-100 largest values from 500k Float64 numbers in milliseconds (native C heap)
import { nlargest } from "mnemonist/heap";
const top100 = nlargest(100, float64Data);

// 3. Fast spatial k-NN lookup (native C KDTree)
import KDTree from "mnemonist/kd-tree";
const tree = KDTree.from(points.map((p, i) => [i, [p.x, p.y]]), 2);
const nearest5 = tree.kNearestNeighbors(5, [queryX, queryY]);
\`\`\`

### Companion Algorithmic Suite Skills
- \`graphology\` — graphs/networks, ForceAtlas2/Force/Noverlap/circular/circlepack layouts, PageRank/betweenness/closeness/HITS/Louvain communities, Dijkstra & BFS/DFS.
- \`talisman\` — NLP, string/vector metrics (Jaro-Winkler, Damerau-Levenshtein, cosine, Dice, Jaccard), phonetics, stemmers, tokenizers, fuzzy clustering & MinHash/CRC32.
- \`obliterator\` — zero-allocation lazy iterators (\`chain\`, \`map\`, \`filter\`, \`take\`, \`takeInto\`) and combinatorics (\`combinations\`, \`permutations\`, \`powerSet\`) compatible with all \`mnemonist\` iterables.
- \`pandemonium\` — seeded PRNG factories, Fisher-Yates shuffling, O(log n) cached weighted choice, unbiased k-sampling & streaming reservoir sampling.
`,
};
