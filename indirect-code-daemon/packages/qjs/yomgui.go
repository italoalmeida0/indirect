package qjs

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"io"
	"strings"
	"sync"
)

//go:embed mnemonist_bundle.js.gz
var mnemonistBundleGZ []byte

//go:embed obliterator_bundle.js.gz
var obliteratorBundleGZ []byte

//go:embed pandemonium_bundle.js.gz
var pandemoniumBundleGZ []byte

//go:embed graphology_bundle.js.gz
var graphologyBundleGZ []byte

//go:embed talisman_bundle.js.gz
var talismanBundleGZ []byte

type yomguiLazyBundle struct {
	gz   []byte
	once sync.Once
	src  string
	err  error
}

func (b *yomguiLazyBundle) source() (string, error) {
	b.once.Do(func() {
		r, err := gzip.NewReader(bytes.NewReader(b.gz))
		if err != nil {
			b.err = err
			return
		}
		defer r.Close()
		raw, err := io.ReadAll(r)
		if err != nil {
			b.err = err
			return
		}
		b.src = string(raw)
	})
	return b.src, b.err
}

var yomguiBundles = map[string]*yomguiLazyBundle{
	"mnemonist":   {gz: mnemonistBundleGZ},
	"obliterator": {gz: obliteratorBundleGZ},
	"pandemonium": {gz: pandemoniumBundleGZ},
	"graphology":  {gz: graphologyBundleGZ},
	"talisman":    {gz: talismanBundleGZ},
}

func yomguiBundleSource(name string) (string, error) {
	b, ok := yomguiBundles[name]
	if !ok {
		return "", fmt.Errorf("ERR_UNKNOWN_BUILTIN_MODULE: unknown built-in bundle %q", name)
	}
	return b.source()
}

type yomguiModuleMeta struct {
	bundle  string
	subpath string
	exports []string
}

var yomguiRootPackages = []string{
	"mnemonist",
	"obliterator",
	"pandemonium",
	"graphology",
	"graphology-library",
	"graphology-assertions",
	"graphology-canvas",
	"graphology-communities-louvain",
	"graphology-components",
	"graphology-generators",
	"graphology-gexf",
	"graphology-graphml",
	"graphology-indices",
	"graphology-layout",
	"graphology-layout-force",
	"graphology-layout-forceatlas2",
	"graphology-layout-noverlap",
	"graphology-metrics",
	"graphology-operators",
	"graphology-shortest-path",
	"graphology-simple-path",
	"graphology-svg",
	"graphology-traversal",
	"graphology-utils",
	"talisman",
}

var yomguiRootPrefixSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(yomguiRootPackages))
	for _, p := range yomguiRootPackages {
		m[p] = struct{}{}
	}
	return m
}()

