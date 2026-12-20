export default {
  name: "pandemonium",
  displayName: "Pandemonium Randomness",
  icon: "iconoven:dice-pair",
  base: false,
  usable: "yolo",
  provides: ["pandemonium"],
  description:
    "Activate when writing JavaScript in run_code or interactive Generative UI widgets that need seeded/reproducible PRNG sampling, unbiased Fisher-Yates shuffling, O(log n) cached weighted choice, unbiased k-sampling without replacement (Algorithm L geometric reservoir, Fisher-Yates sample, bootstrap with replacement), streaming reservoir or A-ES weighted reservoir sampling, random distinct pairs, or procedural/Monte Carlo simulations. Skip for single trivial Math.random() calls.",
  permissions: {},
  body: `## Pandemonium — Built-In Sampling, Shuffling & Weighted Randomness

Indirect Code ships the **complete \`pandemonium\` library** offline in **both** JavaScript runtimes (zero \`npm install\`, zero network access):
1. **Generative UI widgets (\`widget_set\` — Talk & Agentic):** vendored browser ESM bundle served offline via the widget import map.
2. **\`run_code\` / \`--js\` (Agentic QuickJS with native C99 acceleration):** unified root module, all modular subpath imports, CommonJS \`require\`, a frozen lazy global for read-only PTC mode, and native C99 fast paths for hot shuffling & weighted indexing.

### Importing & Usage Modes

- **Generative UI widgets (\`widget_set\`):**
  Always import from the root \`"pandemonium"\` specifier (**never** subpath specifiers like \`"pandemonium/weighted-choice"\` in widgets — widgets use the unified offline ESM bundle; global \`pandemonium.*\` also works):
  \`\`\`tsx
  import {
    random, randomFloat, randomBoolean, randomIndex, randomUint32, randomString,
    randomTypedInts, randomTypedFloats,
    choice, weightedChoice, weightedRandomIndex,
    createChoice, createWeightedChoice, createCachedWeightedChoice,
    createWeightedRandomIndex, createCachedWeightedRandomIndex,
    shuffle, shuffleInPlace, createShuffle, createShuffleInPlace,
    FisherYatesPermutation, fisherYatesSample, geometricReservoirSample,
    reservoirSample, ReservoirSampler, weightedReservoirSample, WeightedReservoirSampler,
    sampleWithReplacements, randomPair, randomOrderedPair, samplePairs, sampleOrderedPairs,
  } from "pandemonium";
  \`\`\`
  Great for: deterministic seeded procedural games/terrain/card decks, Monte Carlo & bootstrap simulators, weighted loot/event tables, unbiased A/B or population sampling, and random graph/pair generation.

- **Full \`run_code\` / \`--js\` (Agentic ESM — preferred):**
  \`\`\`js
  // Named imports from unified entry (all 55 exports):
  import { choice, weightedChoice, createCachedWeightedChoice, shuffle, geometricReservoirSample, ReservoirSampler } from "pandemonium";

  // Direct modular subpath imports:
  import weightedChoice, { createWeightedChoice, createCachedWeightedChoice } from "pandemonium/weighted-choice";
  import weightedRandomIndex, { createCachedWeightedRandomIndex } from "pandemonium/weighted-random-index";
  import shuffle, { createShuffle } from "pandemonium/shuffle";
  import shuffleInPlace, { createShuffleInPlace } from "pandemonium/shuffle-in-place";
  import { FisherYatesPermutation } from "pandemonium/fisher-yates-permutation";
  import reservoirSample, { ReservoirSampler } from "pandemonium/reservoir-sample";
  import weightedReservoirSample, { WeightedReservoirSampler } from "pandemonium/weighted-reservoir-sample";
  import geometricReservoirSample from "pandemonium/geometric-reservoir-sample";
  import { randomUint32, createRandomUint32 } from "pandemonium/random-typed-int";
  \`\`\`
- **CommonJS (\`run_code\` \`require\`):** \`const { shuffle, weightedChoice } = require("pandemonium");\` or \`const shuffle = require("pandemonium/shuffle");\` (optional \`.js\` suffix and \`indirect:pandemonium/*\` prefix also work).
- **Read-only PTC mode (\`run_code\` with \`readonly: true\` + \`tools.*\`):**
  \`import\`/\`require\` are disabled in PTC, so access the frozen lazy global directly:
  \`\`\`js
  const { geometricReservoirSample, createShuffle } = pandemonium;
  const files = tools.glob({ pattern: "**/*.test.ts" }).trim().split("\\n").filter(Boolean);
  const sample10 = geometricReservoirSample(10, files);
  \`\`\`

### Native C99 Fast Paths (In \`run_code\` QuickJS)
- **\`shuffle\` / \`shuffleInPlace\`** and **\`weightedRandomIndex\` / cached CDF weighted indexing** dispatch to native C99 Fisher-Yates and binary-search CDF kernels in QuickJS when using the default RNG on arrays and numeric TypedArrays.

### Seeded / Deterministic PRNG Pattern
Every function ships a \`create<Name>(rng)\` factory taking any uniform \`rng: () => number\` in \`[0, 1)\`:
\`\`\`js
function mulberry32(seed) {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}
const rng = mulberry32(42);
const seededShuffle = createShuffle(rng);
const seededSample = createGeometricReservoirSample(rng);
\`\`\`

---

### Complete Verified API Reference (All 23 Modules)

#### 1. Random Primitives
- **\`random(min, max)\`** / \`createRandom(rng)\` (\`pandemonium/random\`): uniform **inclusive** integer \`min <= n <= max\`.
- **\`randomFloat(min, max)\`** / \`createRandomFloat(rng)\` (\`pandemonium/random-float\`): uniform float in \`[min, max)\`.
- **\`randomBoolean()\`** / \`createRandomBoolean(rng)\` (\`pandemonium/random-boolean\`): \`rng() < 0.5\`.
- **\`randomIndex(arrayOrLength)\`** / \`createRandomIndex(rng)\` (\`pandemonium/random-index\`): integer in \`[0, length - 1]\`.
- **\`randomUint32()\`** / \`createRandomUint32(rng)\` (\`pandemonium/random-typed-int\`): integer in \`[0, 2^32 - 2]\`.
- **\`randomTypedInts(outArr, min, max)\`** / **\`randomTypedFloats(outArr, min, max)\`**: bulk-fills a TypedArray in place with inclusive integers \`[min, max]\` or floats \`[min, max)\` and returns \`outArr\` (C99-accelerated in \`run_code\`; Gen-UI also accepts an optional 4th \`rng\` argument).
- **\`randomString(len)\` / \`randomString(minLen, maxLen)\`** / \`createRandomString(rng, alphabet?)\` (\`pandemonium/random-string\`): default alphabet \`a-zA-Z0-9\`; pass a custom string or char array as \`alphabet\`.

#### 2. Uniform & Weighted Choices
- **\`choice(array)\`** / \`createChoice(rng)\` (\`pandemonium/choice\`): uniform random element from \`array\`.
- **\`weightedRandomIndex(weights)\`** (\`pandemonium/weighted-random-index\`) & **\`weightedChoice(weights)\`** (\`pandemonium/weighted-choice\`):
  - Default call expects an array of numeric weights (O(n) single-pass King-of-the-hill; no pre-sum needed).
  - Custom objects or RNG: \`createWeightedChoice({ rng?, getWeight: (item, i) => w })\` or \`createWeightedRandomIndex({ rng?, getWeight })\` (or pass \`rng\` directly for numeric arrays).
  - **O(log n) Repeated Draws (Cached Float64Array CDF):** \`const pick = createCachedWeightedChoice({ rng?, getWeight? }, items)\` / \`createCachedWeightedRandomIndex(rngOrOpts, items)\` — precomputes cumulative weights once so every \`pick()\` runs in O(log n) via binary search!

#### 3. Shuffling & Incremental Permutations
- **\`shuffle(array)\`** / \`createShuffle(rng)\` (\`pandemonium/shuffle\`): returns a new unbiased Fisher-Yates shuffled copy.
- **\`shuffleInPlace(array)\`** / \`createShuffleInPlace(rng)\` (\`pandemonium/shuffle-in-place\`): mutates \`array\` in place (returns \`undefined\`).
- **\`new FisherYatesPermutation(length, rng?)\`** (\`pandemonium/fisher-yates-permutation\`):
  - Compact TypedArray-backed incremental index shuffler: \`.permute()\` yields the next unique index in \`[0, length)\` (throws once exhausted); \`.reset()\` restarts a fresh permutation; \`.shrink(newLength)\` narrows the domain; \`.reorder()\` restores identity order.

#### 4. Sampling Without / With Replacement
| Need | Function (\`create*\` factory) | Complexity & Notes |
|---|---|---|
| Small \`k << n\` from array or length \`n\` | \`geometricReservoirSample(k, arrOrN)\` | **Algorithm L** \`O(k (1 + log(n/k)))\` — fastest for small \`k\`; accepts integer \`n\` to sample indices |
| Moderate/large \`k\` (non-mutating) | \`fisherYatesSample(k, array)\` | \`O(n)\` copy + \`k\` swaps — best when \`k\` is a large fraction of \`n\` |
| Zero-copy \`O(k)\` temporary swap | \`dangerouslyMutatingSample(k, array)\` | \`O(k)\` time & memory; mutates \`array\` briefly then reverses all swaps before returning |
| Simple \`Set\` rejection (\`k << n\`) | \`naiveSample(k, arrOrN)\` | Fast for tiny \`k\`; slows as \`k -> n\`; accepts integer \`n\` |
| Bootstrap / with replacement | \`sampleWithReplacements(k, array)\` | \`O(k)\`; items may repeat |

#### 5. Streaming Reservoir Samplers
- **\`reservoirSample(k, array)\`** / \`createReservoirSample(rng)\` / **\`new ReservoirSampler(k, rng?)\`** (\`pandemonium/reservoir-sample\`):
  - Uniform single-pass streaming sample: call \`sampler.process(item)\` for each element, then \`sampler.end()\` to get the array of \`<= k\` sampled items (throws if \`.process()\` is called after \`.end()\`).
- **\`weightedReservoirSample(k, weights)\`** / \`createWeightedReservoirSample(rngOrOpts)\` / **\`new WeightedReservoirSampler(k, rngOrOpts)\`** (\`pandemonium/weighted-reservoir-sample\`):
  - Efraimidis-Spirakis **Algorithm A-ES** (weighted sampling without replacement using \`FixedReverseHeap\`).
  - **Required 2nd arg for class:** always pass an \`rng\` function OR \`{ rng?, getWeight }\` to \`new WeightedReservoirSampler(k, opts)\` (e.g. \`new WeightedReservoirSampler(5, { getWeight: x => x.score })\` or \`new WeightedReservoirSampler(5, Math.random)\` — omitting the 2nd arg throws!).

#### 6. Distinct Pair Sampling
- **\`randomPair(arrOrN)\`** / \`createRandomPair(rng)\` (\`pandemonium/random-pair\`): single unordered distinct pair \`[a, b]\` (\`i < j\`; pass integer \`n\` for index pairs; throws if \`n < 2\`).
- **\`randomOrderedPair(arrOrN)\`** / \`createRandomOrderedPair(rng)\` (\`pandemonium/random-ordered-pair\`): single ordered distinct pair \`[a, b]\` (\`i !== j\`).
- **\`samplePairs(k, arrOrN)\`** / \`createSamplePairs(rng)\` (\`pandemonium/sample-pairs\`): \`k\` unique unordered pairs without replacement.
- **\`sampleOrderedPairs(k, arrOrN)\`** / \`createSampleOrderedPairs(rng)\` (\`pandemonium/sample-ordered-pairs\`): \`k\` unique ordered pairs without replacement.

---

### Practical Recipes
\`\`\`js
// 1. O(log n) seeded weighted drops (100k Monte Carlo trials in milliseconds)
import { createCachedWeightedChoice } from "pandemonium";
const loot = [{ id: "common", w: 70 }, { id: "rare", w: 25 }, { id: "epic", w: 5 }];
const roll = createCachedWeightedChoice({ rng: mulberry32(7), getWeight: x => x.w }, loot);
const counts = { common: 0, rare: 0, epic: 0 };
for (let i = 0; i < 10000; i++) counts[roll().id]++;

// 2. Streaming weighted reservoir sample without replacement (Algorithm A-ES)
import { WeightedReservoirSampler } from "pandemonium";
const sampler = new WeightedReservoirSampler(10, { getWeight: doc => doc.views });
for (const doc of stream) sampler.process(doc);
const topWeighted10 = sampler.end();
\`\`\`

### Companion Algorithmic Suite Skills
- \`graphology\` — pass any seeded \`rng\` directly to \`generators.random.*\`, \`communitiesLouvain\`, and \`layout.random\` / \`layout.circlepack\`.
- \`talisman\` — pass seeded \`rng\` to \`hash.minhash\` and \`clustering.nnDescent\`.
- \`obliterator\` — lazy iterator pipelines feeding \`ReservoirSampler\` / \`WeightedReservoirSampler\`.
- \`mnemonist\` — \`FixedReverseHeap\` & TypedArray structures backing fast sampling/top-K.
`,
};
