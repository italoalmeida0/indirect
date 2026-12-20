export default {
  name: "obliterator",
  displayName: "Obliterator Iterators",
  icon: "iconoven:repeat",
  base: false,
  usable: "yolo",
  provides: ["obliterator"],
  description:
    "Activate when writing JavaScript in run_code or interactive Generative UI widgets that need lazy zero-allocation iterator pipelines, combinatorics (combinations, permutations, powerSet), streaming regex match/split, TypedArray collection (takeInto), chaining/filtering/mapping over large generators or mnemonist/graphology iterators without materializing intermediate arrays, or uniform iteration across Arrays/Sets/Maps/Objects. Skip for trivial loops or small array operations.",
  permissions: {},
  body: `## Obliterator — Built-In Lazy Iterators & Combinatorics

Indirect Code ships the **complete \`obliterator\` library** offline in **both** JavaScript runtimes (zero \`npm install\`, zero network access):
1. **Generative UI widgets (\`widget_set\` — Talk & Agentic):** vendored browser ESM bundle served offline via the widget import map.
2. **\`run_code\` / \`--js\` (Agentic QuickJS):** unified root module, all 20 modular subpath imports, CommonJS \`require\`, and a frozen lazy global for read-only PTC mode.

### Importing & Usage Modes

- **Generative UI widgets (\`widget_set\`):**
  Always import from the root \`"obliterator"\` specifier (**never** subpath specifiers like \`"obliterator/combinations"\` in widgets — widgets use the unified offline ESM bundle; global \`obliterator.*\` also works):
  \`\`\`tsx
  import {
    Iterator, iter, chain, combinations, permutations, powerSet,
    range, map, filter, take, takeInto, consume, find, some, every,
    includes, forEach, forEachWithNullKeys, match, split,
  } from "obliterator";
  \`\`\`
  Great for: interactive combinatorics/subset/permutation visualizers, lazy streaming over large procedural datasets or \`mnemonist\`/\`graphology\` iterators, and pulling slices straight into \`Float64Array\`/\`Uint32Array\` buffers without GC spikes.

- **Full \`run_code\` / \`--js\` (Agentic ESM — preferred):**
  \`\`\`js
  // Named imports from unified entry (all 20 exports):
  import { combinations, permutations, powerSet, chain, map, filter, take, takeInto, range, match, split } from "obliterator";

  // Direct modular subpath imports:
  import combinations from "obliterator/combinations";
  import permutations from "obliterator/permutations";
  import powerSet from "obliterator/power-set";
  import takeInto from "obliterator/take-into";
  import forEach from "obliterator/foreach";
  import forEachWithNullKeys from "obliterator/foreach-with-null-keys";
  \`\`\`
- **CommonJS (\`run_code\` \`require\`):** \`const { combinations, take } = require("obliterator");\` or \`const combinations = require("obliterator/combinations");\` (optional \`.js\` suffix and \`indirect:obliterator/*\` prefix also work).
- **Read-only PTC mode (\`run_code\` with \`readonly: true\` + \`tools.*\`):**
  \`import\`/\`require\` are disabled in PTC, so access the frozen lazy global directly:
  \`\`\`js
  const { match, filter, take, combinations } = obliterator;
  const src = tools.read({ path: "server/index.ts" });
  const routes = take(filter(match(/\\/(?:api|v1)\\/[\\w\\/-]+/g, src), m => m[0].length > 5), 25);
  \`\`\`

---

### Complete Verified API Reference (All 20 Exports)

#### 1. Core Iterator Class & Coercion
- **\`Iterator\`** (\`obliterator/iterator\`):
  - \`new Iterator(nextFn)\` — wraps a \`() => ({ value, done })\` step function into an \`IterableIterator\` (\`.next()\` + \`[Symbol.iterator]()\`).
  - Statics: \`Iterator.of(...values)\`, \`Iterator.empty()\`, \`Iterator.is(value)\` (checks \`instanceof Iterator\` or duck-typed \`.next\`), \`Iterator.fromSequence(seq)\` (indexed loop over Array / TypedArray / string).
- **\`iter(target)\`** (\`obliterator/iter\`):
  - Coerces any \`Array\`, \`TypedArray\`, \`string\`, \`Iterable\`, or \`Iterator\` into an \`Iterator\` (throws if not iterable).

#### 2. Combinatorics & Numeric Ranges
- **\`range(end)\` / \`range(start, end)\` / \`range(start, end, step)\`** (\`obliterator/range\`):
  - Lazy ascending half-open range \`[start, end)\` (\`start\` defaults to \`0\`, \`step\` defaults to \`1\`; exposes \`.start\`, \`.end\`, \`.step\`).
- **\`combinations(array, r)\`** (\`obliterator/combinations\`):
  - Lazy \`C(n, r)\` r-element subsets of \`array\` (\`r\` required, \`0 <= r <= array.length\`).
- **\`permutations(array, r?)\`** (\`obliterator/permutations\`):
  - Lazy \`P(n, r)\` ordered r-tuples of \`array\` (\`r\` defaults to \`array.length\`).
- **\`powerSet(array)\`** (\`obliterator/power-set\`):
  - Lazy iterator over all \`2^n\` subsets starting with \`[]\`, ordered by subset size \`0..n\`.
- **CRITICAL ZERO-ALLOCATION BUFFER REUSE:** \`combinations\`, \`permutations\`, and \`powerSet\` (for sizes \`>= 1\`) **mutate and yield the same internal subsequence array on every step** to avoid GC overhead. When reading fields immediately inside \`for (const tuple of combinations(arr, 3))\` this is zero-allocation; if you store or collect tuples (e.g. with \`take(...)\` or \`push\`), clone each tuple first: \`take(map(combinations(arr, 3), c => c.slice()))\`!

#### 3. Lazy Pipeline Operators & Regex Streams
- **\`chain(...iterables)\`** (\`obliterator/chain\`): lazily yields all items from each iterable/iterator/sequence in order.
- **\`map(target, mapper)\`** (\`obliterator/map\`): lazily yields \`mapper(item)\` for each element.
- **\`filter(target, predicate)\`** (\`obliterator/filter\`): lazily yields items where \`predicate(item)\` is truthy.
- **\`match(pattern, string)\`** (\`obliterator/match\`):
  - Lazily executes \`pattern.exec(string)\` and yields each **\`RegExpExecArray\`** (\`m[0]\`, capture groups \`m[1]...\`, \`m.index\`). Pass a global \`/.../g\` regex for all matches (resets \`pattern.lastIndex = 0\` on completion).
- **\`split(pattern, string)\`** (\`obliterator/split\`):
  - Lazily yields string segments split by \`RegExp\` \`pattern\` (clones \`pattern\` with \`g\` flag so your regex's \`lastIndex\` is never mutated).

#### 4. Consumers, Reducers & Predicates
- **\`take(iterable, n?)\`** (\`obliterator/take\`): materializes up to \`n\` items into a new \`Array\` (drains the entire iterator if \`n\` is omitted).
- **\`takeInto(ArrayClass, iterable, n)\`** (\`obliterator/take-into\`): fills \`new ArrayClass(n)\` (e.g. \`Float64Array\`, \`Uint32Array\`, \`Array\`) with up to \`n\` items, slicing shorter if the iterator exhausts early.
- **\`consume(iterator, steps?)\`** (\`obliterator/consume\`): advances \`iterator\` for \`steps\` steps (or until exhausted) without allocating an output array.
- **\`forEach(iterable, cb)\`** (\`obliterator/foreach\`): unified iteration across \`Array\` / \`TypedArray\` / \`string\` / \`arguments\` (\`cb(val, i)\`), \`Set\` / \`Map\` (delegates to \`.forEach\`), \`Iterable\` / \`Iterator\` (\`cb(val, i)\`), and plain objects (\`cb(val, key)\`).
- **\`forEachWithNullKeys(iterable, cb)\`** (\`obliterator/foreach-with-null-keys\`): like \`forEach\`, but passes \`null\` as the 2nd argument for keyless structures (\`Array\`, \`TypedArray\`, \`string\`, \`Set\`, iterables/iterators) and actual keys for \`Map\` / plain objects.
- **\`find(iterable, predicate)\`** (\`obliterator/find\`): returns the first item matching \`predicate\`, or \`undefined\`.
- **\`some(iterable, predicate)\`** (\`obliterator/some\`): short-circuiting boolean test for any match.
- **\`every(iterable, predicate)\`** (\`obliterator/every\`): short-circuiting boolean test for all matches.
- **\`includes(iterable, value)\`** (\`obliterator/includes\`): short-circuiting \`===\` membership check.

---

### Practical Recipes
\`\`\`js
// 1. Zero-allocation search over C(50, 4) combinations — stop on first solution
import { combinations, find } from "obliterator";
const matchTuple = find(combinations(candidates, 4), ([a, b, c, d]) => a + b + c + d === target);
const saved = matchTuple ? matchTuple.slice() : null;

// 2. Materialize 10,000 computed floats directly into Float64Array (zero intermediate Array)
import { range, map, takeInto } from "obliterator";
const ys = takeInto(Float64Array, map(range(0, 10000), i => Math.sin(i * 0.01)), 10000);

// 3. Stream top-50 regex capture groups from a huge log without String.matchAll array churn
import { match, map, filter, take } from "obliterator";
const slowMs = take(filter(map(match(/duration=(\\d+)ms/g, logText), m => Number(m[1])), ms => ms > 250), 50);

// 4. Safely collect cloned subsets from powerSet
import { powerSet, map, take } from "obliterator";
const subsets = take(map(powerSet(["A", "B", "C"]), s => s.slice()));
\`\`\`

### Companion Algorithmic Suite Skills
- \`mnemonist\` — data structures whose iterators compose seamlessly with \`obliterator\`.
- \`pandemonium\` — stream sampling (\`ReservoirSampler\`, \`WeightedReservoirSampler\`) and seeded shuffling.
- \`graphology\` — graph traversal & lazy \`.nodeEntries()\` / \`.edgeEntries()\` iterators.
- \`talisman\` — NLP metrics, tokenizers, phonetics & clustering.
`,
};