// yomguiModuleCatalog maps every canonical Yomgui ecosystem module specifier to
// its owning lazy bundle, internal subpath, and exact ESM named exports.
var yomguiModuleCatalog = map[string]yomguiModuleMeta{

	"graphology": {bundle: "graphology", subpath: "graphology", exports: []string{"DirectedGraph", "Graph", "GraphError", "InvalidArgumentsGraphError", "MultiDirectedGraph", "MultiGraph", "MultiUndirectedGraph", "NotFoundGraphError", "UndirectedGraph", "UsageGraphError", "from"}},
	"graphology-assertions": {bundle: "graphology", subpath: "graphology-assertions", exports: []string{"areSameGraphs", "areSameGraphsDeep", "haveSameEdges", "haveSameEdgesDeep", "haveSameNodes", "haveSameNodesDeep", "isGraph", "isGraphConstructor"}},
	"graphology-canvas": {bundle: "graphology", subpath: "graphology-canvas", exports: []string{"render", "renderAsync"}},
	"graphology-canvas/browser": {bundle: "graphology", subpath: "graphology-canvas/browser", exports: []string{"renderToNewCanvas", "renderToNewCanvasAsync"}},
	"graphology-canvas/components/background": {bundle: "graphology", subpath: "graphology-canvas/components/background", exports: []string{}},
	"graphology-canvas/components/edges/line": {bundle: "graphology", subpath: "graphology-canvas/components/edges/line", exports: []string{}},
	"graphology-canvas/components/nodes/circle": {bundle: "graphology", subpath: "graphology-canvas/components/nodes/circle", exports: []string{}},
	"graphology-canvas/defaults": {bundle: "graphology", subpath: "graphology-canvas/defaults", exports: []string{"DEFAULTS", "DEFAULT_EDGE_REDUCER", "DEFAULT_NODE_REDUCER", "refineSettings"}},
	"graphology-canvas/helpers": {bundle: "graphology", subpath: "graphology-canvas/helpers", exports: []string{"reduceNodes"}},
	"graphology-canvas/renderer": {bundle: "graphology", subpath: "graphology-canvas/renderer", exports: []string{"renderAsync", "renderSync"}},
	"graphology-communities-louvain": {bundle: "graphology", subpath: "graphology-communities-louvain", exports: []string{"assign", "defaults", "detailed"}},
	"graphology-communities-louvain/experimental/robust-randomness": {bundle: "graphology", subpath: "graphology-communities-louvain/experimental/robust-randomness", exports: []string{"assign", "defaults", "detailed"}},
	"graphology-components": {bundle: "graphology", subpath: "graphology-components", exports: []string{"connectedComponents", "countConnectedComponents", "cropToLargestConnectedComponent", "forEachConnectedComponent", "forEachConnectedComponentOrder", "forEachConnectedComponentOrderWithEdgeFilter", "largestConnectedComponent", "largestConnectedComponentSubgraph", "stronglyConnectedComponents"}},
	"graphology-generators": {bundle: "graphology", subpath: "graphology-generators", exports: []string{"classic", "community", "random", "small", "social"}},
	"graphology-generators/classic": {bundle: "graphology", subpath: "graphology-generators/classic", exports: []string{"complete", "empty", "ladder", "path"}},
	"graphology-generators/classic/complete": {bundle: "graphology", subpath: "graphology-generators/classic/complete", exports: []string{}},
	"graphology-generators/classic/empty": {bundle: "graphology", subpath: "graphology-generators/classic/empty", exports: []string{}},
	"graphology-generators/classic/ladder": {bundle: "graphology", subpath: "graphology-generators/classic/ladder", exports: []string{}},
	"graphology-generators/classic/path": {bundle: "graphology", subpath: "graphology-generators/classic/path", exports: []string{}},
	"graphology-generators/community": {bundle: "graphology", subpath: "graphology-generators/community", exports: []string{"caveman", "connectedCaveman"}},
	"graphology-generators/community/caveman": {bundle: "graphology", subpath: "graphology-generators/community/caveman", exports: []string{}},
	"graphology-generators/community/connected-caveman": {bundle: "graphology", subpath: "graphology-generators/community/connected-caveman", exports: []string{}},
	"graphology-generators/random": {bundle: "graphology", subpath: "graphology-generators/random", exports: []string{"clusters", "erdosRenyi", "girvanNewman"}},
	"graphology-generators/random/clusters": {bundle: "graphology", subpath: "graphology-generators/random/clusters", exports: []string{}},
	"graphology-generators/random/erdos-renyi": {bundle: "graphology", subpath: "graphology-generators/random/erdos-renyi", exports: []string{"sparse"}},
	"graphology-generators/random/girvan-newman": {bundle: "graphology", subpath: "graphology-generators/random/girvan-newman", exports: []string{}},
	"graphology-generators/small": {bundle: "graphology", subpath: "graphology-generators/small", exports: []string{"krackhardtKite"}},
	"graphology-generators/small/krackhardt-kite": {bundle: "graphology", subpath: "graphology-generators/small/krackhardt-kite", exports: []string{}},
	"graphology-generators/social": {bundle: "graphology", subpath: "graphology-generators/social", exports: []string{"florentineFamilies", "karateClub"}},
	"graphology-generators/social/florentine-families": {bundle: "graphology", subpath: "graphology-generators/social/florentine-families", exports: []string{}},
	"graphology-generators/social/karate-club": {bundle: "graphology", subpath: "graphology-generators/social/karate-club", exports: []string{}},
	"graphology-gexf": {bundle: "graphology", subpath: "graphology-gexf", exports: []string{"parse", "write"}},
	"graphology-gexf/browser": {bundle: "graphology", subpath: "graphology-gexf/browser", exports: []string{"parse", "write"}},
	"graphology-gexf/browser/parser": {bundle: "graphology", subpath: "graphology-gexf/browser/parser", exports: []string{}},
	"graphology-gexf/browser/writer": {bundle: "graphology", subpath: "graphology-gexf/browser/writer", exports: []string{}},
	"graphology-gexf/common/helpers": {bundle: "graphology", subpath: "graphology-gexf/common/helpers", exports: []string{"cast", "sanitizeTagName"}},
	"graphology-gexf/common/parser": {bundle: "graphology", subpath: "graphology-gexf/common/parser", exports: []string{}},
	"graphology-gexf/common/writer": {bundle: "graphology", subpath: "graphology-gexf/common/writer", exports: []string{}},
	"graphology-gexf/node": {bundle: "graphology", subpath: "graphology-gexf/node", exports: []string{"parse", "write"}},
	"graphology-graphml": {bundle: "graphology", subpath: "graphology-graphml", exports: []string{"parse"}},
	"graphology-graphml/browser": {bundle: "graphology", subpath: "graphology-graphml/browser", exports: []string{"parse"}},
	"graphology-graphml/browser/parser": {bundle: "graphology", subpath: "graphology-graphml/browser/parser", exports: []string{}},
	"graphology-graphml/common/defaults": {bundle: "graphology", subpath: "graphology-graphml/common/defaults", exports: []string{"DEFAULT_FORMATTER"}},
	"graphology-graphml/common/parser": {bundle: "graphology", subpath: "graphology-graphml/common/parser", exports: []string{}},
	"graphology-graphml/node": {bundle: "graphology", subpath: "graphology-graphml/node", exports: []string{"parse"}},
	"graphology-indices": {bundle: "graphology", subpath: "graphology-indices", exports: []string{"BFSQueue", "DFSStack", "DirectedLouvainIndex", "NeighborhoodIndex", "SortedComponentsIndex", "UndirectedLouvainIndex", "WeightedNeighborhoodIndex"}},
	"graphology-indices/bfs-queue": {bundle: "graphology", subpath: "graphology-indices/bfs-queue", exports: []string{}},
	"graphology-indices/dfs-stack": {bundle: "graphology", subpath: "graphology-indices/dfs-stack", exports: []string{}},
	"graphology-indices/louvain": {bundle: "graphology", subpath: "graphology-indices/louvain", exports: []string{"DirectedLouvainIndex", "UndirectedLouvainIndex"}},
	"graphology-indices/neighborhood": {bundle: "graphology", subpath: "graphology-indices/neighborhood", exports: []string{"NeighborhoodIndex", "WeightedNeighborhoodIndex"}},
	"graphology-indices/sorted-components": {bundle: "graphology", subpath: "graphology-indices/sorted-components", exports: []string{}},
	"graphology-layout": {bundle: "graphology", subpath: "graphology-layout", exports: []string{"circlepack", "circular", "random", "rotation"}},
	"graphology-layout-force": {bundle: "graphology", subpath: "graphology-layout-force", exports: []string{"assign"}},
	"graphology-layout-force/defaults": {bundle: "graphology", subpath: "graphology-layout-force/defaults", exports: []string{"isNodeFixed", "nodeXAttribute", "nodeYAttribute", "settings", "shouldSkipEdge", "shouldSkipNode"}},
	"graphology-layout-force/helpers": {bundle: "graphology", subpath: "graphology-layout-force/helpers", exports: []string{"assignLayoutChanges", "collectLayoutChanges"}},
	"graphology-layout-force/iterate": {bundle: "graphology", subpath: "graphology-layout-force/iterate", exports: []string{}},
	"graphology-layout-force/worker": {bundle: "graphology", subpath: "graphology-layout-force/worker", exports: []string{}},
	"graphology-layout-forceatlas2": {bundle: "graphology", subpath: "graphology-layout-forceatlas2", exports: []string{"assign", "inferSettings"}},
	"graphology-layout-forceatlas2/defaults": {bundle: "graphology", subpath: "graphology-layout-forceatlas2/defaults", exports: []string{"adjustSizes", "barnesHutOptimize", "barnesHutTheta", "edgeWeightInfluence", "gravity", "linLogMode", "outboundAttractionDistribution", "scalingRatio", "slowDown", "strongGravityMode"}},
	"graphology-layout-forceatlas2/helpers": {bundle: "graphology", subpath: "graphology-layout-forceatlas2/helpers", exports: []string{"assign", "assignLayoutChanges", "collectLayoutChanges", "createWorker", "graphToByteArrays", "readGraphPositions", "validateSettings"}},
	"graphology-layout-forceatlas2/iterate": {bundle: "graphology", subpath: "graphology-layout-forceatlas2/iterate", exports: []string{}},
	"graphology-layout-forceatlas2/webworker": {bundle: "graphology", subpath: "graphology-layout-forceatlas2/webworker", exports: []string{}},
	"graphology-layout-forceatlas2/worker": {bundle: "graphology", subpath: "graphology-layout-forceatlas2/worker", exports: []string{}},
	"graphology-layout-noverlap": {bundle: "graphology", subpath: "graphology-layout-noverlap", exports: []string{"assign"}},
	"graphology-layout-noverlap/defaults": {bundle: "graphology", subpath: "graphology-layout-noverlap/defaults", exports: []string{"expansion", "gridSize", "margin", "ratio", "speed"}},
	"graphology-layout-noverlap/helpers": {bundle: "graphology", subpath: "graphology-layout-noverlap/helpers", exports: []string{"assignLayoutChanges", "collectLayoutChanges", "createWorker", "graphToByteArray", "validateSettings"}},
	"graphology-layout-noverlap/iterate": {bundle: "graphology", subpath: "graphology-layout-noverlap/iterate", exports: []string{}},
	"graphology-layout-noverlap/webworker": {bundle: "graphology", subpath: "graphology-layout-noverlap/webworker", exports: []string{}},
	"graphology-layout-noverlap/worker": {bundle: "graphology", subpath: "graphology-layout-noverlap/worker", exports: []string{}},
	"graphology-layout/circlepack": {bundle: "graphology", subpath: "graphology-layout/circlepack", exports: []string{"assign"}},
	"graphology-layout/circular": {bundle: "graphology", subpath: "graphology-layout/circular", exports: []string{"assign"}},
	"graphology-layout/conversion": {bundle: "graphology", subpath: "graphology-layout/conversion", exports: []string{"createGraphToViewportConversionFunction"}},
	"graphology-layout/matrices": {bundle: "graphology", subpath: "graphology-layout/matrices", exports: []string{"identity", "multiply", "multiplyVec2", "rotate", "scale", "translate"}},
	"graphology-layout/random": {bundle: "graphology", subpath: "graphology-layout/random", exports: []string{"assign"}},
	"graphology-layout/rotation": {bundle: "graphology", subpath: "graphology-layout/rotation", exports: []string{"assign"}},
	"graphology-layout/utils": {bundle: "graphology", subpath: "graphology-layout/utils", exports: []string{"assignLayout", "assignLayoutAsFlatArray", "collectLayout", "collectLayoutAsFlatArray"}},
	"graphology-library": {bundle: "graphology", subpath: "graphology-library", exports: []string{"assertions", "canvas", "communitiesLouvain", "components", "generators", "gexf", "graphml", "indices", "layout", "layoutForce", "layoutForceAtlas2", "layoutNoverlap", "metrics", "operators", "shortestPath", "simplePath", "svg", "traversal", "utils"}},
	"graphology-library/assertions": {bundle: "graphology", subpath: "graphology-library/assertions", exports: []string{"areSameGraphs", "areSameGraphsDeep", "haveSameEdges", "haveSameEdgesDeep", "haveSameNodes", "haveSameNodesDeep", "isGraph", "isGraphConstructor"}},
	"graphology-library/browser": {bundle: "graphology", subpath: "graphology-library/browser", exports: []string{"FA2Layout", "ForceLayout", "NoverlapLayout", "assertions", "canvas", "communitiesLouvain", "components", "generators", "gexf", "graphml", "layout", "layoutForce", "layoutForceAtlas2", "layoutNoverlap", "metrics", "operators", "shortestPath", "simplePath", "traversal", "utils"}},
	"graphology-library/canvas": {bundle: "graphology", subpath: "graphology-library/canvas", exports: []string{"render", "renderAsync"}},
	"graphology-library/communities-louvain": {bundle: "graphology", subpath: "graphology-library/communities-louvain", exports: []string{"assign", "defaults", "detailed"}},
	"graphology-library/components": {bundle: "graphology", subpath: "graphology-library/components", exports: []string{"connectedComponents", "countConnectedComponents", "cropToLargestConnectedComponent", "forEachConnectedComponent", "forEachConnectedComponentOrder", "forEachConnectedComponentOrderWithEdgeFilter", "largestConnectedComponent", "largestConnectedComponentSubgraph", "stronglyConnectedComponents"}},
	"graphology-library/generators": {bundle: "graphology", subpath: "graphology-library/generators", exports: []string{"classic", "community", "random", "small", "social"}},
	"graphology-library/gexf": {bundle: "graphology", subpath: "graphology-library/gexf", exports: []string{"parse", "write"}},
	"graphology-library/graphml": {bundle: "graphology", subpath: "graphology-library/graphml", exports: []string{"parse"}},
	"graphology-library/indices": {bundle: "graphology", subpath: "graphology-library/indices", exports: []string{"BFSQueue", "DFSStack", "DirectedLouvainIndex", "NeighborhoodIndex", "SortedComponentsIndex", "UndirectedLouvainIndex", "WeightedNeighborhoodIndex"}},
	"graphology-library/layout": {bundle: "graphology", subpath: "graphology-library/layout", exports: []string{"circlepack", "circular", "random", "rotation"}},
	"graphology-library/layout-force": {bundle: "graphology", subpath: "graphology-library/layout-force", exports: []string{"assign"}},
	"graphology-library/layout-forceatlas2": {bundle: "graphology", subpath: "graphology-library/layout-forceatlas2", exports: []string{"assign", "inferSettings"}},
	"graphology-library/layout-noverlap": {bundle: "graphology", subpath: "graphology-library/layout-noverlap", exports: []string{"assign"}},
	"graphology-library/metrics": {bundle: "graphology", subpath: "graphology-library/metrics", exports: []string{"centrality", "edge", "graph", "layoutQuality", "node"}},
	"graphology-library/operators": {bundle: "graphology", subpath: "graphology-library/operators", exports: []string{"disjointUnion", "reverse", "subgraph", "toDirected", "toMixed", "toMulti", "toSimple", "toUndirected", "union"}},
	"graphology-library/shortest-path": {bundle: "graphology", subpath: "graphology-library/shortest-path", exports: []string{"bidirectional", "brandes", "dijkstra", "edgePathFromNodePath", "singleSource", "singleSourceLength", "undirectedSingleSourceLength", "unweighted"}},
	"graphology-library/simple-path": {bundle: "graphology", subpath: "graphology-library/simple-path", exports: []string{"allSimpleEdgeGroupPaths", "allSimpleEdgePaths", "allSimplePaths"}},
	"graphology-library/svg": {bundle: "graphology", subpath: "graphology-library/svg", exports: []string{"DEFAULTS", "renderer"}},
	"graphology-library/traversal": {bundle: "graphology", subpath: "graphology-library/traversal", exports: []string{"bfs", "bfsFromNode", "dfs", "dfsFromNode"}},
	"graphology-library/utils": {bundle: "graphology", subpath: "graphology-library/utils", exports: []string{"inferMulti", "inferType", "isGraph", "isGraphConstructor", "mergeClique", "mergeCycle", "mergePath", "mergeStar", "renameGraphKeys", "updateGraphKeys"}},
	"graphology-metrics": {bundle: "graphology", subpath: "graphology-metrics", exports: []string{"centrality", "edge", "graph", "layoutQuality", "node"}},
	"graphology-metrics/centrality": {bundle: "graphology", subpath: "graphology-metrics/centrality", exports: []string{"betweenness", "closeness", "degree", "eigenvector", "hits", "inDegree", "outDegree", "pagerank"}},
	"graphology-metrics/centrality/betweenness": {bundle: "graphology", subpath: "graphology-metrics/centrality/betweenness", exports: []string{"assign"}},
	"graphology-metrics/centrality/closeness": {bundle: "graphology", subpath: "graphology-metrics/centrality/closeness", exports: []string{"assign"}},
	"graphology-metrics/centrality/degree": {bundle: "graphology", subpath: "graphology-metrics/centrality/degree", exports: []string{"degreeCentrality", "inDegreeCentrality", "outDegreeCentrality"}},
	"graphology-metrics/centrality/eigenvector": {bundle: "graphology", subpath: "graphology-metrics/centrality/eigenvector", exports: []string{"assign"}},
	"graphology-metrics/centrality/hits": {bundle: "graphology", subpath: "graphology-metrics/centrality/hits", exports: []string{"assign"}},
	"graphology-metrics/centrality/pagerank": {bundle: "graphology", subpath: "graphology-metrics/centrality/pagerank", exports: []string{"assign"}},
	"graphology-metrics/edge": {bundle: "graphology", subpath: "graphology-metrics/edge", exports: []string{"disparity", "simmelianStrength"}},
	"graphology-metrics/edge/disparity": {bundle: "graphology", subpath: "graphology-metrics/edge/disparity", exports: []string{"assign"}},
	"graphology-metrics/edge/simmelian-strength": {bundle: "graphology", subpath: "graphology-metrics/edge/simmelian-strength", exports: []string{"assign"}},
	"graphology-metrics/graph": {bundle: "graphology", subpath: "graphology-metrics/graph", exports: []string{"abstractDensity", "density", "diameter", "directedDensity", "edgeExtent", "mixedDensity", "modularity", "multiDirectedDensity", "multiMixedDensity", "multiUndirectedDensity", "nodeExtent", "simpleSize", "undirectedDensity", "weightedSize"}},
	"graphology-metrics/graph/density": {bundle: "graphology", subpath: "graphology-metrics/graph/density", exports: []string{"abstractDensity", "density", "directedDensity", "mixedDensity", "multiDirectedDensity", "multiMixedDensity", "multiUndirectedDensity", "undirectedDensity"}},
	"graphology-metrics/graph/diameter": {bundle: "graphology", subpath: "graphology-metrics/graph/diameter", exports: []string{}},
	"graphology-metrics/graph/extent": {bundle: "graphology", subpath: "graphology-metrics/graph/extent", exports: []string{"edgeExtent", "nodeExtent"}},
	"graphology-metrics/graph/modularity": {bundle: "graphology", subpath: "graphology-metrics/graph/modularity", exports: []string{"dense", "directedDelta", "sparse", "undirectedDelta"}},
	"graphology-metrics/graph/simple-size": {bundle: "graphology", subpath: "graphology-metrics/graph/simple-size", exports: []string{}},
	"graphology-metrics/graph/weighted-size": {bundle: "graphology", subpath: "graphology-metrics/graph/weighted-size", exports: []string{}},
	"graphology-metrics/layout-quality": {bundle: "graphology", subpath: "graphology-metrics/layout-quality", exports: []string{"edgeUniformity", "neighborhoodPreservation", "stress"}},
	"graphology-metrics/layout-quality/edge-uniformity": {bundle: "graphology", subpath: "graphology-metrics/layout-quality/edge-uniformity", exports: []string{}},
	"graphology-metrics/layout-quality/neighborhood-preservation": {bundle: "graphology", subpath: "graphology-metrics/layout-quality/neighborhood-preservation", exports: []string{}},
	"graphology-metrics/layout-quality/stress": {bundle: "graphology", subpath: "graphology-metrics/layout-quality/stress", exports: []string{}},
	"graphology-metrics/node": {bundle: "graphology", subpath: "graphology-metrics/node", exports: []string{"eccentricity", "weightedDegree", "weightedDirectedDegree", "weightedInDegree", "weightedInboundDegree", "weightedOutDegree", "weightedOutboundDegree", "weightedUndirectedDegree"}},
	"graphology-metrics/node/eccentricity": {bundle: "graphology", subpath: "graphology-metrics/node/eccentricity", exports: []string{}},
	"graphology-metrics/node/weighted-degree": {bundle: "graphology", subpath: "graphology-metrics/node/weighted-degree", exports: []string{"weightedDegree", "weightedDirectedDegree", "weightedInDegree", "weightedInboundDegree", "weightedOutDegree", "weightedOutboundDegree", "weightedUndirectedDegree"}},
	"graphology-operators": {bundle: "graphology", subpath: "graphology-operators", exports: []string{"disjointUnion", "reverse", "subgraph", "toDirected", "toMixed", "toMulti", "toSimple", "toUndirected", "union"}},
	"graphology-operators/disjoint-union": {bundle: "graphology", subpath: "graphology-operators/disjoint-union", exports: []string{}},
	"graphology-operators/reverse": {bundle: "graphology", subpath: "graphology-operators/reverse", exports: []string{}},
	"graphology-operators/subgraph": {bundle: "graphology", subpath: "graphology-operators/subgraph", exports: []string{}},
	"graphology-operators/to-directed": {bundle: "graphology", subpath: "graphology-operators/to-directed", exports: []string{}},
	"graphology-operators/to-mixed": {bundle: "graphology", subpath: "graphology-operators/to-mixed", exports: []string{}},
	"graphology-operators/to-multi": {bundle: "graphology", subpath: "graphology-operators/to-multi", exports: []string{}},
	"graphology-operators/to-simple": {bundle: "graphology", subpath: "graphology-operators/to-simple", exports: []string{}},
	"graphology-operators/to-undirected": {bundle: "graphology", subpath: "graphology-operators/to-undirected", exports: []string{}},
	"graphology-operators/union": {bundle: "graphology", subpath: "graphology-operators/union", exports: []string{}},
	"graphology-shortest-path": {bundle: "graphology", subpath: "graphology-shortest-path", exports: []string{"bidirectional", "brandes", "dijkstra", "edgePathFromNodePath", "singleSource", "singleSourceLength", "undirectedSingleSourceLength", "unweighted"}},
	"graphology-shortest-path/dijkstra": {bundle: "graphology", subpath: "graphology-shortest-path/dijkstra", exports: []string{"bidirectional", "brandes", "singleSource"}},
	"graphology-shortest-path/indexed-brandes": {bundle: "graphology", subpath: "graphology-shortest-path/indexed-brandes", exports: []string{"createDijkstraIndexedBrandes", "createUnweightedIndexedBrandes"}},
	"graphology-shortest-path/unweighted": {bundle: "graphology", subpath: "graphology-shortest-path/unweighted", exports: []string{"bidirectional", "brandes", "singleSource", "singleSourceLength", "undirectedSingleSourceLength"}},
	"graphology-shortest-path/utils": {bundle: "graphology", subpath: "graphology-shortest-path/utils", exports: []string{"edgePathFromNodePath"}},
	"graphology-simple-path": {bundle: "graphology", subpath: "graphology-simple-path", exports: []string{"allSimpleEdgeGroupPaths", "allSimpleEdgePaths", "allSimplePaths"}},
	"graphology-svg": {bundle: "graphology", subpath: "graphology-svg", exports: []string{"DEFAULTS", "renderer"}},
	"graphology-svg/components/edges/line": {bundle: "graphology", subpath: "graphology-svg/components/edges/line", exports: []string{}},
	"graphology-svg/components/nodeLabels/default": {bundle: "graphology", subpath: "graphology-svg/components/nodeLabels/default", exports: []string{}},
	"graphology-svg/components/nodes/circle": {bundle: "graphology", subpath: "graphology-svg/components/nodes/circle", exports: []string{}},
	"graphology-svg/defaults": {bundle: "graphology", subpath: "graphology-svg/defaults", exports: []string{"DEFAULTS", "DEFAULT_EDGE_REDUCER", "DEFAULT_NODE_REDUCER"}},
	"graphology-svg/helpers": {bundle: "graphology", subpath: "graphology-svg/helpers", exports: []string{"escape", "reduceNodes"}},
	"graphology-svg/renderer": {bundle: "graphology", subpath: "graphology-svg/renderer", exports: []string{}},
	"graphology-traversal": {bundle: "graphology", subpath: "graphology-traversal", exports: []string{"bfs", "bfsFromNode", "dfs", "dfsFromNode"}},
	"graphology-traversal/bfs": {bundle: "graphology", subpath: "graphology-traversal/bfs", exports: []string{"bfs", "bfsFromNode"}},
	"graphology-traversal/dfs": {bundle: "graphology", subpath: "graphology-traversal/dfs", exports: []string{"dfs", "dfsFromNode"}},
	"graphology-traversal/utils": {bundle: "graphology", subpath: "graphology-traversal/utils", exports: []string{"TraversalRecord", "capitalize"}},
	"graphology-utils": {bundle: "graphology", subpath: "graphology-utils", exports: []string{"inferMulti", "inferType", "isGraph", "isGraphConstructor", "mergeClique", "mergeCycle", "mergePath", "mergeStar", "renameGraphKeys", "updateGraphKeys"}},
	"graphology-utils/add-edge": {bundle: "graphology", subpath: "graphology-utils/add-edge", exports: []string{"addEdge", "copyEdge", "mergeEdge", "updateEdge"}},
	"graphology-utils/add-node": {bundle: "graphology", subpath: "graphology-utils/add-node", exports: []string{"copyNode"}},
	"graphology-utils/defaults": {bundle: "graphology", subpath: "graphology-utils/defaults", exports: []string{}},
	"graphology-utils/getters": {bundle: "graphology", subpath: "graphology-utils/getters", exports: []string{"createEdgeValueGetter", "createEdgeWeightGetter", "createNodeValueGetter"}},
	"graphology-utils/infer-multi": {bundle: "graphology", subpath: "graphology-utils/infer-multi", exports: []string{}},
	"graphology-utils/infer-type": {bundle: "graphology", subpath: "graphology-utils/infer-type", exports: []string{}},
	"graphology-utils/is-graph": {bundle: "graphology", subpath: "graphology-utils/is-graph", exports: []string{}},
	"graphology-utils/is-graph-constructor": {bundle: "graphology", subpath: "graphology-utils/is-graph-constructor", exports: []string{}},
	"graphology-utils/merge-clique": {bundle: "graphology", subpath: "graphology-utils/merge-clique", exports: []string{}},
	"graphology-utils/merge-cycle": {bundle: "graphology", subpath: "graphology-utils/merge-cycle", exports: []string{}},
	"graphology-utils/merge-path": {bundle: "graphology", subpath: "graphology-utils/merge-path", exports: []string{}},
	"graphology-utils/merge-star": {bundle: "graphology", subpath: "graphology-utils/merge-star", exports: []string{}},
	"graphology-utils/rename-graph-keys": {bundle: "graphology", subpath: "graphology-utils/rename-graph-keys", exports: []string{}},
	"graphology-utils/update-graph-keys": {bundle: "graphology", subpath: "graphology-utils/update-graph-keys", exports: []string{}},
	"mnemonist": {bundle: "mnemonist", subpath: "", exports: []string{"BKTree", "BiMap", "BitSet", "BitVector", "BloomFilter", "CircularBuffer", "CritBitTreeMap", "DefaultMap", "DefaultWeakMap", "FibonacciHeap", "FixedCritBitTreeMap", "FixedDeque", "FixedReverseHeap", "FixedStack", "Float32Vector", "Float64Vector", "FuzzyMap", "FuzzyMultiMap", "GeneralizedSuffixArray", "HashedArrayTree", "Heap", "Int16Vector", "Int32Vector", "Int8Vector", "InvertedIndex", "KDTree", "LRUCache", "LRUCacheWithDelete", "LRUMap", "LRUMapWithDelete", "LinkedList", "MaxFibonacciHeap", "MaxHeap", "MinFibonacciHeap", "MinHeap", "MultiArray", "MultiMap", "MultiSet", "PassjoinIndex", "PointerVector", "Queue", "SemiDynamicTrie", "SparseMap", "SparseQueueSet", "SparseSet", "Stack", "StaticDisjointSet", "StaticIntervalTree", "SuffixArray", "SymSpell", "Trie", "TrieMap", "Uint16Vector", "Uint32Vector", "Uint8ClampedVector", "Uint8Vector", "VPTree", "Vector", "damerauLevenshtein", "levenshtein", "set"}},
	"mnemonist/bi-map": {bundle: "mnemonist", subpath: "bi-map", exports: []string{"from"}},
	"mnemonist/bit-set": {bundle: "mnemonist", subpath: "bit-set", exports: []string{}},
	"mnemonist/bit-vector": {bundle: "mnemonist", subpath: "bit-vector", exports: []string{}},
	"mnemonist/bk-tree": {bundle: "mnemonist", subpath: "bk-tree", exports: []string{"from"}},
	"mnemonist/bloom-filter": {bundle: "mnemonist", subpath: "bloom-filter", exports: []string{"from"}},
	"mnemonist/circular-buffer": {bundle: "mnemonist", subpath: "circular-buffer", exports: []string{"from"}},
	"mnemonist/critbit-tree-map": {bundle: "mnemonist", subpath: "critbit-tree-map", exports: []string{}},
	"mnemonist/default-map": {bundle: "mnemonist", subpath: "default-map", exports: []string{"autoIncrement"}},
	"mnemonist/default-weak-map": {bundle: "mnemonist", subpath: "default-weak-map", exports: []string{}},
	"mnemonist/fibonacci-heap": {bundle: "mnemonist", subpath: "fibonacci-heap", exports: []string{"MaxFibonacciHeap", "MinFibonacciHeap", "from"}},
	"mnemonist/fixed-critbit-tree-map": {bundle: "mnemonist", subpath: "fixed-critbit-tree-map", exports: []string{}},
	"mnemonist/fixed-deque": {bundle: "mnemonist", subpath: "fixed-deque", exports: []string{"from"}},
	"mnemonist/fixed-reverse-heap": {bundle: "mnemonist", subpath: "fixed-reverse-heap", exports: []string{}},
	"mnemonist/fixed-stack": {bundle: "mnemonist", subpath: "fixed-stack", exports: []string{"from"}},
	"mnemonist/fuzzy-map": {bundle: "mnemonist", subpath: "fuzzy-map", exports: []string{"from"}},
	"mnemonist/fuzzy-multi-map": {bundle: "mnemonist", subpath: "fuzzy-multi-map", exports: []string{"from"}},
	"mnemonist/generalized-suffix-array": {bundle: "mnemonist", subpath: "generalized-suffix-array", exports: []string{}},
	"mnemonist/hashed-array-tree": {bundle: "mnemonist", subpath: "hashed-array-tree", exports: []string{}},
	"mnemonist/heap": {bundle: "mnemonist", subpath: "heap", exports: []string{"MaxHeap", "MinHeap", "consume", "from", "heapify", "nlargest", "nsmallest", "pop", "push", "pushpop", "replace", "siftDown", "siftUp"}},
	"mnemonist/inverted-index": {bundle: "mnemonist", subpath: "inverted-index", exports: []string{"from"}},
	"mnemonist/kd-tree": {bundle: "mnemonist", subpath: "kd-tree", exports: []string{"from", "fromAxes"}},
	"mnemonist/linked-list": {bundle: "mnemonist", subpath: "linked-list", exports: []string{"from"}},
	"mnemonist/lru-cache": {bundle: "mnemonist", subpath: "lru-cache", exports: []string{"from"}},
	"mnemonist/lru-cache-with-delete": {bundle: "mnemonist", subpath: "lru-cache-with-delete", exports: []string{"from"}},
	"mnemonist/lru-map": {bundle: "mnemonist", subpath: "lru-map", exports: []string{"from"}},
	"mnemonist/lru-map-with-delete": {bundle: "mnemonist", subpath: "lru-map-with-delete", exports: []string{"from"}},
	"mnemonist/multi-array": {bundle: "mnemonist", subpath: "multi-array", exports: []string{}},
	"mnemonist/multi-map": {bundle: "mnemonist", subpath: "multi-map", exports: []string{"from"}},
	"mnemonist/multi-set": {bundle: "mnemonist", subpath: "multi-set", exports: []string{"from", "isSubset", "isSuperset"}},
	"mnemonist/passjoin-index": {bundle: "mnemonist", subpath: "passjoin-index", exports: []string{"comparator", "countKeys", "from", "multiMatchAwareInterval", "multiMatchAwareSubstrings", "partition", "segmentPos", "segments"}},
	"mnemonist/queue": {bundle: "mnemonist", subpath: "queue", exports: []string{"from", "of"}},
	"mnemonist/semi-dynamic-trie": {bundle: "mnemonist", subpath: "semi-dynamic-trie", exports: []string{}},
	"mnemonist/set": {bundle: "mnemonist", subpath: "set", exports: []string{"add", "difference", "disjunct", "intersect", "intersection", "intersectionSize", "isSubset", "isSuperset", "jaccard", "overlap", "subtract", "symmetricDifference", "union", "unionSize"}},
	"mnemonist/sort/insertion": {bundle: "mnemonist", subpath: "sort/insertion", exports: []string{"inplaceInsertionSort", "inplaceInsertionSortIndices"}},
	"mnemonist/sort/quick": {bundle: "mnemonist", subpath: "sort/quick", exports: []string{"inplaceQuickSort", "inplaceQuickSortIndices"}},
	"mnemonist/sparse-map": {bundle: "mnemonist", subpath: "sparse-map", exports: []string{}},
	"mnemonist/sparse-queue-set": {bundle: "mnemonist", subpath: "sparse-queue-set", exports: []string{}},
	"mnemonist/sparse-set": {bundle: "mnemonist", subpath: "sparse-set", exports: []string{}},
	"mnemonist/stack": {bundle: "mnemonist", subpath: "stack", exports: []string{"from", "of"}},
	"mnemonist/static-disjoint-set": {bundle: "mnemonist", subpath: "static-disjoint-set", exports: []string{}},
	"mnemonist/static-interval-tree": {bundle: "mnemonist", subpath: "static-interval-tree", exports: []string{"from"}},
	"mnemonist/suffix-array": {bundle: "mnemonist", subpath: "suffix-array", exports: []string{"GeneralizedSuffixArray"}},
	"mnemonist/symspell": {bundle: "mnemonist", subpath: "symspell", exports: []string{"from"}},
	"mnemonist/trie": {bundle: "mnemonist", subpath: "trie", exports: []string{"SENTINEL", "from"}},
	"mnemonist/trie-map": {bundle: "mnemonist", subpath: "trie-map", exports: []string{"SENTINEL", "from"}},
	"mnemonist/utils/binary-search": {bundle: "mnemonist", subpath: "utils/binary-search", exports: []string{"lowerBound", "lowerBoundIndices", "lowerBoundWithComparator", "search", "searchWithComparator", "upperBound", "upperBoundWithComparator"}},
	"mnemonist/utils/bitwise": {bundle: "mnemonist", subpath: "utils/bitwise", exports: []string{"criticalBit32Mask", "criticalBit8", "criticalBit8Mask", "msb32", "msb8", "popcount", "table8Popcount", "test", "testCriticalBit8"}},
	"mnemonist/utils/comparators": {bundle: "mnemonist", subpath: "utils/comparators", exports: []string{"DEFAULT_COMPARATOR", "DEFAULT_REVERSE_COMPARATOR", "createTupleComparator", "reverseComparator"}},
	"mnemonist/utils/hash-tables": {bundle: "mnemonist", subpath: "utils/hash-tables", exports: []string{"hashes", "linearProbing"}},
	"mnemonist/utils/iterables": {bundle: "mnemonist", subpath: "utils/iterables", exports: []string{"guessLength", "isArrayLike", "toArray", "toArrayWithIndices"}},
	"mnemonist/utils/levenshtein": {bundle: "mnemonist", subpath: "utils/levenshtein", exports: []string{"damerauLevenshtein", "levenshtein"}},
	"mnemonist/utils/merge": {bundle: "mnemonist", subpath: "utils/merge", exports: []string{"intersectionUnique", "intersectionUniqueArrays", "kWayIntersectionUniqueArrays", "merge", "unionUnique"}},
	"mnemonist/utils/murmurhash3": {bundle: "mnemonist", subpath: "utils/murmurhash3", exports: []string{}},
	"mnemonist/utils/typed-arrays": {bundle: "mnemonist", subpath: "utils/typed-arrays", exports: []string{"concat", "getMinimalRepresentation", "getNumberType", "getPointerArray", "getSignedPointerArray", "indices", "isTypedArray"}},
	"mnemonist/vector": {bundle: "mnemonist", subpath: "vector", exports: []string{"Float32Vector", "Float64Vector", "Int16Vector", "Int32Vector", "Int8Vector", "PointerVector", "Uint16Vector", "Uint32Vector", "Uint8ClampedVector", "Uint8Vector", "from"}},
	"mnemonist/vp-tree": {bundle: "mnemonist", subpath: "vp-tree", exports: []string{"from"}},
	"obliterator": {bundle: "obliterator", subpath: "", exports: []string{"Iterator", "chain", "combinations", "consume", "every", "filter", "find", "forEach", "forEachWithNullKeys", "includes", "iter", "map", "match", "permutations", "powerSet", "range", "some", "split", "take", "takeInto"}},
	"obliterator/chain": {bundle: "obliterator", subpath: "chain", exports: []string{}},
	"obliterator/combinations": {bundle: "obliterator", subpath: "combinations", exports: []string{}},
	"obliterator/consume": {bundle: "obliterator", subpath: "consume", exports: []string{}},
	"obliterator/every": {bundle: "obliterator", subpath: "every", exports: []string{}},
	"obliterator/filter": {bundle: "obliterator", subpath: "filter", exports: []string{}},
	"obliterator/find": {bundle: "obliterator", subpath: "find", exports: []string{}},
	"obliterator/foreach": {bundle: "obliterator", subpath: "foreach", exports: []string{}},
	"obliterator/foreach-with-null-keys": {bundle: "obliterator", subpath: "foreach-with-null-keys", exports: []string{}},
	"obliterator/includes": {bundle: "obliterator", subpath: "includes", exports: []string{}},
	"obliterator/iter": {bundle: "obliterator", subpath: "iter", exports: []string{}},
	"obliterator/iterator": {bundle: "obliterator", subpath: "iterator", exports: []string{"empty", "fromSequence", "is", "of"}},
	"obliterator/map": {bundle: "obliterator", subpath: "map", exports: []string{}},
	"obliterator/match": {bundle: "obliterator", subpath: "match", exports: []string{}},
	"obliterator/permutations": {bundle: "obliterator", subpath: "permutations", exports: []string{}},
	"obliterator/power-set": {bundle: "obliterator", subpath: "power-set", exports: []string{}},
	"obliterator/range": {bundle: "obliterator", subpath: "range", exports: []string{}},
	"obliterator/some": {bundle: "obliterator", subpath: "some", exports: []string{}},
	"obliterator/split": {bundle: "obliterator", subpath: "split", exports: []string{}},
	"obliterator/support": {bundle: "obliterator", subpath: "support", exports: []string{"ARRAY_BUFFER_SUPPORT", "SYMBOL_SUPPORT"}},
	"obliterator/take": {bundle: "obliterator", subpath: "take", exports: []string{}},
	"obliterator/take-into": {bundle: "obliterator", subpath: "take-into", exports: []string{}},
	"pandemonium": {bundle: "pandemonium", subpath: "", exports: []string{"FisherYatesPermutation", "ReservoirSampler", "WeightedReservoirSampler", "choice", "createCachedWeightedChoice", "createCachedWeightedRandomIndex", "createChoice", "createDangerouslyMutatingSample", "createFisherYatesSample", "createGeometricReservoirSample", "createNaiveSample", "createRandom", "createRandomBoolean", "createRandomFloat", "createRandomIndex", "createRandomInt", "createRandomOrderedPair", "createRandomPair", "createRandomString", "createRandomUint32", "createReservoirSample", "createSample", "createSampleOrderedPairs", "createSamplePairs", "createSampleWithReplacements", "createShuffle", "createShuffleInPlace", "createWeightedChoice", "createWeightedRandomIndex", "createWeightedReservoirSample", "dangerouslyMutatingSample", "fisherYatesSample", "geometricReservoirSample", "naiveSample", "random", "randomBoolean", "randomFloat", "randomIndex", "randomInt", "randomOrderedPair", "randomPair", "randomString", "randomTypedFloats", "randomTypedInts", "randomUint32", "reservoirSample", "sample", "sampleOrderedPairs", "samplePairs", "sampleWithReplacements", "shuffle", "shuffleInPlace", "weightedChoice", "weightedRandomIndex", "weightedReservoirSample"}},
	"pandemonium/choice": {bundle: "pandemonium", subpath: "choice", exports: []string{"createChoice"}},
	"pandemonium/dangerously-mutating-sample": {bundle: "pandemonium", subpath: "dangerously-mutating-sample", exports: []string{"createDangerouslyMutatingSample"}},
	"pandemonium/fisher-yates-permutation": {bundle: "pandemonium", subpath: "fisher-yates-permutation", exports: []string{"FisherYatesPermutation"}},
	"pandemonium/fisher-yates-sample": {bundle: "pandemonium", subpath: "fisher-yates-sample", exports: []string{"createFisherYatesSample"}},
	"pandemonium/geometric-reservoir-sample": {bundle: "pandemonium", subpath: "geometric-reservoir-sample", exports: []string{"createGeometricReservoirSample"}},
	"pandemonium/naive-sample": {bundle: "pandemonium", subpath: "naive-sample", exports: []string{"createNaiveSample"}},
	"pandemonium/random": {bundle: "pandemonium", subpath: "random", exports: []string{"createRandom"}},
	"pandemonium/random-boolean": {bundle: "pandemonium", subpath: "random-boolean", exports: []string{"createRandomBoolean"}},
	"pandemonium/random-float": {bundle: "pandemonium", subpath: "random-float", exports: []string{"createRandomFloat"}},
	"pandemonium/random-index": {bundle: "pandemonium", subpath: "random-index", exports: []string{"createRandomIndex"}},
	"pandemonium/random-ordered-pair": {bundle: "pandemonium", subpath: "random-ordered-pair", exports: []string{"createRandomOrderedPair"}},
	"pandemonium/random-pair": {bundle: "pandemonium", subpath: "random-pair", exports: []string{"createRandomPair"}},
	"pandemonium/random-string": {bundle: "pandemonium", subpath: "random-string", exports: []string{"createRandomString"}},
	"pandemonium/random-typed-int": {bundle: "pandemonium", subpath: "random-typed-int", exports: []string{"createRandomUint32", "randomUint32"}},
	"pandemonium/reservoir-sample": {bundle: "pandemonium", subpath: "reservoir-sample", exports: []string{"ReservoirSampler", "createReservoirSample"}},
	"pandemonium/sample-ordered-pairs": {bundle: "pandemonium", subpath: "sample-ordered-pairs", exports: []string{"createSampleOrderedPairs"}},
	"pandemonium/sample-pairs": {bundle: "pandemonium", subpath: "sample-pairs", exports: []string{"createSamplePairs"}},
	"pandemonium/sample-with-replacements": {bundle: "pandemonium", subpath: "sample-with-replacements", exports: []string{"createSampleWithReplacements"}},
	"pandemonium/shuffle": {bundle: "pandemonium", subpath: "shuffle", exports: []string{"createShuffle"}},
	"pandemonium/shuffle-in-place": {bundle: "pandemonium", subpath: "shuffle-in-place", exports: []string{"createShuffleInPlace"}},
	"pandemonium/utils": {bundle: "pandemonium", subpath: "utils", exports: []string{"createPairKeyFunction", "indices", "linearIndexToTriuCoords", "linearIndexToTriuCoordsFast", "triuCoordsToLinearIndex", "triuLinearLength"}},
	"pandemonium/weighted-choice": {bundle: "pandemonium", subpath: "weighted-choice", exports: []string{"createCachedWeightedChoice", "createWeightedChoice"}},
	"pandemonium/weighted-random-index": {bundle: "pandemonium", subpath: "weighted-random-index", exports: []string{"createCachedWeightedRandomIndex", "createWeightedRandomIndex"}},
	"pandemonium/weighted-reservoir-sample": {bundle: "pandemonium", subpath: "weighted-reservoir-sample", exports: []string{"WeightedReservoirSampler", "createWeightedReservoirSample"}},
	"talisman": {bundle: "talisman", subpath: "", exports: []string{"bag", "bigrams", "canberra", "caverphone", "chebyshev", "clustering", "cologne", "cosine", "crc32", "damerauLevenshtein", "dice", "doubleMetaphone", "euclidean", "fingerprint", "hamming", "hash", "helpers", "inflectors", "jaccard", "jaro", "jaroWinkler", "keyers", "keywordExtraction", "lancaster", "lcs", "levenshtein", "manhattan", "metaphone", "metrics", "minhash", "minkowski", "mongeElkan", "ngrams", "normalize", "nysiis", "omission", "overlap", "parsers", "phonetics", "porter", "rake", "ratcliffObershelp", "regexp", "sentences", "sift4", "skeleton", "skipgrams", "smithWaterman", "sorensen", "soundex", "stemmers", "tokenizers", "trigrams", "tversky", "words"}},
	"talisman/clustering/abstract": {bundle: "talisman", subpath: "clustering/abstract", exports: []string{}},
	"talisman/clustering/blocking": {bundle: "talisman", subpath: "clustering/blocking", exports: []string{}},
	"talisman/clustering/canopy": {bundle: "talisman", subpath: "clustering/canopy", exports: []string{}},
	"talisman/clustering/helpers": {bundle: "talisman", subpath: "clustering/helpers", exports: []string{"clustersFromArrayGraph", "clustersFromSetGraph", "handleSimilarityPolymorphisms"}},
	"talisman/clustering/key-collision": {bundle: "talisman", subpath: "clustering/key-collision", exports: []string{}},
	"talisman/clustering/leader": {bundle: "talisman", subpath: "clustering/leader", exports: []string{}},
	"talisman/clustering/naive": {bundle: "talisman", subpath: "clustering/naive", exports: []string{}},
	"talisman/clustering/nn-descent": {bundle: "talisman", subpath: "clustering/nn-descent", exports: []string{"NNDescentClusterer"}},
	"talisman/clustering/sorted-neighborhood": {bundle: "talisman", subpath: "clustering/sorted-neighborhood", exports: []string{}},
	"talisman/clustering/vp-tree": {bundle: "talisman", subpath: "clustering/vp-tree", exports: []string{}},
	"talisman/hash/crc32": {bundle: "talisman", subpath: "hash/crc32", exports: []string{}},
	"talisman/hash/minhash": {bundle: "talisman", subpath: "hash/minhash", exports: []string{"binning"}},
	"talisman/helpers": {bundle: "talisman", subpath: "helpers", exports: []string{"findall", "seq", "squeeze", "translation"}},
	"talisman/helpers/frequencies": {bundle: "talisman", subpath: "helpers/frequencies", exports: []string{"absolute", "relative", "updateFrequencies"}},
	"talisman/helpers/vectors": {bundle: "talisman", subpath: "helpers/vectors", exports: []string{"add", "dot", "mean", "scale", "vec"}},
	"talisman/inflectors/spanish": {bundle: "talisman", subpath: "inflectors/spanish", exports: []string{"singularize"}},
	"talisman/inflectors/spanish/noun": {bundle: "talisman", subpath: "inflectors/spanish/noun", exports: []string{"singularize"}},
	"talisman/keyers/fingerprint": {bundle: "talisman", subpath: "keyers/fingerprint", exports: []string{"createKeyer", "nameFingerprint", "ngramsFingerprint"}},
	"talisman/keyers/html-text": {bundle: "talisman", subpath: "keyers/html-text", exports: []string{"createKeyer"}},
	"talisman/keyers/name-power-set": {bundle: "talisman", subpath: "keyers/name-power-set", exports: []string{}},
	"talisman/keyers/name-sig": {bundle: "talisman", subpath: "keyers/name-sig", exports: []string{}},
	"talisman/keyers/normalize": {bundle: "talisman", subpath: "keyers/normalize", exports: []string{"createNormalizer"}},
	"talisman/keyers/omission": {bundle: "talisman", subpath: "keyers/omission", exports: []string{}},
	"talisman/keyers/skeleton": {bundle: "talisman", subpath: "keyers/skeleton", exports: []string{}},
	"talisman/keyword-extraction/rake": {bundle: "talisman", subpath: "keyword-extraction/rake", exports: []string{}},
	"talisman/metrics/bag": {bundle: "talisman", subpath: "metrics/bag", exports: []string{}},
	"talisman/metrics/canberra": {bundle: "talisman", subpath: "metrics/canberra", exports: []string{}},
	"talisman/metrics/chebyshev": {bundle: "talisman", subpath: "metrics/chebyshev", exports: []string{}},
	"talisman/metrics/cosine": {bundle: "talisman", subpath: "metrics/cosine", exports: []string{"distance", "similarity"}},
	"talisman/metrics/damerau-levenshtein": {bundle: "talisman", subpath: "metrics/damerau-levenshtein", exports: []string{"limited"}},
	"talisman/metrics/dice": {bundle: "talisman", subpath: "metrics/dice", exports: []string{"coefficient", "distance", "index", "similarity"}},
	"talisman/metrics/euclidean": {bundle: "talisman", subpath: "metrics/euclidean", exports: []string{"squared"}},
	"talisman/metrics/eudex": {bundle: "talisman", subpath: "metrics/eudex", exports: []string{"distance", "isSimilar"}},
	"talisman/metrics/guth": {bundle: "talisman", subpath: "metrics/guth", exports: []string{}},
	"talisman/metrics/hamming": {bundle: "talisman", subpath: "metrics/hamming", exports: []string{"bitwise", "normalizedDistance", "normalizedSimilarity"}},
	"talisman/metrics/identity": {bundle: "talisman", subpath: "metrics/identity", exports: []string{"distance", "similarity"}},
	"talisman/metrics/jaccard": {bundle: "talisman", subpath: "metrics/jaccard", exports: []string{"distance", "index", "similarity"}},
	"talisman/metrics/jaro": {bundle: "talisman", subpath: "metrics/jaro", exports: []string{"distance", "similarity"}},
	"talisman/metrics/jaro-winkler": {bundle: "talisman", subpath: "metrics/jaro-winkler", exports: []string{"custom", "distance", "similarity"}},
	"talisman/metrics/lcs": {bundle: "talisman", subpath: "metrics/lcs", exports: []string{"distance", "similarity"}},
	"talisman/metrics/length": {bundle: "talisman", subpath: "metrics/length", exports: []string{"distance", "similarity"}},
	"talisman/metrics/levenshtein": {bundle: "talisman", subpath: "metrics/levenshtein", exports: []string{"limited"}},
	"talisman/metrics/lig": {bundle: "talisman", subpath: "metrics/lig", exports: []string{"lig2", "lig3"}},
	"talisman/metrics/manhattan": {bundle: "talisman", subpath: "metrics/manhattan", exports: []string{}},
	"talisman/metrics/minhash": {bundle: "talisman", subpath: "metrics/minhash", exports: []string{"distance", "similarity"}},
	"talisman/metrics/minkowski": {bundle: "talisman", subpath: "metrics/minkowski", exports: []string{}},
	"talisman/metrics/mlipns": {bundle: "talisman", subpath: "metrics/mlipns", exports: []string{"custom", "lipns"}},
	"talisman/metrics/monge-elkan": {bundle: "talisman", subpath: "metrics/monge-elkan", exports: []string{"similarity", "symmetric"}},
	"talisman/metrics/mra": {bundle: "talisman", subpath: "metrics/mra", exports: []string{}},
	"talisman/metrics/overlap": {bundle: "talisman", subpath: "metrics/overlap", exports: []string{}},
	"talisman/metrics/prefix": {bundle: "talisman", subpath: "metrics/prefix", exports: []string{"distance", "similarity"}},
	"talisman/metrics/ratcliff-obershelp": {bundle: "talisman", subpath: "metrics/ratcliff-obershelp", exports: []string{"distance", "similarity"}},
	"talisman/metrics/sift4": {bundle: "talisman", subpath: "metrics/sift4", exports: []string{"custom"}},
	"talisman/metrics/smith-waterman": {bundle: "talisman", subpath: "metrics/smith-waterman", exports: []string{"score"}},
	"talisman/metrics/sorensen": {bundle: "talisman", subpath: "metrics/sorensen", exports: []string{"coefficient", "distance", "index", "similarity"}},
	"talisman/metrics/suffix": {bundle: "talisman", subpath: "metrics/suffix", exports: []string{"distance", "similarity"}},
	"talisman/metrics/tversky": {bundle: "talisman", subpath: "metrics/tversky", exports: []string{}},
	"talisman/parsers/brown": {bundle: "talisman", subpath: "parsers/brown", exports: []string{}},
	"talisman/parsers/conll": {bundle: "talisman", subpath: "parsers/conll", exports: []string{}},
	"talisman/phonetics/alpha-sis": {bundle: "talisman", subpath: "phonetics/alpha-sis", exports: []string{}},
	"talisman/phonetics/caverphone": {bundle: "talisman", subpath: "phonetics/caverphone", exports: []string{"original", "revisited"}},
	"talisman/phonetics/daitch-mokotoff": {bundle: "talisman", subpath: "phonetics/daitch-mokotoff", exports: []string{}},
	"talisman/phonetics/double-metaphone": {bundle: "talisman", subpath: "phonetics/double-metaphone", exports: []string{}},
	"talisman/phonetics/eudex": {bundle: "talisman", subpath: "phonetics/eudex", exports: []string{}},
	"talisman/phonetics/french/fonem": {bundle: "talisman", subpath: "phonetics/french/fonem", exports: []string{}},
	"talisman/phonetics/french/phonetic": {bundle: "talisman", subpath: "phonetics/french/phonetic", exports: []string{}},
	"talisman/phonetics/french/phonex": {bundle: "talisman", subpath: "phonetics/french/phonex", exports: []string{}},
	"talisman/phonetics/french/sonnex": {bundle: "talisman", subpath: "phonetics/french/sonnex", exports: []string{}},
	"talisman/phonetics/french/soundex": {bundle: "talisman", subpath: "phonetics/french/soundex", exports: []string{}},
	"talisman/phonetics/french/soundex2": {bundle: "talisman", subpath: "phonetics/french/soundex2", exports: []string{}},
	"talisman/phonetics/fuzzy-soundex": {bundle: "talisman", subpath: "phonetics/fuzzy-soundex", exports: []string{}},
	"talisman/phonetics/german/cologne": {bundle: "talisman", subpath: "phonetics/german/cologne", exports: []string{}},
	"talisman/phonetics/german/phonem": {bundle: "talisman", subpath: "phonetics/german/phonem", exports: []string{}},
	"talisman/phonetics/lein": {bundle: "talisman", subpath: "phonetics/lein", exports: []string{}},
	"talisman/phonetics/metaphone": {bundle: "talisman", subpath: "phonetics/metaphone", exports: []string{}},
	"talisman/phonetics/mra": {bundle: "talisman", subpath: "phonetics/mra", exports: []string{}},
	"talisman/phonetics/nysiis": {bundle: "talisman", subpath: "phonetics/nysiis", exports: []string{"original", "refined"}},
	"talisman/phonetics/onca": {bundle: "talisman", subpath: "phonetics/onca", exports: []string{}},
	"talisman/phonetics/phonex": {bundle: "talisman", subpath: "phonetics/phonex", exports: []string{}},
	"talisman/phonetics/roger-root": {bundle: "talisman", subpath: "phonetics/roger-root", exports: []string{}},
	"talisman/phonetics/sound-d": {bundle: "talisman", subpath: "phonetics/sound-d", exports: []string{}},
	"talisman/phonetics/soundex": {bundle: "talisman", subpath: "phonetics/soundex", exports: []string{"refined"}},
	"talisman/phonetics/statcan": {bundle: "talisman", subpath: "phonetics/statcan", exports: []string{}},
	"talisman/regexp": {bundle: "talisman", subpath: "regexp", exports: []string{"createFuzzyPattern", "escapeRegexp"}},
	"talisman/regexp/classes": {bundle: "talisman", subpath: "regexp/classes", exports: []string{"COMMAS", "DOUBLE_QUOTES", "HYPHENS", "SINGLE_QUOTES"}},
	"talisman/stemmers/french/carry": {bundle: "talisman", subpath: "stemmers/french/carry", exports: []string{}},
	"talisman/stemmers/french/eda": {bundle: "talisman", subpath: "stemmers/french/eda", exports: []string{}},
	"talisman/stemmers/french/porter": {bundle: "talisman", subpath: "stemmers/french/porter", exports: []string{}},
	"talisman/stemmers/french/unine": {bundle: "talisman", subpath: "stemmers/french/unine", exports: []string{"complex", "minimal"}},
	"talisman/stemmers/german/caumanns": {bundle: "talisman", subpath: "stemmers/german/caumanns", exports: []string{}},
	"talisman/stemmers/ispell": {bundle: "talisman", subpath: "stemmers/ispell", exports: []string{}},
	"talisman/stemmers/lancaster": {bundle: "talisman", subpath: "stemmers/lancaster", exports: []string{}},
	"talisman/stemmers/latin/schinke": {bundle: "talisman", subpath: "stemmers/latin/schinke", exports: []string{}},
	"talisman/stemmers/lovins": {bundle: "talisman", subpath: "stemmers/lovins", exports: []string{}},
	"talisman/stemmers/porter": {bundle: "talisman", subpath: "stemmers/porter", exports: []string{}},
	"talisman/stemmers/s-stemmer": {bundle: "talisman", subpath: "stemmers/s-stemmer", exports: []string{}},
	"talisman/stemmers/spanish/unine": {bundle: "talisman", subpath: "stemmers/spanish/unine", exports: []string{"minimal"}},
	"talisman/stemmers/uea-lite": {bundle: "talisman", subpath: "stemmers/uea-lite", exports: []string{"withRule"}},
	"talisman/tokenizers/fingerprint": {bundle: "talisman", subpath: "tokenizers/fingerprint", exports: []string{"createTokenizer", "ngramsFingerprint"}},
	"talisman/tokenizers/fingerprint/name": {bundle: "talisman", subpath: "tokenizers/fingerprint/name", exports: []string{}},
	"talisman/tokenizers/hyphenation/liang": {bundle: "talisman", subpath: "tokenizers/hyphenation/liang", exports: []string{}},
	"talisman/tokenizers/lines": {bundle: "talisman", subpath: "tokenizers/lines", exports: []string{}},
	"talisman/tokenizers/lines/naive": {bundle: "talisman", subpath: "tokenizers/lines/naive", exports: []string{}},
	"talisman/tokenizers/ngrams": {bundle: "talisman", subpath: "tokenizers/ngrams", exports: []string{"bigrams", "quadrigrams", "trigrams"}},
	"talisman/tokenizers/paragraphs": {bundle: "talisman", subpath: "tokenizers/paragraphs", exports: []string{}},
	"talisman/tokenizers/paragraphs/naive": {bundle: "talisman", subpath: "tokenizers/paragraphs/naive", exports: []string{}},
	"talisman/tokenizers/sentences": {bundle: "talisman", subpath: "tokenizers/sentences", exports: []string{"createTokenizer"}},
	"talisman/tokenizers/sentences/naive": {bundle: "talisman", subpath: "tokenizers/sentences/naive", exports: []string{"createTokenizer"}},
	"talisman/tokenizers/sentences/punkt": {bundle: "talisman", subpath: "tokenizers/sentences/punkt", exports: []string{"PunktBaseClass", "PunktLanguageVariables", "PunktSentenceTokenizer", "PunktToken", "PunktTrainer"}},
	"talisman/tokenizers/skipgrams": {bundle: "talisman", subpath: "tokenizers/skipgrams", exports: []string{}},
	"talisman/tokenizers/syllables/legalipy": {bundle: "talisman", subpath: "tokenizers/syllables/legalipy", exports: []string{"LegalipyTokenizer"}},
	"talisman/tokenizers/syllables/sonoripy": {bundle: "talisman", subpath: "tokenizers/syllables/sonoripy", exports: []string{"createTokenizer", "merge"}},
	"talisman/tokenizers/tweets/casual": {bundle: "talisman", subpath: "tokenizers/tweets/casual", exports: []string{}},
	"talisman/tokenizers/words": {bundle: "talisman", subpath: "tokenizers/words", exports: []string{}},
	"talisman/tokenizers/words/gersam": {bundle: "talisman", subpath: "tokenizers/words/gersam", exports: []string{}},
	"talisman/tokenizers/words/naive": {bundle: "talisman", subpath: "tokenizers/words/naive", exports: []string{}},
	"talisman/tokenizers/words/treebank": {bundle: "talisman", subpath: "tokenizers/words/treebank", exports: []string{}},
}

