export default {
  name: "talisman",
  displayName: "Talisman NLP & Metrics",
  icon: "iconoven:spell-check",
  base: false,
  usable: "yolo",
  provides: ["talisman"],
  description:
    "Activate when writing JavaScript in run_code or interactive Generative UI widgets involving NLP, string/sequence similarity or vector distances (Jaro-Winkler, Levenshtein, Damerau-Levenshtein, Hamming, LCS, Dice/Sorensen, Jaccard, Tversky, Sift4, Smith-Waterman, Ratcliff-Obershelp, Monge-Elkan, cosine, Euclidean, Manhattan, Chebyshev, Canberra, Minkowski), phonetic encoding (Soundex, Metaphone, Double Metaphone, NYSIIS, Cologne, Eudex, Caverphone, Daitch-Mokotoff), stemming (Porter, Lancaster, French/German/Spanish/Latin), tokenization (words, Treebank, sentences/Punkt, n-grams, skip-grams, syllables, hyphenation), entity deduplication/record-linkage clustering (key-collision, blocking, sorted-neighborhood, canopy, leader, VP-tree, NN-Descent), fingerprint/skeleton keyers, RAKE keyword extraction, or CRC32/MinHash LSH. Skip for trivial string operations.",
  permissions: {},
  body: `## Talisman — Built-In NLP, String/Vector Metrics, Phonetics & Fuzzy Clustering

Indirect Code ships the **complete \`talisman\` library (all 117 modules)** offline in **both** JavaScript runtimes (zero \`npm install\`, zero network access):
1. **Generative UI widgets (\`widget_set\` — Talk & Agentic):** vendored browser ESM bundle served offline via the widget import map.
2. **\`run_code\` / \`--js\` (Agentic QuickJS with native C99 acceleration):** unified root + all modular subpath imports, CommonJS \`require\`, a frozen lazy global for read-only PTC mode, and native C99 kernels for hot string/vector metrics, CRC32, and Soundex.

### Importing & Usage Modes

- **Generative UI widgets (\`widget_set\`):**
  Always import from the root \`"talisman"\` specifier (**never** subpath specifiers like \`"talisman/metrics/jaro-winkler"\` in widgets — widgets use the unified offline ESM bundle; global \`talisman.*\` also works). Do NOT waste \`fetch_url\` calls looking up APIs — every exact signature is right below, and do NOT also load \`genui_visualizers\` (core \`generative_ui\` already covers layout/SVG/Canvas):
  \`\`\`tsx
  // Quick call signatures (exact argument order — no external docs lookup needed):
  // levenshtein(a, b) | damerauLevenshtein(a, b) | jaroWinkler(a, b) -> number
  // dice(a, b) | jaccard(a, b) | cosine(vecA, vecB) -> number
  // lcs.similarity(a, b) / lcs.distance(a, b)           // OBJECT, not directly callable!
  // ratcliffObershelp.similarity(a, b) / .distance(a,b) // OBJECT, not directly callable!
  // soundex(w) -> str | doubleMetaphone(w) -> [primary, secondary] | porter(w) -> str
  // fingerprint(s) -> str | words(s) -> string[] | ngrams(n, seq) -> T[][]
  // rake({ stopwords: [...] })(sentencesOfWords) -> string[][]  (stopwords array required)
  // clustering.keyCollision({ key: fingerprint }, items) -> T[][]
  // clustering.vpTree({ distance: jaroWinkler.distance, radius: 0.15 }, items) -> T[][]

  // Category namespaces (all 117 modules):
  import {
    metrics, phonetics, stemmers, tokenizers, clustering, keyers,
    keywordExtraction, hash, inflectors, parsers, regexp, helpers,
  } from "talisman";

  // Top-level convenience exports (43 most-used functions/objects):
  import {
    levenshtein, damerauLevenshtein, jaro, jaroWinkler, hamming,
    dice, jaccard, cosine, euclidean, manhattan, chebyshev, canberra, minkowski,
    overlap, sorensen, tversky, lcs, ratcliffObershelp, sift4, smithWaterman, mongeElkan, bag,
    soundex, metaphone, doubleMetaphone, nysiis, caverphone, cologne,
    porter, lancaster, fingerprint, skeleton, omission, normalize, rake, crc32, minhash,
    ngrams, bigrams, trigrams, skipgrams, words, sentences,
  } from "talisman";
  \`\`\`
  Great for: fuzzy search & typo-similarity explorers, phonetic name matchers, stemmer/tokenizer/n-gram sandboxes, vector embedding distance matrices, document deduplication & LSH visualizers, and keyword extraction tools.

- **Full \`run_code\` / \`--js\` (Agentic ESM — preferred):**
  \`\`\`js
  // Unified root (namespaces + top-level convenience exports):
  import { jaroWinkler, cosine, doubleMetaphone, porter, clustering, keyers } from "talisman";

  // Direct modular subpath imports:
  import jaroWinkler from "talisman/metrics/jaro-winkler";
  import damerauLevenshtein from "talisman/metrics/damerau-levenshtein";
  import cosine from "talisman/metrics/cosine";
  import doubleMetaphone from "talisman/phonetics/double-metaphone";
  import porter from "talisman/stemmers/porter";
  import ngrams, { bigrams, trigrams } from "talisman/tokenizers/ngrams";
  import keyCollision from "talisman/clustering/key-collision";
  import vpTree from "talisman/clustering/vp-tree";
  import fingerprint from "talisman/keyers/fingerprint";
  import createRake from "talisman/keyword-extraction/rake";
  import crc32 from "talisman/hash/crc32";
  import createMinHash from "talisman/hash/minhash";
  \`\`\`
- **CommonJS (\`run_code\` \`require\`):** \`const { jaroWinkler, porter } = require("talisman");\` or \`const jaroWinkler = require("talisman/metrics/jaro-winkler");\`.
- **Read-only PTC mode (\`run_code\` with \`readonly: true\` + \`tools.*\`):**
  \`import\`/\`require\` are disabled in PTC, so access the frozen lazy global directly:
  \`\`\`js
  const { jaroWinkler, clustering, keyers } = talisman;
  const dupes = clustering.keyCollision({ key: keyers.fingerprint }, names);
  \`\`\`

### Native C99 Fast Paths (In \`run_code\` QuickJS)
- **String metrics:** \`levenshtein\` (+ \`.limited\`), \`damerauLevenshtein\` (+ \`.limited\`), \`jaro\`, \`jaroWinkler\`, \`hamming\`, \`lcs\`, \`dice\`/\`sorensen\`, \`sift4\`.
- **Vector metrics:** \`cosine\`, \`euclidean\` (+ \`.squared\`), \`manhattan\`, \`chebyshev\`, \`minkowski\`, \`canberra\` (pass \`Float64Array\` / \`Float32Array\` for zero-copy C99 loops).
- **Hashing & phonetics:** \`hash/crc32\` and \`phonetics/soundex\`.

---

### Complete Verified API Reference by Category

#### 1. String & Sequence Metrics (\`metrics.*\`)
- **Edit distances (lower = closer):**
  - \`levenshtein(a, b)\` & \`levenshtein.limited(max, a, b)\` (returns \`Infinity\` if \`> max\`).
  - \`damerauLevenshtein(a, b)\` & \`damerauLevenshtein.limited(max, a, b)\` (handles adjacent transpositions).
  - \`hamming(a, b)\` (equal-length sequences — throws if lengths differ; also \`.normalizedDistance\`, \`.normalizedSimilarity\`, \`.bitwise(intA, intB)\`).
  - \`sift4(a, b)\` & \`sift4.custom({ maxOffset?, maxDistance?, symmetric? }, a, b)\` — fast O(n) edit-distance approximation.
  - \`bag(a, b)\` (multiset lower bound on edit distance), \`guth(a, b)\`.
- **Similarity & alignment (higher = closer, mostly \`[0, 1]\`):**
  - \`jaro(a, b)\` (\`.similarity\`, \`.distance\`) & \`jaroWinkler(a, b)\` (\`.custom(opts, a, b)\`, \`.similarity\`, \`.distance\`) — gold standard for short names/identifiers.
  - \`lcs.similarity(a, b)\` / \`lcs.distance(a, b)\` (**object**, not directly callable!).
  - \`ratcliffObershelp.similarity(a, b)\` / \`ratcliffObershelp.distance(a, b)\` (**object**, not directly callable!).
  - \`smithWaterman(a, b)\` & \`smithWaterman.score({ gap?, similarity? }, a, b)\` — local sequence alignment.
  - \`mongeElkan(simFn, sourceTokens, targetTokens)\` & \`.symmetric(simFn, src, tgt)\` — hybrid token-set + inner similarity (e.g. \`mongeElkan(jaroWinkler, aTokens, bTokens)\`).
  - \`prefix.{similarity,distance}\`, \`suffix.{similarity,distance}\`, \`length.{similarity,distance}\`, \`identity.{similarity,distance}\`, \`lig.{lig2,lig3}\`, \`mlipns(a, b)\` (\`.lipns\`, \`.custom\`), \`eudex.{distance,isSimilar}\`, \`mra(a, b)\` → \`{ codex, minimum, similarity, matching } | null\`.
- **Set & n-gram metrics:**
  - \`dice(x, y)\` / \`sorensen(x, y)\` (\`.index\`, \`.coefficient\`, \`.similarity\`, \`.distance\`) — Sørensen–Dice bigram/set coefficient.
  - \`jaccard(a, b)\` (\`.index\`, \`.similarity\`, \`.distance\`), \`overlap(a, b)\`.
  - \`tversky({ alpha = 1, beta = 1, symmetric = false }, x, y)\` — asymmetric/symmetric generalization of Jaccard & Dice.
  - \`metrics.minhash.similarity(sigA, sigB)\` / \`.distance(sigA, sigB)\` (for MinHash signatures).

#### 2. Vector Metrics (\`metrics.*\`) & Helpers (\`helpers.*\`)
- **Vector metrics** (expect equal-length arrays or TypedArrays; throw on dimension mismatch):
  - \`cosine(a, b)\` (\`.similarity\`, \`.distance\`), \`euclidean(a, b)\` & \`.squared(a, b)\`, \`manhattan(a, b)\`, \`chebyshev(a, b)\`, \`minkowski(p, a, b)\` (\`p >= 1\`), \`canberra(a, b)\`.
- **\`helpers.vectors\`:** \`vec(n, fill)\`, \`add(a, b)\`, \`scale(v, s)\`, \`mean(vectors)\`, \`dot(a, b)\`.
- **\`helpers\`:** \`frequencies(seq)\` (\`.absolute\`, \`.relative\`, \`.updateFrequencies\`), \`findall(pattern, str)\`, \`seq(target)\`, \`squeeze(target)\`, \`translation(first, second)\`.

#### 3. Phonetics (\`phonetics.*\`)
- **English / General:** \`soundex(word)\` (\`.refined\`), \`metaphone(word)\`, \`doubleMetaphone(word)\` → \`[primary, secondary]\`, \`nysiis(word)\` (\`.original\`, \`.refined\`), \`caverphone(word)\` (\`.original\`, \`.revisited\`), \`mra(name)\`, \`eudex(word)\` (64-bit \`Long\`; compare via \`metrics.eudex\`), \`daitchMokotoff(name)\` → \`string[]\`, \`fuzzySoundex\`, \`phonex\`, \`lein\`, \`alphaSis\`, \`onca\`, \`rogerRoot\`, \`soundD\`, \`statcan\`.
- **French & German:** \`phonetics.french.{fonem, phonetic, phonex, sonnex, soundex, soundex2}\`, \`phonetics.german.{cologne, phonem}\` (also \`phonetics.cologne\`).

#### 4. Stemmers (\`stemmers.*\`) & Inflectors (\`inflectors.*\`)
- **English:** \`porter(word)\`, \`lancaster(word)\`, \`lovins(word)\`, \`sStemmer(word)\`, \`ueaLite(word)\` (\`.withRule\`).
- **Multilingual:** \`stemmers.french.{porter, carry, eda, unine}\` (\`unine.minimal\`, \`unine.complex\`), \`stemmers.german.caumanns\`, \`stemmers.spanish.unine\`, \`stemmers.latin.schinke\`, \`inflectors.spanish.singularize(noun)\`.

#### 5. Tokenizers (\`tokenizers.*\`) & Parsers (\`parsers.*\`)
- **Text:** \`words(text)\` (also \`words.treebank(text)\`, \`words.naive(text)\`, \`words.gersam(lang, text)\`), \`sentences(text)\` (\`.createTokenizer({ exceptions })\`, \`sentences.punkt.{PunktTrainer, PunktSentenceTokenizer}\`), \`lines(text)\`, \`paragraphs(text)\`, \`tokenizers.tweets.casual(tweet)\`.
- **N-grams & syllables:** \`ngrams(n, seq)\` (\`.bigrams\`, \`.trigrams\`, \`.quadrigrams\`), \`skipgrams(k, n, seq)\`, \`tokenizers.hyphenation.liang(word)\`, \`tokenizers.syllables.sonoripy(word)\`, \`tokenizers.syllables.legalipy(tokens)\` (\`LegalipyTokenizer\`), \`tokenizers.fingerprint(str)\` (\`.createTokenizer\`, \`.ngramsFingerprint\`, \`nameFingerprint\`).
- **Corpora:** \`parsers.brown(text)\`, \`parsers.conll(text)\`.

#### 6. Keyers, RAKE, Hashing & Regexp
- **\`keyers\`:** \`fingerprint(str)\` (OpenRefine key; \`.createKeyer\`, \`.ngramsFingerprint(n, str)\`, \`.nameFingerprint(name)\`), \`skeleton(str)\`, \`omission(str)\`, \`normalize(str)\` (\`.createNormalizer({ keepAccents?, keepCase? })\`), \`htmlText(html)\`, \`nameSig(name)\`, \`namePowerSet(name)\`.
- **\`keywordExtraction.rake\` (or top-level \`rake\`):** \`const extract = rake({ stopwords: [...] }); extract(wordTokenizedSentences)\` — \`stopwords\` array is **required**; input is \`string[][]\` (word-tokenized sentences keeping punctuation); returns \`string[][]\` of top-ranked keyword phrases.
- **\`hash\`:** \`crc32(str)\` → 32-bit int; \`minhash({ hashes = 128, rng? })\` → signature fn \`sig(strOrTokens) -> Float64Array\`, plus \`minhash.binning({ minhash: sigFn, rows }, items)\` for LSH banding (\`hashes % rows === 0\`).
- **\`regexp\`:** \`escapeRegexp(str)\`, \`createFuzzyPattern(query)\`, \`regexp.classes.{SINGLE_QUOTES, DOUBLE_QUOTES, HYPHENS, COMMAS}\`.

#### 7. Record-Linkage & Similarity Clustering (\`clustering.*\`)
- Most clusterers take \`(params, items)\` and return \`T[][]\` (clusters with size \`>= minClusterSize\`, default \`2\`):
  - \`keyCollision({ key | keys, merge?: false, minClusterSize?: 2 }, items)\` — O(n) OpenRefine-style grouping (e.g. \`{ key: fingerprint }\`).
  - \`blocking({ block | blocks, similarity | distance, radius?, minClusterSize? }, items)\` — compares pairs sharing a block token.
  - \`sortedNeighborhood({ comparator | comparators, window, similarity | distance, radius?, minClusterSize? }, items)\` — O(n(w + log n)) sliding window.
  - \`vpTree({ distance, radius, minClusterSize? }, items)\` — metric-space radius clustering via Vantage Point Tree.
  - \`canopy({ distance, loose, tight, minClusterSize? }, items)\` — two-threshold canopy clustering.
  - \`leader({ distance, threshold, minClusterSize? }, items)\` — single-pass leader clustering.
  - \`naive({ similarity | distance, radius?, minClusterSize? }, items)\` — exact O(n²) baseline.
  - \`nnDescent({ similarity, k, rho = 0.5, delta = 0.001, maxIterations?, rng? }, items)\` — approximate k-NN graph (\`k > 0\` required; returns \`Map<T, Array<{ item, similarity, processed }>>\`, NOT \`T[][]\`!).

---

### Practical Recipes
\`\`\`js
// 1. Deduplicate messy entity names (OpenRefine key-collision + Jaro-Winkler VP-Tree)
import { clustering, keyers, jaroWinkler } from "talisman";
const exactGroups = clustering.keyCollision({ key: keyers.fingerprint }, companyNames);
const fuzzyGroups = clustering.vpTree({ distance: jaroWinkler.distance, radius: 0.12 }, uniqueNames);

// 2. Fast near-duplicate document detection with MinHash + LSH banding
import { hash, metrics, tokenizers } from "talisman";
const sig = hash.minhash({ hashes: 64 });
// minhash expects a string or string[] tokens (join n-gram tuples into strings):
const shingles = docs.map(d => tokenizers.ngrams(3, tokenizers.words(d.toLowerCase())).map(g => g.join(" ")));
const bands = hash.minhash.binning({ minhash: sig, rows: 4 }, shingles); // 16 LSH bands
const estJaccard = metrics.minhash.similarity(sig(shingles[0]), sig(shingles[1]));

// 3. Phonetic + stemmed search key pipeline
import { doubleMetaphone, porter, words } from "talisman";
const indexTerms = text => words(text.toLowerCase()).map(w => ({ stem: porter(w), phon: doubleMetaphone(w)[0] }));
\`\`\`

### Companion Algorithmic Suite Skills
- \`mnemonist\` — pair \`talisman\` distances with \`BKTree\`, \`VPTree\`, \`SymSpell\`, \`InvertedIndex\`, or \`FuzzyMap\` for fast query-time search.
- \`graphology\` — build semantic/entity similarity networks from \`cosine\` or \`jaroWinkler\` edges and cluster with \`communitiesLouvain\`.
- \`obliterator\` — lazy \`combinations(items, 2)\` pairwise scoring without quadratic array allocation.
- \`pandemonium\` — pass seeded \`rng\` to \`hash.minhash\` and \`clustering.nnDescent\`.
`,
};
