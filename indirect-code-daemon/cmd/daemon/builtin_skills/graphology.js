export default {
  name: "graphology",
  displayName: "Graphology Graphs",
  icon: "iconoven:share-nodes",
  base: false,
  usable: "yolo",
  provides: ["graphology"],
  description:
    "Activate when writing JavaScript in run_code or interactive Generative UI widgets involving graphs or networks: directed/undirected/multi-graphs, shortest paths (Dijkstra, unweighted BFS, all simple paths), centrality (PageRank, Brandes betweenness, closeness, HITS, eigenvector, degree), Louvain community detection, connected & strongly-connected components, force-directed/ForceAtlas2/Noverlap/circular/circlepack layouts, graph generators, graph operators/subgraphs, or GEXF/GraphML/SVG serialization. Skip for simple tree traversal or basic widgets.",
  permissions: {},
  body: `## Graphology — Built-In Graph Structures, Layouts & Network Algorithms

Indirect Code ships **\`graphology\` + \`graphology-library\`** offline in **both** JavaScript runtimes (zero \`npm install\`, zero network access):
1. **Generative UI widgets (\`widget_set\` — Talk & Agentic):** vendored synchronous browser ESM bundle served offline via the widget import map (both \`"graphology"\` and \`"graphology-library"\` resolve to the unified bundle).
2. **\`run_code\` / \`--js\` (Agentic QuickJS with native C99 acceleration):** \`"graphology"\` (Graph classes) + \`"graphology-library"\` (all 19 library namespaces) + modular \`graphology-*\` subpath imports, CommonJS \`require\`, a frozen lazy global for read-only PTC mode, and native C99 kernels for heavy layouts and centralities.

### Importing & Usage Modes

- **Generative UI widgets (\`widget_set\`):**
  Always import from the root \`"graphology"\` (or \`"graphology-library"\`) specifier (**never** subpath specifiers like \`"graphology-metrics/centrality/pagerank"\` in widgets — widgets use the unified offline ESM bundle; globals \`Graph\` and \`graphology.*\` also work):
  \`\`\`tsx
  import Graph, {
    DirectedGraph, UndirectedGraph, MultiGraph, MultiDirectedGraph, MultiUndirectedGraph,
    layout, layoutForce, layoutForceAtlas2, layoutNoverlap,
    metrics, communitiesLouvain, components, shortestPath, simplePath,
    traversal, operators, generators, assertions, utils, indices, canvas, gexf, graphml, svg,
  } from "graphology";
  \`\`\`
  - **CRITICAL BROWSER/CSP RULE:** NEVER use Web Worker layouts (\`FA2Layout\`, \`ForceLayout\`, \`NoverlapLayout\`) — \`Worker\` is blocked by widget CSP. Always run synchronous layouts (\`layoutForceAtlas2(graph, { iterations })\`, \`layoutForce(graph, { maxIterations })\`, \`layoutNoverlap(graph, { maxIterations })\`) directly or stepped a few iterations per \`requestAnimationFrame\`!
  - Always initialize numeric \`x\` and \`y\` node attributes (e.g. \`layout.circular.assign(g)\` or \`layout.random.assign(g)\`) BEFORE running \`layoutForceAtlas2\`, \`layoutForce\`, or \`layoutNoverlap\`.

- **Full \`run_code\` / \`--js\` (Agentic ESM — preferred):**
  \`\`\`js
  // Core Graph classes from "graphology"; library namespaces from "graphology-library":
  import Graph, { DirectedGraph, UndirectedGraph, MultiGraph } from "graphology";
  import {
    layoutForceAtlas2, metrics, communitiesLouvain, shortestPath, components, indices,
  } from "graphology-library";

  // Direct modular subpackage / subpath imports:
  import pagerank from "graphology-metrics/centrality/pagerank";
  import betweenness from "graphology-metrics/centrality/betweenness";
  import dijkstra from "graphology-shortest-path/dijkstra";
  import { bidirectional } from "graphology-shortest-path/unweighted";
  import louvain from "graphology-communities-louvain";
  import forceAtlas2 from "graphology-layout-forceatlas2";
  import forceLayout from "graphology-layout-force";
  import noverlap from "graphology-layout-noverlap";
  import { connectedComponents, stronglyConnectedComponents } from "graphology-components";
  import { bfsFromNode, dfsFromNode } from "graphology-traversal";
  \`\`\`
- **CommonJS (\`run_code\` \`require\`):** \`const Graph = require("graphology");\` or \`const pagerank = require("graphology-metrics/centrality/pagerank");\`.
- **Read-only PTC mode (\`run_code\` with \`readonly: true\` + \`tools.*\`):**
  \`import\`/\`require\` are disabled in PTC, so access the frozen lazy global directly:
  \`\`\`js
  const { DirectedGraph, metrics, components } = graphology;
  const g = new DirectedGraph();
  \`\`\`

### Native C99 Fast Paths (In \`run_code\` QuickJS)
- **Force layouts:** \`layoutForceAtlas2\` (including Barnes-Hut), \`layoutForce\`, and \`layoutNoverlap\` execute native C99 position loops directly over contiguous arrays.
- **Centrality:** \`metrics.centrality.pagerank\`, \`metrics.centrality.betweenness\` (Brandes), \`metrics.centrality.closeness\`, and \`metrics.centrality.hits\` run in C99 on CSR adjacency arrays for large graphs.

---

### Complete Verified API Reference by Category

#### 1. Core \`Graph\` & Typed Subclasses
- **Constructors:**
  - \`new Graph({ type?: "mixed" | "directed" | "undirected", multi?: boolean, allowSelfLoops?: boolean })\`
  - Shorthand subclasses: \`DirectedGraph\`, \`UndirectedGraph\`, \`MultiGraph\`, \`MultiDirectedGraph\`, \`MultiUndirectedGraph\`
  - Error classes: \`GraphError\`, \`InvalidArgumentsGraphError\`, \`NotFoundGraphError\`, \`UsageGraphError\`
- **Properties:** \`.order\` (node count), \`.size\` (edge count), \`.directedSize\`, \`.undirectedSize\`, \`.selfLoopCount\`, \`.type\`, \`.multi\`, \`.allowSelfLoops\`.
- **Mutation:**
  - Nodes: \`.addNode(k, attrs?)\`, \`.mergeNode(k, attrs?)\` (idempotent; returns \`[key, wasAdded]\`), \`.updateNode(k, fn)\`, \`.dropNode(k)\`, \`.clear()\`.
  - Edges: \`.addEdge(u, v, attrs?)\`, \`.addDirectedEdge(u, v, attrs?)\`, \`.addUndirectedEdge(u, v, attrs?)\`, \`.addEdgeWithKey(e, u, v, attrs?)\`, \`.mergeEdge(u, v, attrs?)\` (auto-adds missing endpoints; returns \`[key, edgeAdded, srcAdded, tgtAdded]\`), \`.updateEdge(u, v, fn)\`, \`.dropEdge(e | u, v)\`, \`.clearEdges()\`.
- **Attributes:**
  - Node: \`.getNodeAttribute(n, attr)\`, \`.getNodeAttributes(n)\`, \`.setNodeAttribute(n, attr, v)\`, \`.mergeNodeAttributes(n, attrs)\`, \`.updateNodeAttribute(n, attr, fn)\`, \`.removeNodeAttribute(n, attr)\`, \`.hasNodeAttribute(n, attr)\`.
  - Edge: \`.getEdgeAttribute(e, attr)\`, \`.getEdgeAttributes(e)\`, \`.setEdgeAttribute(e, attr, v)\`, \`.mergeEdgeAttributes(e, attrs)\`, \`.updateEdgeAttribute(e, attr, fn)\`, \`.removeEdgeAttribute(e, attr)\`, \`.hasEdgeAttribute(e, attr)\`.
  - Graph: \`.getAttribute(k)\`, \`.getAttributes()\`, \`.setAttribute(k, v)\`, \`.mergeAttributes(attrs)\`.
- **Queries & Iteration:**
  - Membership/topology: \`.hasNode(n)\`, \`.hasEdge(e | u, v)\`, \`.source(e)\`, \`.target(e)\`, \`.opposite(n, e)\`, \`.extremities(e)\`, \`.isDirected(e)\`, \`.isSelfLoop(e)\`, \`.areNeighbors(u, v)\`.
  - Degree & neighbors: \`.degree(n)\`, \`.inDegree(n)\`, \`.outDegree(n)\`, \`.neighbors(n)\`, \`.inNeighbors(n)\`, \`.outNeighbors(n)\`, \`.edges(n?)\`, \`.inEdges(n)\`, \`.outEdges(n)\`.
  - Arrays & lazy iterators: \`.nodes()\`, \`.edges()\`, \`.nodeEntries()\`, \`.edgeEntries()\`, \`.neighborEntries(n)\`, \`.forEachNode((n, attrs) => ...)\`, \`.forEachEdge((e, attrs, src, tgt, srcAttrs, tgtAttrs, undir) => ...)\`, \`.forEachNeighbor(n, (nbr, attrs) => ...)\`, \`.mapNodes\`, \`.filterNodes\`, \`.reduceNodes\`.
- **Serialization & Cloning:** \`.export()\` (plain JSON \`{ options, attributes, nodes, edges }\`), \`.import(data)\`, \`Graph.from(data, opts?)\`, \`.copy()\`, \`.emptyCopy()\`, \`.nullCopy()\`.

#### 2. Layouts (Synchronous — All Support \`fn(g, ...)\` & \`fn.assign(g, ...)\`)
- **\`layout\`** (\`graphology-layout\`):
  - \`layout.circular(g, { scale?, center?, dimensions? })\` / \`.assign\` — deterministic ring layout.
  - \`layout.random(g, { scale?, center?, rng?, dimensions? })\` / \`.assign\` — uniform random coordinates.
  - \`layout.circlepack(g, { hierarchyAttributes?, scale?, center?, rng? })\` / \`.assign\` — nested hierarchy circle packing.
  - \`layout.rotation(g, angle, { degrees?, centeredOnZero? })\` / \`.assign\` — rotates existing layout.
- **\`layoutForceAtlas2\`** (\`graphology-layout-forceatlas2\`):
  - \`layoutForceAtlas2(g, iterations | { iterations, settings?, getEdgeWeight?, outputReducer? })\` / \`.assign(...)\`.
  - \`layoutForceAtlas2.inferSettings(gOrOrder)\` — computes tuned \`ForceAtlas2Settings\` (\`linLogMode\`, \`outboundAttractionDistribution\`, \`adjustSizes\`, \`edgeWeightInfluence\`, \`scalingRatio\`, \`strongGravityMode\`, \`gravity\`, \`slowDown\`, \`barnesHutOptimize\`, \`barnesHutTheta\`).
- **\`layoutForce\`** (\`graphology-layout-force\`):
  - \`layoutForce(g, maxIterations | { maxIterations?, settings?: { attraction, repulsion, gravity, inertia, maxMove }, isNodeFixed?, shouldSkipNode?, shouldSkipEdge?, nodeXAttribute?, nodeYAttribute? })\` / \`.assign(...)\`.
  - Note: \`isNodeFixed\` defaults to node attribute \`"fixed"\` (or pass a predicate \`(node, attrs) => boolean\`) — great for pinned/dragged nodes in widgets!
- **\`layoutNoverlap\`** (\`graphology-layout-noverlap\`):
  - \`layoutNoverlap(g, maxIterations | { maxIterations?, settings?: { gridSize, margin, expansion, ratio, speed }, inputReducer?, outputReducer? })\` / \`.assign(...)\` — anti-collision pass using node \`size\` attribute.

#### 3. Centrality & Graph Metrics (\`metrics.*\`)
- **\`metrics.centrality\`** (all return \`{ [node]: number }\` and support \`.assign(g, opts?)\`; weighted metrics default \`getEdgeWeight: "weight"\` — pass \`getEdgeWeight: null\` to treat edges as unweighted):
  - \`pagerank(g, { alpha = 0.85, maxIterations = 100, tolerance = 1e-6, getEdgeWeight = "weight", nodePagerankAttribute = "pagerank" })\`
  - \`betweenness(g, { normalized = true, getEdgeWeight = "weight", nodeCentralityAttribute = "betweennessCentrality" })\`
  - \`closeness(g, { wassermanFaust = false, nodeCentralityAttribute = "closenessCentrality" })\`
  - \`hits(g, { maxIterations = 100, tolerance = 1e-8, normalize = true, getEdgeWeight = "weight", nodeAuthorityAttribute = "authority", nodeHubAttribute = "hub" })\` → \`{ authorities, hubs }\`
  - \`eigenvector(g, { maxIterations = 100, tolerance = 1e-6, getEdgeWeight = "weight", nodeCentralityAttribute = "eigenvectorCentrality" })\`
  - \`degree(g, opts?)\`, \`inDegree(g, opts?)\`, \`outDegree(g, opts?)\`
- **\`metrics.graph\`:** \`density(g)\` (plus \`directedDensity\`, \`undirectedDensity\`, \`mixedDensity\`, \`multi*Density\`), \`diameter(g)\`, \`modularity(g, { getNodeCommunity?, getEdgeWeight?, resolution? })\`, \`nodeExtent(g, attrOrAttrs)\`, \`edgeExtent(g, attrOrAttrs)\`, \`simpleSize(g)\`, \`weightedSize(g, getEdgeWeight?)\`.
- **\`metrics.node\`:** \`eccentricity(g, node)\`, \`weightedDegree(g, node, getEdgeWeight?)\` (+ \`weightedInDegree\`, \`weightedOutDegree\`, \`weightedInboundDegree\`, \`weightedOutboundDegree\`, \`weightedUndirectedDegree\`, \`weightedDirectedDegree\`).
- **\`metrics.edge\`:** \`disparity(g, { getEdgeWeight?, edgeDisparityAttribute? })\` (\`.assign\`), \`simmelianStrength(g)\` (\`.assign\`).
- **\`metrics.layoutQuality\`:** \`stress(g)\`, \`edgeUniformity(g)\`, \`neighborhoodPreservation(g)\`.

#### 4. Communities & Components
- **\`communitiesLouvain\`** (\`graphology-communities-louvain\`):
  - \`communitiesLouvain(g, { resolution = 1, getEdgeWeight = "weight", fastLocalMoves = true, randomWalk = true, rng? })\` → \`{ [node]: communityId }\`.
  - \`communitiesLouvain.assign(g, opts?)\` writes \`nodeCommunityAttribute\` (default \`"community"\`).
  - \`communitiesLouvain.detailed(g, opts?)\` → \`{ communities, count, modularity, resolution, dendrogram, moves, nodesVisited, deltaComputations }\`.
- **\`components\`** (\`graphology-components\`):
  - \`connectedComponents(g)\` → \`string[][]\`, \`stronglyConnectedComponents(g)\` → \`string[][]\` (directed Tarjan SCCs!), \`countConnectedComponents(g)\`, \`largestConnectedComponent(g)\`, \`largestConnectedComponentSubgraph(g)\`, \`cropToLargestConnectedComponent(g)\`, \`forEachConnectedComponent(g, cb)\`.

#### 5. Shortest Paths, Simple Paths & Traversal
- **\`shortestPath\`** (\`graphology-shortest-path\`):
  - Unweighted (also at \`shortestPath.unweighted.*\`): \`bidirectional(g, src, tgt)\` → \`string[] | null\`, \`singleSource(g, src)\` → \`{ [node]: string[] }\`, \`singleSourceLength(g, src)\` → \`{ [node]: number }\`, \`undirectedSingleSourceLength(g, node)\`, \`brandes(g, src)\`, \`edgePathFromNodePath(g, nodePath)\` → \`string[]\`.
  - Weighted (\`shortestPath.dijkstra.*\`): \`dijkstra.bidirectional(g, src, tgt, getEdgeWeight?)\` → \`string[] | null\`, \`dijkstra.singleSource(g, src, getEdgeWeight?)\`, \`dijkstra.brandes(g, src, getEdgeWeight?)\`.
- **\`simplePath\`** (\`graphology-simple-path\`):
  - \`allSimplePaths(g, src, tgt, { maxDepth? })\` → \`string[][]\`, \`allSimpleEdgePaths(g, src, tgt, opts?)\`, \`allSimpleEdgeGroupPaths(g, src, tgt, opts?)\`.
- **\`traversal\`** (\`graphology-traversal\`):
  - \`bfs(g, cb, opts?)\`, \`bfsFromNode(g, node, cb, opts?)\`, \`dfs(g, cb, opts?)\`, \`dfsFromNode(g, node, cb, opts?)\`.
  - Callback \`(key, attrs, depth) => boolean | void\`: returning \`true\` **prunes that node's outgoing branch** (skips visiting its neighbors; traversal continues on remaining queue/stack). \`opts.mode\`: \`"in" | "out" | "directed" | "undirected" | "inbound" | "outbound"\`.

#### 6. Operators, Generators, Assertions, Utils & I/O
- **\`operators\`:** \`subgraph(g, nodesOrPred)\`, \`reverse(g)\`, \`union(G, H)\`, \`disjointUnion(G, H)\`, \`toDirected(g, mergeEdge?)\`, \`toUndirected(g, mergeEdge?)\`, \`toMixed(g)\`, \`toSimple(g, mergeEdge?)\`, \`toMulti(g)\`.
- **\`generators\`** (all take a Graph constructor as 1st arg, e.g. \`generators.social.karateClub(UndirectedGraph)\`):
  - \`classic\`: \`complete(G, n)\`, \`empty(G, n)\`, \`ladder(G, len)\`, \`path(G, n)\`.
  - \`community\`: \`caveman(G, l, k)\`, \`connectedCaveman(G, l, k)\`.
  - \`random\`: \`clusters(G, { order, size, clusters, clusterDensity?, rng? })\`, \`erdosRenyi(G, { order, probability?, approximateSize?, rng? })\` (\`.sparse\`), \`girvanNewman(G, { zOut, rng? })\`.
  - \`small\`: \`krackhardtKite(G)\`; \`social\`: \`karateClub(G)\`, \`florentineFamilies(G)\`.
- **\`assertions\`:** \`isGraph\`, \`isGraphConstructor\`, \`areSameGraphs\`, \`areSameGraphsDeep\`, \`haveSameNodes\`, \`haveSameNodesDeep\`, \`haveSameEdges\`, \`haveSameEdgesDeep\`.
- **\`utils\`:** \`mergePath(g, nodes)\`, \`mergeCycle(g, nodes)\`, \`mergeClique(g, nodes)\`, \`mergeStar(g, nodes)\`, \`inferType(g)\`, \`inferMulti(g)\`, \`renameGraphKeys(g, nodeMap, edgeMap)\`, \`updateGraphKeys(g, nodeFn, edgeFn)\`.
- **\`indices\`** (\`graphology-indices\`): \`BFSQueue\`, \`DFSStack\`, \`NeighborhoodIndex\`, \`WeightedNeighborhoodIndex\`, \`SortedComponentsIndex\`, \`DirectedLouvainIndex\`, \`UndirectedLouvainIndex\`.
- **Serialization & rendering:** \`gexf.parse(GraphCtor, xmlStr, opts?)\`, \`gexf.write(g, opts?)\`, \`graphml.parse(GraphCtor, xmlStr, opts?)\`, \`canvas.render(g, ctx, settings?)\`, and in Gen-UI \`svg(g, settings?)\` / \`svg.render(g, settings?)\` returning an SVG string.

---

### Practical Recipes
\`\`\`js
// 1. Widget / Analysis (portable across both Gen-UI widgets and run_code;
//    Gen-UI widgets can also import both from "graphology" in one statement):
import { UndirectedGraph } from "graphology";
import { generators, communitiesLouvain, layout, layoutForceAtlas2, layoutNoverlap, metrics } from "graphology-library";
const g = generators.social.karateClub(UndirectedGraph);
communitiesLouvain.assign(g);
metrics.centrality.pagerank.assign(g);
layout.circular.assign(g); // required before force layouts!
layoutForceAtlas2.assign(g, { iterations: 80, settings: layoutForceAtlas2.inferSettings(g) });
layoutNoverlap.assign(g, { maxIterations: 30, settings: { margin: 4 } });

// 2. Codebase dependency audit in run_code: SCC cycles + weighted Dijkstra + PageRank hotspots
import { DirectedGraph } from "graphology";
import { components, metrics, shortestPath } from "graphology-library";
const dep = new DirectedGraph();
for (const [from, to, weight] of imports) dep.mergeEdge(from, to, { weight });
const cycles = components.stronglyConnectedComponents(dep).filter(c => c.length > 1);
const ranks = metrics.centrality.pagerank(dep, { getEdgeWeight: null });
const path = shortestPath.dijkstra.bidirectional(dep, "entry.ts", "db.ts", "weight");
\`\`\`

### Companion Algorithmic Suite Skills
- \`mnemonist\` — \`MinHeap\`, \`StaticDisjointSet\`, \`KDTree\`, \`SparseQueueSet\` for custom graph/spatial algorithms.
- \`talisman\` — text/vector similarity metrics to build semantic similarity graphs.
- \`obliterator\` — lazy combinators over \`.nodeEntries()\` and \`.edgeEntries()\`.
- \`pandemonium\` — seeded PRNGs & pair sampling for randomized graph experiments.
`,
};