func isYomguiNamespace(spec string) bool {
	s := strings.TrimPrefix(spec, "indirect:")
	if _, ok := yomguiRootPrefixSet[s]; ok {
		return true
	}
	if idx := strings.IndexByte(s, '/'); idx > 0 {
		_, ok := yomguiRootPrefixSet[s[:idx]]
		return ok
	}
	return false
}

// canonicalYomguiName normalizes any Yomgui ecosystem specifier (supporting
// optional "indirect:" prefix, ".js"/".mjs" suffix, trailing "/index", and
// mnemonist convenience aliases) to its canonical built-in key and metadata.
func canonicalYomguiName(spec string) (string, yomguiModuleMeta, bool) {
	s := strings.TrimPrefix(spec, "indirect:")
	if !isYomguiNamespace(s) {
		return "", yomguiModuleMeta{}, false
	}
	s = strings.TrimSuffix(s, "/")
	if strings.HasSuffix(s, ".js") {
		s = strings.TrimSuffix(s, ".js")
	} else if strings.HasSuffix(s, ".mjs") {
		s = strings.TrimSuffix(s, ".mjs")
	}
	if strings.HasSuffix(s, "/index") {
		s = strings.TrimSuffix(s, "/index")
	}
	switch s {
	case "mnemonist/bimap":
		s = "mnemonist/bi-map"
	case "mnemonist/disjoint-set":
		s = "mnemonist/static-disjoint-set"
	case "mnemonist/interval-tree":
		s = "mnemonist/static-interval-tree"
	}
	meta, ok := yomguiModuleCatalog[s]
	if !ok {
		return "", yomguiModuleMeta{}, false
	}
	return s, meta, true
}

func yomguiESMSource(canon string) (string, error) {
	meta, ok := yomguiModuleCatalog[canon]
	if !ok {
		return "", fmt.Errorf("ERR_UNKNOWN_BUILTIN_MODULE: unknown built-in module %q", canon)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "const __qjs_mod__ = import.meta.__require(%q);\nexport default __qjs_mod__;\n", canon)
	for idx, k := range meta.exports {
		name := strings.TrimSpace(k)
		if name == "" || name == "default" {
			continue
		}
		fmt.Fprintf(&sb, "const __qjs_e%d__ = __qjs_mod__[%q];\nexport { __qjs_e%d__ as %s };\n", idx, name, idx, name)
	}
	return sb.String(), nil
}
