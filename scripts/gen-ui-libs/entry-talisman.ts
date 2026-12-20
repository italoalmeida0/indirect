/* eslint-disable @typescript-eslint/no-require-imports -- talisman ships subpath CommonJS modules without a root barrel or ESM exports map. */

// --- clustering (10 modules) ---
const clusteringAbstract = require("talisman/clustering/abstract");
const clusteringBlocking = require("talisman/clustering/blocking");
const clusteringCanopy = require("talisman/clustering/canopy");
const clusteringHelpers = require("talisman/clustering/helpers");
const clusteringKeyCollision = require("talisman/clustering/key-collision");
const clusteringLeader = require("talisman/clustering/leader");
const clusteringNaive = require("talisman/clustering/naive");
const clusteringNnDescent = require("talisman/clustering/nn-descent");
const clusteringSortedNeighborhood = require("talisman/clustering/sorted-neighborhood");
const clusteringVpTree = require("talisman/clustering/vp-tree");

const clustering = {
  abstract: clusteringAbstract,
  AbstractClustering: clusteringAbstract,
  RecordLinkageClusterer: clusteringAbstract,
  blocking: clusteringBlocking,
  canopy: clusteringCanopy,
  helpers: clusteringHelpers,
  keyCollision: clusteringKeyCollision,
  leader: clusteringLeader,
  naive: clusteringNaive,
  nnDescent: clusteringNnDescent,
  NNDescentClusterer: clusteringNnDescent.NNDescentClusterer,
  sortedNeighborhood: clusteringSortedNeighborhood,
  vpTree: clusteringVpTree,
};

// --- hash (2 modules) ---
const crc32 = require("talisman/hash/crc32");
const minhash = require("talisman/hash/minhash");

const hash = {
  crc32,
  minhash,
};

// --- helpers (3 modules) ---
const helpersCore = require("talisman/helpers/index");
const helpersFrequencies = require("talisman/helpers/frequencies");
const helpersVectors = require("talisman/helpers/vectors");

const helpers = {
  ...helpersCore,
  frequencies: helpersFrequencies,
  vectors: helpersVectors,
};

// --- inflectors (2 modules) ---
const inflectorsSpanishIndex = require("talisman/inflectors/spanish/index");
const inflectorsSpanishNoun = require("talisman/inflectors/spanish/noun");

const inflectors = {
  spanish: {
    ...inflectorsSpanishIndex,
    noun: inflectorsSpanishNoun,
  },
};

// --- keyers (7 modules) ---
const fingerprint = require("talisman/keyers/fingerprint");
const htmlText = require("talisman/keyers/html-text");
const namePowerSet = require("talisman/keyers/name-power-set");
const nameSig = require("talisman/keyers/name-sig");
const normalize = require("talisman/keyers/normalize");
const omission = require("talisman/keyers/omission");
const skeleton = require("talisman/keyers/skeleton");

const keyers = {
  fingerprint,
  htmlText,
  namePowerSet,
  nameSig,
  normalize,
  omission,
  skeleton,
};

// --- keywordExtraction (1 module) ---
const rake = require("talisman/keyword-extraction/rake");

const keywordExtraction = {
  rake,
};

// --- metrics (32 modules) ---
const bag = require("talisman/metrics/bag");
const canberra = require("talisman/metrics/canberra");
const chebyshev = require("talisman/metrics/chebyshev");
const cosine = require("talisman/metrics/cosine");
const damerauLevenshtein = require("talisman/metrics/damerau-levenshtein");
const dice = require("talisman/metrics/dice");
const euclidean = require("talisman/metrics/euclidean");
const metricsEudex = require("talisman/metrics/eudex");
const guth = require("talisman/metrics/guth");
const hamming = require("talisman/metrics/hamming");
const identity = require("talisman/metrics/identity");
const jaccard = require("talisman/metrics/jaccard");
const jaro = require("talisman/metrics/jaro");
const jaroWinkler = require("talisman/metrics/jaro-winkler");
const lcs = require("talisman/metrics/lcs");
const lengthMetric = require("talisman/metrics/length");
const levenshtein = require("talisman/metrics/levenshtein");
const lig = require("talisman/metrics/lig");
const manhattan = require("talisman/metrics/manhattan");
const metricsMinhash = require("talisman/metrics/minhash");
const minkowski = require("talisman/metrics/minkowski");
const mlipns = require("talisman/metrics/mlipns");
const mongeElkan = require("talisman/metrics/monge-elkan");
const metricsMra = require("talisman/metrics/mra");
const overlap = require("talisman/metrics/overlap");
const prefix = require("talisman/metrics/prefix");
const ratcliffObershelp = require("talisman/metrics/ratcliff-obershelp");
const sift4 = require("talisman/metrics/sift4");
const smithWaterman = require("talisman/metrics/smith-waterman");
const sorensen = require("talisman/metrics/sorensen");
const suffix = require("talisman/metrics/suffix");
const tversky = require("talisman/metrics/tversky");

const metrics = {
  bag,
  canberra,
  chebyshev,
  cosine,
  damerauLevenshtein,
  dice,
  euclidean,
  eudex: metricsEudex,
  guth,
  hamming,
  identity,
  jaccard,
  jaro,
  jaroWinkler,
  lcs,
  length: lengthMetric,
  levenshtein,
  lig,
  manhattan,
  minhash: metricsMinhash,
  minkowski,
  mlipns,
  mongeElkan,
  mra: metricsMra,
  overlap,
  prefix,
  ratcliffObershelp,
  sift4,
  smithWaterman,
  sorensen,
  suffix,
  tversky,
};

// --- parsers (2 modules) ---
const parsersBrown = require("talisman/parsers/brown");
const parsersConll = require("talisman/parsers/conll");

const parsers = {
  brown: parsersBrown,
  conll: parsersConll,
};

// --- phonetics (24 modules) ---
const alphaSis = require("talisman/phonetics/alpha-sis");
const caverphone = require("talisman/phonetics/caverphone");
const daitchMokotoff = require("talisman/phonetics/daitch-mokotoff");
const doubleMetaphone = require("talisman/phonetics/double-metaphone");
const phoneticsEudex = require("talisman/phonetics/eudex");
const frenchFonem = require("talisman/phonetics/french/fonem");
const frenchPhonetic = require("talisman/phonetics/french/phonetic");
const frenchPhonex = require("talisman/phonetics/french/phonex");
const frenchSonnex = require("talisman/phonetics/french/sonnex");
const frenchSoundex = require("talisman/phonetics/french/soundex");
const frenchSoundex2 = require("talisman/phonetics/french/soundex2");
const fuzzySoundex = require("talisman/phonetics/fuzzy-soundex");
const cologne = require("talisman/phonetics/german/cologne");
const germanPhonem = require("talisman/phonetics/german/phonem");
const lein = require("talisman/phonetics/lein");
const metaphone = require("talisman/phonetics/metaphone");
const phoneticsMra = require("talisman/phonetics/mra");
const nysiis = require("talisman/phonetics/nysiis");
const onca = require("talisman/phonetics/onca");
const phonex = require("talisman/phonetics/phonex");
const rogerRoot = require("talisman/phonetics/roger-root");
const soundD = require("talisman/phonetics/sound-d");
const soundex = require("talisman/phonetics/soundex");
const statcan = require("talisman/phonetics/statcan");

const phonetics = {
  alphaSis,
  caverphone,
  cologne,
  daitchMokotoff,
  doubleMetaphone,
  eudex: phoneticsEudex,
  french: {
    fonem: frenchFonem,
    phonetic: frenchPhonetic,
    phonex: frenchPhonex,
    sonnex: frenchSonnex,
    soundex: frenchSoundex,
    soundex2: frenchSoundex2,
  },
  fuzzySoundex,
  german: {
    cologne,
    phonem: germanPhonem,
  },
  lein,
  metaphone,
  mra: phoneticsMra,
  nysiis,
  onca,
  phonex,
  rogerRoot,
  soundD,
  soundex,
  statcan,
};

// --- regexp (2 modules) ---
const regexpCore = require("talisman/regexp/index");
const regexpClasses = require("talisman/regexp/classes");

const regexp = {
  ...regexpCore,
  classes: regexpClasses,
};

// --- stemmers (13 modules) ---
const frenchCarry = require("talisman/stemmers/french/carry");
const frenchEda = require("talisman/stemmers/french/eda");
const frenchPorter = require("talisman/stemmers/french/porter");
const frenchUnine = require("talisman/stemmers/french/unine");
const germanCaumanns = require("talisman/stemmers/german/caumanns");
const ispell = require("talisman/stemmers/ispell");
const lancaster = require("talisman/stemmers/lancaster");
const latinSchinke = require("talisman/stemmers/latin/schinke");
const lovins = require("talisman/stemmers/lovins");
const porter = require("talisman/stemmers/porter");
const sStemmer = require("talisman/stemmers/s-stemmer");
const spanishUnine = require("talisman/stemmers/spanish/unine");
const ueaLite = require("talisman/stemmers/uea-lite");

const stemmers = {
  french: {
    carry: frenchCarry,
    eda: frenchEda,
    porter: frenchPorter,
    unine: frenchUnine,
  },
  german: {
    caumanns: germanCaumanns,
  },
  ispell,
  lancaster,
  latin: {
    schinke: latinSchinke,
  },
  lovins,
  porter,
  sStemmer,
  spanish: {
    unine: spanishUnine,
  },
  ueaLite,
};

// --- tokenizers (19 modules) ---
const tokenizerFingerprintRaw = require("talisman/tokenizers/fingerprint/index");
const tokenizerFingerprintName = require("talisman/tokenizers/fingerprint/name");
const tokenizerFingerprint = Object.assign(
  (...args: any[]) => tokenizerFingerprintRaw(...args),
  tokenizerFingerprintRaw,
  { nameFingerprint: tokenizerFingerprintName },
);
const hyphenationLiang = require("talisman/tokenizers/hyphenation/liang");
const linesIndex = require("talisman/tokenizers/lines/index");
const linesNaive = require("talisman/tokenizers/lines/naive");
const lines = Object.assign((...args: any[]) => linesIndex(...args), { naive: linesNaive });
const ngrams = require("talisman/tokenizers/ngrams/index");
const bigrams = ngrams.bigrams;
const trigrams = ngrams.trigrams;
const paragraphsIndex = require("talisman/tokenizers/paragraphs/index");
const paragraphsNaive = require("talisman/tokenizers/paragraphs/naive");
const paragraphs = Object.assign((...args: any[]) => paragraphsIndex(...args), { naive: paragraphsNaive });
const sentencesIndex = require("talisman/tokenizers/sentences/index");
const sentencesNaive = require("talisman/tokenizers/sentences/naive");
const sentencesPunkt = require("talisman/tokenizers/sentences/punkt");
const sentences = Object.assign((...args: any[]) => sentencesIndex(...args), sentencesIndex, {
  naive: sentencesNaive,
  punkt: sentencesPunkt,
});
const skipgrams = require("talisman/tokenizers/skipgrams/index");
const syllablesLegalipy = require("talisman/tokenizers/syllables/legalipy");
const syllablesSonoripy = require("talisman/tokenizers/syllables/sonoripy");
const tweetsCasual = require("talisman/tokenizers/tweets/casual");
const wordsIndex = require("talisman/tokenizers/words/index");
const wordsNaive = require("talisman/tokenizers/words/naive");
const wordsTreebank = require("talisman/tokenizers/words/treebank");
const wordsGersam = require("talisman/tokenizers/words/gersam");
const words = Object.assign((...args: any[]) => wordsIndex(...args), {
  naive: wordsNaive,
  treebank: wordsTreebank,
  gersam: wordsGersam,
});

const tokenizers = {
  fingerprint: tokenizerFingerprint,
  nameFingerprint: tokenizerFingerprintName,
  hyphenation: {
    liang: hyphenationLiang,
  },
  lines,
  ngrams,
  bigrams,
  trigrams,
  quadrigrams: ngrams.quadrigrams,
  paragraphs,
  sentences,
  skipgrams,
  syllables: {
    legalipy: syllablesLegalipy,
    sonoripy: syllablesSonoripy,
  },
  tweets: {
    casual: tweetsCasual,
  },
  words,
};

const Talisman = {
  // Category namespaces (all 117 talisman modules)
  metrics,
  phonetics,
  stemmers,
  tokenizers,
  clustering,
  keyers,
  keywordExtraction,
  hash,
  inflectors,
  parsers,
  regexp,
  helpers,
  // Top-level convenience exports
  levenshtein,
  damerauLevenshtein,
  jaro,
  jaroWinkler,
  hamming,
  dice,
  jaccard,
  cosine,
  euclidean,
  manhattan,
  chebyshev,
  canberra,
  minkowski,
  overlap,
  sorensen,
  tversky,
  lcs,
  ratcliffObershelp,
  sift4,
  smithWaterman,
  mongeElkan,
  bag,
  soundex,
  metaphone,
  doubleMetaphone,
  nysiis,
  caverphone,
  cologne,
  porter,
  lancaster,
  fingerprint,
  skeleton,
  omission,
  normalize,
  rake,
  crc32,
  minhash,
  ngrams,
  bigrams,
  trigrams,
  skipgrams,
  words,
  sentences,
};

(globalThis as any).talisman = Talisman;

export {
  // Category namespaces
  metrics,
  phonetics,
  stemmers,
  tokenizers,
  clustering,
  keyers,
  keywordExtraction,
  hash,
  inflectors,
  parsers,
  regexp,
  helpers,
  // Top-level convenience exports
  levenshtein,
  damerauLevenshtein,
  jaro,
  jaroWinkler,
  hamming,
  dice,
  jaccard,
  cosine,
  euclidean,
  manhattan,
  chebyshev,
  canberra,
  minkowski,
  overlap,
  sorensen,
  tversky,
  lcs,
  ratcliffObershelp,
  sift4,
  smithWaterman,
  mongeElkan,
  bag,
  soundex,
  metaphone,
  doubleMetaphone,
  nysiis,
  caverphone,
  cologne,
  porter,
  lancaster,
  fingerprint,
  skeleton,
  omission,
  normalize,
  rake,
  crc32,
  minhash,
  ngrams,
  bigrams,
  trigrams,
  skipgrams,
  words,
  sentences,
};

export default Talisman;
