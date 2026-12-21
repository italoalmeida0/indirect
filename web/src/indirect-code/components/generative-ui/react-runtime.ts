/**
 * Generative UI: a compact React 1:1 runtime embedded into `generative_ui`
 * widget documents. The widget format is plain React — function components,
 * hooks, className/style objects, Context, memo/forwardRef, an App root —
 * compiled to `React.createElement` / `jsx` calls by Bun.Transpiler at doc
 * build time (jsx-compile.ts). This runtime provides the same public surface
 * the compiled code touches, over a minimal fiber reconciler.
 *
 * API semantics mirror React 18 (function + class components, hooks, portals,
 * error boundaries, subtree-scoped updates, bottom-up effects, synchronous
 * layout effects, controlled inputs). There is no concurrent scheduling:
 * setState re-renders on a microtask (or synchronously inside flushSync and
 * useLayoutEffect).
 *
 * Globals exposed inside the widget document:
 *   React, ReactDOM, ReactDOMClient
 *   plus bare hook aliases (useState, useEffect, ...) for import-free code.
 *
 * Keep this dependency-free and eval-free: the widget CSP has no
 * 'unsafe-eval' and no network. Top-level `return`-able plain script body.
 */

export const REACT_RUNTIME_JS = String.raw`(function () {
  "use strict";

  /* ---------------- elements ---------------- */

  var REACT_ELEMENT_TYPE = (typeof Symbol === "function" && Symbol.for) ? Symbol.for("react.element") : 0xeac7;
  var REACT_FRAGMENT_TYPE = (typeof Symbol === "function" && Symbol.for) ? Symbol.for("react.fragment") : 0xeacb;
  var REACT_STRICT_MODE_TYPE = (typeof Symbol === "function" && Symbol.for) ? Symbol.for("react.strict_mode") : 0xeacc;
  var REACT_SUSPENSE_TYPE = (typeof Symbol === "function" && Symbol.for) ? Symbol.for("react.suspense") : 0xead1;
  var REACT_PORTAL_TYPE = (typeof Symbol === "function" && Symbol.for) ? Symbol.for("react.portal") : 0xeaca;
  var FORWARD_REF_TYPE = (typeof Symbol === "function" && Symbol.for) ? Symbol.for("react.forward_ref") : 0xead0;
  var MEMO_TYPE = (typeof Symbol === "function" && Symbol.for) ? Symbol.for("react.memo") : 0xead3;
  var PROVIDER_TYPE = (typeof Symbol === "function" && Symbol.for) ? Symbol.for("react.context") : 0xeace;
  var ARRAY_TYPE = (typeof Symbol === "function" && Symbol.for) ? Symbol.for("react.array") : 0xead5;

  var ITERATOR_SYMBOL = typeof Symbol === "function" ? Symbol.iterator : null;

  var Fragment = REACT_FRAGMENT_TYPE;
  var StrictMode = REACT_STRICT_MODE_TYPE;
  var Suspense = REACT_SUSPENSE_TYPE;

  function createRef() {
    return { current: null };
  }

  function createElement(type, config) {
    var props = {};
    var key = null;
    var ref = null;
    if (config != null) {
      if (config.key !== undefined && config.key !== null) key = "" + config.key;
      if (config.ref !== undefined) ref = config.ref;
      for (var k in config) {
        if (!Object.prototype.hasOwnProperty.call(config, k)) continue;
        if (k === "key" || k === "ref" || k === "__self" || k === "__source") continue;
        props[k] = config[k];
      }
    }
    var n = arguments.length - 2;
    if (n === 1) {
      props.children = arguments[2];
    } else if (n > 1) {
      var children = new Array(n);
      for (var i = 0; i < n; i++) children[i] = arguments[i + 2];
      props.children = children;
    }
    if (type && type.defaultProps) {
      var defs = type.defaultProps;
      for (var dk in defs) {
        if (props[dk] === undefined) props[dk] = defs[dk];
      }
    }
    return { $$typeof: REACT_ELEMENT_TYPE, type: type, key: key, ref: ref, props: props };
  }

  function jsx(type, config, maybeKey) {
    var props = {};
    var key = null;
    var ref = null;
    if (maybeKey !== undefined && maybeKey !== null) key = "" + maybeKey;
    if (config != null) {
      if (key === null && config.key !== undefined && config.key !== null) key = "" + config.key;
      if (config.ref !== undefined) ref = config.ref;
      for (var k in config) {
        if (!Object.prototype.hasOwnProperty.call(config, k)) continue;
        if (k === "key" || k === "ref" || k === "__self" || k === "__source") continue;
        props[k] = config[k];
      }
    }
    if (type && type.defaultProps) {
      var defs = type.defaultProps;
      for (var dk in defs) {
        if (props[dk] === undefined) props[dk] = defs[dk];
      }
    }
    return { $$typeof: REACT_ELEMENT_TYPE, type: type, key: key, ref: ref, props: props };
  }

  function cloneElement(element, config) {
    if (element == null || typeof element !== "object") return element;
    var merged = Object.assign({}, element.props);
    var key = element.key;
    var ref = element.ref;
    if (config != null) {
      if (config.key !== undefined && config.key !== null) key = "" + config.key;
      if (config.ref !== undefined) ref = config.ref;
      for (var k in config) {
        if (!Object.prototype.hasOwnProperty.call(config, k)) continue;
        if (k === "key" || k === "ref" || k === "__self" || k === "__source") continue;
        merged[k] = config[k];
      }
    }
    var args = [element.type, merged];
    for (var i = 2; i < arguments.length; i++) args.push(arguments[i]);
    var copy = createElement.apply(null, args);
    copy.key = key;
    copy.ref = ref;
    return copy;
  }

  function isValidElement(x) {
    return !!x && typeof x === "object" && x.$$typeof === REACT_ELEMENT_TYPE;
  }

  function isIterableChild(x) {
    return (
      x !== null &&
      typeof x === "object" &&
      !Array.isArray(x) &&
      x.$$typeof !== REACT_ELEMENT_TYPE &&
      x.$$typeof !== REACT_PORTAL_TYPE &&
      ITERATOR_SYMBOL != null &&
      typeof x[ITERATOR_SYMBOL] === "function"
    );
  }

  function iterableToArray(it) {
    var arr = [];
    var iter = it[ITERATOR_SYMBOL]();
    var step;
    while (!(step = iter.next()).done) {
      arr.push(step.value);
    }
    return arr;
  }

  function flattenChildren(children, out) {
    if (children === null || children === undefined || typeof children === "boolean") return;
    if (Array.isArray(children)) {
      for (var i = 0; i < children.length; i++) flattenChildren(children[i], out);
    } else if (isIterableChild(children)) {
      var iter = children[ITERATOR_SYMBOL]();
      var step;
      while (!(step = iter.next()).done) {
        flattenChildren(step.value, out);
      }
    } else {
      out.push(children);
    }
  }

  var Children = {
    map: function (children, fn, ctx) {
      if (children == null) return [];
      var out = [];
      flattenChildren(children, out);
      var res = [];
      for (var i = 0; i < out.length; i++) {
        var r = fn.call(ctx, out[i], i);
        flattenChildren(r, res);
      }
      return res;
    },
    forEach: function (children, fn, ctx) {
      var out = [];
      flattenChildren(children, out);
      for (var i = 0; i < out.length; i++) fn.call(ctx, out[i], i);
    },
    count: function (children) {
      var out = [];
      flattenChildren(children, out);
      return out.length;
    },
    only: function (children) {
      var out = [];
      flattenChildren(children, out);
      if (out.length !== 1 || !isValidElement(out[0])) {
        throw new Error("Children.only: expected a single element");
      }
      return out[0];
    },
    toArray: function (children) {
      var out = [];
      flattenChildren(children, out);
      return out;
    },
  };

  /* ---------------- class components ---------------- */

  function Component(props, context) {
    this.props = props;
    this.context = context;
    this.refs = {};
  }
  Component.prototype.isReactComponent = {};
  Component.prototype.setState = function (partial, callback) {
    var fiber = this.__fiber;
    if (!fiber || fiber.__unmounted) return;
    if (!this.__pendingQueue) this.__pendingQueue = [];
    if (partial != null) this.__pendingQueue.push(partial);
    if (typeof callback === "function") {
      if (!this.__callbacks) this.__callbacks = [];
      this.__callbacks.push(callback);
    }
    scheduleRender(fiber);
  };
  Component.prototype.forceUpdate = function (callback) {
    var fiber = this.__fiber;
    if (!fiber || fiber.__unmounted) return;
    fiber.__forceUpdate = true;
    if (typeof callback === "function") {
      if (!this.__callbacks) this.__callbacks = [];
      this.__callbacks.push(callback);
    }
    scheduleRender(fiber);
  };

  function PureComponent(props, context) {
    Component.call(this, props, context);
  }
  PureComponent.prototype = Object.create(Component.prototype);
  PureComponent.prototype.constructor = PureComponent;
  PureComponent.prototype.isPureReactComponent = true;

  /* ---------------- context ---------------- */

  var contextCounter = 0;

  function createContext(defaultValue) {
    var id = "ctx" + (++contextCounter);
    function Provider(props) {
      return props.children;
    }
    Provider.__isProvider = true;
    Provider.__id = id;
    Provider.__defaultValue = defaultValue;
    var context = {
      $$typeof: PROVIDER_TYPE,
      _id: id,
      __id: id,
      __isProvider: true,
      __defaultValue: defaultValue,
      Provider: Provider,
      Consumer: function (props) {
        return props.children(readContext(context));
      },
    };
    return context;
  }

  function readContextFromFiber(fiber, context) {
    var cur = fiber;
    while (cur) {
      if (cur.__contexts && Object.prototype.hasOwnProperty.call(cur.__contexts, context._id)) {
        return cur.__contexts[context._id];
      }
      cur = cur.parent;
    }
    return context.__defaultValue;
  }

  function readContext(context) {
    return readContextFromFiber(currentFiber, context);
  }

  /* ---------------- hooks ---------------- */

  var currentFiber = null;
  var currentLayoutQueue = null;
  var currentEffectQueue = null;
  var hookIndex = 0;
  var pendingEffects = [];
  var pendingLayoutEffects = [];
  var pendingRefDetach = [];
  var pendingRefAttach = [];
  var pendingAutoFocus = [];
  var pendingControlledSync = [];

  function getHook(initial) {
    var fiber = currentFiber;
    var hooks = fiber.hooks || (fiber.hooks = []);
    var i = hookIndex++;
    var hook = hooks[i];
    if (!hook) {
      hook = { state: initial, queue: [], cleanup: null, init: false };
      hooks[i] = hook;
    }
    return hook;
  }

  function basicStateReducer(state, action) {
    return typeof action === "function" ? action(state) : action;
  }

  function useState(initial) {
    return useReducer(
      basicStateReducer,
      initial,
      typeof initial === "function" ? function (fn) { return fn(); } : undefined
    );
  }

  function useReducer(reducer, initialArg, init) {
    var hook = getHook(undefined);
    if (!hook.init) {
      hook.state = typeof init === "function" ? init(initialArg) : initialArg;
      hook.init = true;
    }
    var fiber = currentFiber;
    var dispatch = hook.dispatch;
    if (!dispatch) {
      dispatch = hook.dispatch = function (action) {
        if (fiber.__unmounted) return;
        if (hook.reducer === basicStateReducer && hook.queue.length === 0 && typeof action !== "function" && Object.is(action, hook.state)) {
          return;
        }
        hook.queue.push(function (prev) { return hook.reducer(prev, action); });
        scheduleRender(fiber);
      };
    }
    hook.reducer = reducer;
    var state = hook.state;
    for (var i = 0; i < hook.queue.length; i++) state = hook.queue[i](state);
    hook.queue.length = 0;
    hook.state = state;
    return [state, dispatch];
  }

  function useMemo(factory, deps) {
    var hook = getHook(undefined);
    if (!hook.init || depsChanged(hook.deps, deps)) {
      hook.deps = deps;
      hook.state = factory();
      hook.init = true;
    }
    return hook.state;
  }

  function useCallback(fn, deps) {
    return useMemo(function () { return fn; }, deps);
  }

  function useRef(initial) {
    var hook = getHook(undefined);
    if (!hook.init) {
      hook.state = { current: initial };
      hook.init = true;
    }
    return hook.state;
  }

  function useEffect(fn, deps) {
    var hook = getHook(undefined);
    if (!hook.init || depsChanged(hook.deps, deps)) {
      hook.deps = deps;
      hook.init = true;
      var target = currentEffectQueue || pendingEffects;
      target.push({ fiber: currentFiber, hook: hook, fn: fn });
    }
  }

  function useLayoutEffect(fn, deps) {
    var hook = getHook(undefined);
    if (!hook.init || depsChanged(hook.deps, deps)) {
      hook.deps = deps;
      hook.init = true;
      var target = currentLayoutQueue || pendingLayoutEffects;
      target.push({ fiber: currentFiber, hook: hook, fn: fn });
    }
  }

  var useInsertionEffect = useLayoutEffect;

  function useContext(context) {
    return readContext(context);
  }

  var idCounter = 0;

  function useId() {
    var hook = getHook(undefined);
    if (!hook.init) {
      hook.state = ":r" + (++idCounter) + ":";
      hook.init = true;
    }
    return hook.state;
  }

  function useDebugValue(value) { /* no-op */ }

  function useImperativeHandle(ref, factory, deps) {
    useLayoutEffect(function () {
      if (typeof ref === "function") {
        var cleanup = ref(factory());
        return function () {
          if (typeof cleanup === "function") cleanup();
          else ref(null);
        };
      }
      if (ref && typeof ref === "object") {
        ref.current = factory();
        return function () { ref.current = null; };
      }
    }, Array.isArray(deps) ? deps.concat([ref]) : undefined);
  }

  function useTransition() {
    return [false, function (fn) { if (typeof fn === "function") fn(); }];
  }

  function useDeferredValue(value) {
    return value;
  }

  function useSyncExternalStore(subscribe, getSnapshot) {
    var hook = getHook(undefined);
    var fiber = currentFiber;
    var value = getSnapshot();
    hook.state = value;
    hook.getSnapshot = getSnapshot;
    hook.init = true;
    useEffect(function () {
      var current = hook.getSnapshot();
      if (!Object.is(current, hook.state)) {
        hook.state = current;
        scheduleRender(fiber);
      }
      return subscribe(function () {
        var next = hook.getSnapshot();
        if (!Object.is(next, hook.state)) {
          hook.state = next;
          scheduleRender(fiber);
        }
      });
    }, [subscribe]);
    return value;
  }

  var hookRootFiber = null;

  function startTransition(fn) {
    if (typeof fn === "function") fn();
  }

  function depsChanged(a, b) {
    if (a == null || b == null) return true;
    if (a.length !== b.length) return true;
    for (var i = 0; i < a.length; i++) {
      if (!Object.is(a[i], b[i])) return true;
    }
    return false;
  }

  function enqueueEffects(ownList, target) {
    for (var i = 0; i < ownList.length; i++) {
      var entry = ownList[i];
      if (entry.hook && entry.hook.__pendingEntry) {
        entry.hook.__pendingEntry.superseded = true;
      }
      if (entry.hook) entry.hook.__pendingEntry = entry;
      target.push(entry);
    }
  }

  function runEffects(list) {
    if (list.length === 0) return;
    var entries = list.splice(0, list.length);
    var i, entry;
    // Pass 1: run ALL cleanups before ANY setup (bottom-up order).
    for (i = 0; i < entries.length; i++) {
      entry = entries[i];
      if (entry.superseded || (entry.fiber && entry.fiber.__unmounted)) continue;
      if (entry.hook && entry.hook.cleanup) {
        var prevCleanup = entry.hook.cleanup;
        entry.hook.cleanup = null;
        try { prevCleanup(); } catch (err) { reportError(err); }
      }
    }
    // Pass 2: run ALL setups (bottom-up order).
    for (i = 0; i < entries.length; i++) {
      entry = entries[i];
      if (entry.hook && entry.hook.__pendingEntry === entry) entry.hook.__pendingEntry = null;
      if (entry.superseded || (entry.fiber && entry.fiber.__unmounted)) continue;
      try {
        var cleanup = entry.fn();
        if (typeof cleanup === "function" && entry.hook) {
          if (entry.fiber && entry.fiber.__unmounted) {
            try { cleanup(); } catch (err) { reportError(err); }
          } else {
            entry.hook.cleanup = cleanup;
          }
        }
      } catch (err) { reportError(err); }
    }
  }

  function runCleanup(fiber) {
    if (!fiber || !fiber.hooks) return;
    for (var i = 0; i < fiber.hooks.length; i++) {
      var hook = fiber.hooks[i];
      if (hook && hook.cleanup) {
        var c = hook.cleanup;
        hook.cleanup = null;
        try { c(); } catch (err) { reportError(err); }
      }
    }
  }

  function reportError(err) {
    try {
      console.error("[generative-ui]", err);
    } catch (ignore) {}
    try {
      if (window.__gu && window.__gu.reportError) window.__gu.reportError(err);
    } catch (ignore) {}
  }

  /* ---------------- memo / forwardRef ---------------- */

  function memo(type, areEqual) {
    return { $$typeof: MEMO_TYPE, type: type, compare: areEqual || shallowEqual };
  }

  function forwardRef(render) {
    return { $$typeof: FORWARD_REF_TYPE, render: render };
  }

  function shallowEqual(a, b) {
    if (Object.is(a, b)) return true;
    if (!a || !b) return false;
    var ka = Object.keys(a), kb = Object.keys(b);
    if (ka.length !== kb.length) return false;
    for (var i = 0; i < ka.length; i++) {
      if (!Object.prototype.hasOwnProperty.call(b, ka[i]) || !Object.is(a[ka[i]], b[ka[i]])) return false;
    }
    return true;
  }

  /* ---------------- reconciler ----------------
   *
   * Fiber: { type, props, key, ref, dom, nodes, children, hooks, parent,
   *          instance, __contexts, __root, __holder }
   * "nodes" is the ordered DOM surface the fiber contributes to its parent.
   * Placement walks a cursor through the managed DOM parent and inserts /
   * reuses nodes in order, so keyed moves and text updates keep their DOM.
   */

  var dirtyRoots = [];
  var flushScheduled = false;
  var isRendering = false;

  function scheduleFlushMicrotask() {
    if (!flushScheduled) {
      flushScheduled = true;
      Promise.resolve().then(flushRoots);
    }
  }

  function scheduleRender(fiber) {
    if (!fiber || fiber.__unmounted) return;
    var root = fiber.__root;
    if (!root || root.__unmounted) return;
    fiber.__dirty = true;
    for (var cur = fiber.parent; cur; cur = cur.parent) {
      cur.__hasDirtyDescendant = true;
    }
    hookRootFiber = fiber;
    if (dirtyRoots.indexOf(root) === -1) dirtyRoots.push(root);
    scheduleFlushMicrotask();
  }

  function scheduleControlledSync(dom) {
    if (!dom || !dom.__guFiber || dom.__guFiber.__unmounted) return;
    if (pendingControlledSync.indexOf(dom) === -1) pendingControlledSync.push(dom);
    scheduleFlushMicrotask();
  }

  function syncPendingControls() {
    if (pendingControlledSync.length === 0) return;
    var list = pendingControlledSync.splice(0, pendingControlledSync.length);
    for (var i = 0; i < list.length; i++) {
      var dom = list[i];
      var fiber = dom && dom.__guFiber;
      if (!fiber || fiber.__unmounted || fiber.dom !== dom) continue;
      applyControlProps(dom, null, fiber.props, false, fiber.type);
    }
  }

  function flushRoots() {
    flushScheduled = false;
    if (isRendering) return;
    if (dirtyRoots.length > 0) {
      var roots = dirtyRoots.splice(0, dirtyRoots.length);
      for (var i = 0; i < roots.length; i++) {
        if (!roots[i].__unmounted) renderRoot(roots[i], false);
      }
    }
    syncPendingControls();
  }

  function flushSync(fn) {
    var res;
    try {
      if (typeof fn === "function") res = fn();
    } finally {
      if (!isRendering) flushRoots();
    }
    return res;
  }

  function createRoot(container) {
    var root = {
      __container: container,
      __fiber: null,
      __unmounted: false,
      __element: null,
      render: function (element) {
        root.__element = element;
        if (!root.__unmounted) renderRoot(root, true);
      },
      unmount: function () {
        root.__unmounted = true;
        if (root.__fiber) {
          unmountFiber(root.__fiber);
          root.__fiber = null;
        }
        container.innerHTML = "";
      },
    };
    return root;
  }

  function renderRootTree(root, isTopLevel) {
    var container = root.__container;
    var element = root.__element;
    var host = root.__fiber;
    if (element === undefined || element === null || typeof element === "boolean") {
      if (host) {
        unmountFiber(host);
        root.__fiber = null;
      }
      return;
    }
    if (!host) {
      host = {
        type: null,
        props: {},
        key: null,
        ref: null,
        dom: container,
        nodes: [],
        children: [],
        hooks: null,
        parent: null,
        instance: null,
        __contexts: {},
        __root: root,
      };
      root.__fiber = host;
      reconcileChildren(host, [element], container, true);
      return;
    }
    if (isTopLevel || host.__dirty) {
      host.__dirty = false;
      host.__hasDirtyDescendant = false;
      reconcileChildren(host, [element], container, true);
    } else if (host.__hasDirtyDescendant) {
      walkDirty(host);
    }
  }

  function flushRefDetaches() {
    if (pendingRefDetach.length === 0) return;
    var list = pendingRefDetach.splice(0, pendingRefDetach.length);
    for (var i = 0; i < list.length; i++) {
      var item = list[i];
      try {
        if (typeof item.cleanup === "function") item.cleanup();
        else setRef(item.ref, null);
      } catch (err) { reportError(err); }
    }
  }

  function flushRefAttaches() {
    if (pendingRefAttach.length === 0) return;
    var list = pendingRefAttach.splice(0, pendingRefAttach.length);
    for (var i = 0; i < list.length; i++) {
      var item = list[i];
      var f = item.fiber;
      if (!f || f.__unmounted || f.ref !== item.ref) continue;
      f.__prevRef = item.ref;
      f.__prevRefVal = item.value;
      f.__refCleanup = null;
      try {
        var ret = setRef(item.ref, item.value);
        if (typeof ret === "function") f.__refCleanup = ret;
      } catch (err) { reportError(err); }
    }
  }

  function flushAutoFocus() {
    if (pendingAutoFocus.length === 0) return;
    var list = pendingAutoFocus.splice(0, pendingAutoFocus.length);
    for (var i = 0; i < list.length; i++) {
      var f = list[i];
      if (!f || f.__unmounted || !f.dom) continue;
      if (typeof f.dom.focus === "function") {
        try { f.dom.focus(); } catch (ignore) {}
      }
    }
  }

  function renderRoot(root, isTopLevel) {
    var prevRendering = isRendering;
    isRendering = true;
    try {
      renderRootTree(root, isTopLevel);
      flushRefDetaches();
      flushRefAttaches();
      flushAutoFocus();

      // Run layout effects bottom-up; synchronously flush any setState
      // triggered inside useLayoutEffect / componentDidMount / componentDidUpdate
      // BEFORE passive useEffects run.
      var layoutPass = 0;
      while (pendingLayoutEffects.length > 0 && layoutPass < 50) {
        layoutPass++;
        runEffects(pendingLayoutEffects);
        if (dirtyRoots.length > 0) {
          var syncRoots = dirtyRoots.splice(0, dirtyRoots.length);
          for (var si = 0; si < syncRoots.length; si++) {
            if (!syncRoots[si].__unmounted) renderRootTree(syncRoots[si], false);
          }
          flushRefDetaches();
          flushRefAttaches();
          flushAutoFocus();
        }
      }

      runEffects(pendingEffects);
      syncPendingControls();
    } finally {
      isRendering = prevRendering;
    }
    afterRender();
  }

  function afterRender() {
    try {
      if (window.__gu && window.__gu.render) window.__gu.render();
    } catch (err) { reportError(err); }
    try {
      if (typeof window.__guOnWidgetRender === "function") window.__guOnWidgetRender(document.body);
    } catch (err) { reportError(err); }
  }

  var TEXT_TYPE = "#text";

  function singleTextChildOf(children) {
    if (typeof children === "string" || typeof children === "number") return String(children);
    if (Array.isArray(children) && children.length === 1) {
      var only = children[0];
      if (typeof only === "string" || typeof only === "number") return String(only);
    }
    return null;
  }

  function sameType(a, b) {
    if (a === b) return true;
    if (a && b && typeof a === "object" && typeof b === "object") {
      if (a.$$typeof === MEMO_TYPE && b.$$typeof === MEMO_TYPE) return sameType(a.type, b.type);
      if (a.$$typeof === FORWARD_REF_TYPE && b.$$typeof === FORWARD_REF_TYPE) return a.render === b.render;
    }
    return false;
  }

  function hasDetachedManagedText(fibers, domParent) {
    for (var i = 0; i < fibers.length; i++) {
      var f = fibers[i];
      if (!f || !f.nodes) continue;
      for (var j = 0; j < f.nodes.length; j++) {
        var n = f.nodes[j];
        if (n && n.nodeType === 3 && n.__guPlaced === domParent && n.parentNode !== domParent) {
          return true;
        }
      }
    }
    return false;
  }

  function placeChildren(domParent, fibers, hadDetachedText) {
    var hasDetachedText = hadDetachedText || hasDetachedManagedText(fibers, domParent);
    if (hasDetachedText && domParent.firstChild) {
      var ownedNodes = [];
      for (var oi = 0; oi < fibers.length; oi++) {
        var ofib = fibers[oi];
        if (!ofib || !ofib.nodes) continue;
        for (var oni = 0; oni < ofib.nodes.length; oni++) {
          if (ofib.nodes[oni]) ownedNodes.push(ofib.nodes[oni]);
        }
      }
      var scan = domParent.firstChild;
      while (scan) {
        var nextScan = scan.nextSibling;
        if (scan.nodeType === 3 && ownedNodes.indexOf(scan) === -1) {
          domParent.removeChild(scan);
        }
        scan = nextScan;
      }
    }
    // Placement: walk one cursor across domParent in exact tree order so
    // unchanged nodes stay put (preserving input focus and slider drags)
    // while moved/new nodes land in their exact slot.
    var cursor = domParent.firstChild;
    for (var fi = 0; fi < fibers.length; fi++) {
      var nf = fibers[fi];
      if (!nf || !nf.nodes) continue;
      for (var ni = 0; ni < nf.nodes.length; ni++) {
        var node = nf.nodes[ni];
        if (!node) continue;
        if (cursor === node) {
          cursor = node.nextSibling;
        } else {
          domParent.insertBefore(node, cursor);
        }
        if (node.nodeType === 3) node.__guPlaced = domParent;
      }
    }
  }

  function placePortalNodes(fiber) {
    var container = fiber.__portalContainer;
    var anchor = fiber.__portalAnchor;
    var holder = fiber.__holder;
    if (!container || !anchor || !holder) return;
    if (anchor.parentNode !== container) {
      container.appendChild(anchor);
    }
    var nodes = surfaceNodes(holder.children);
    var refNode = anchor;
    for (var i = nodes.length - 1; i >= 0; i--) {
      var n = nodes[i];
      if (!n) continue;
      if (n.parentNode !== container || n.nextSibling !== refNode) {
        container.insertBefore(n, refNode);
      }
      if (n.nodeType === 3) n.__guPlaced = container;
      refNode = n;
    }
  }

  /**
   * Subtree-scoped dirty walk: skips clean components/DOM nodes whose own
   * props, state, and context did not change, descending only into subtrees
   * marked __hasDirtyDescendant. Returns true if this fiber's DOM surface
   * (fiber.nodes) may have changed and requires parent placement.
   */
  function walkDirty(fiber) {
    if (!fiber || fiber.__unmounted) return false;
    if (!fiber.__dirty && !fiber.__hasDirtyDescendant) return false;

    if (fiber.__dirty) {
      renderFiber(fiber);
      return true;
    }

    fiber.__hasDirtyDescendant = false;
    var type = fiber.type;

    // Root host or plain DOM element fiber: owns its DOM children directly.
    if (type === null || typeof type === "string") {
      var domParent = fiber.dom;
      var hadDetached = domParent ? hasDetachedManagedText(fiber.children, domParent) : false;
      var changed = false;
      for (var i = 0; i < fiber.children.length; i++) {
        var c = fiber.children[i];
        if (c && (c.__dirty || c.__hasDirtyDescendant)) {
          if (walkDirty(c)) changed = true;
        }
      }
      if ((changed || hadDetached) && domParent) {
        placeChildren(domParent, fiber.children, hadDetached);
      }
      return false;
    }

    // Portal fiber: owns its children inside portalContainer.
    if (type === REACT_PORTAL_TYPE) {
      var pHolder = fiber.__holder;
      if (!pHolder) return false;
      pHolder.__dirty = false;
      pHolder.__hasDirtyDescendant = false;
      var pChanged = false;
      for (var pi = 0; pi < pHolder.children.length; pi++) {
        var pc = pHolder.children[pi];
        if (pc && (pc.__dirty || pc.__hasDirtyDescendant)) {
          if (walkDirty(pc)) pChanged = true;
        }
      }
      if (pChanged) placePortalNodes(fiber);
      return false;
    }

    // Transparent wrapper (Function / Class / memo / forwardRef / Fragment /
    // StrictMode / Suspense / Provider / ARRAY_TYPE).
    return walkDirtyTransparent(fiber);
  }

  function walkDirtyTransparent(fiber) {
    var holder = fiber.__holder;
    if (!holder) return false;
    holder.__dirty = false;
    holder.__hasDirtyDescendant = false;
    var type = fiber.type;
    var boundary = isErrorBoundary(fiber);
    var isSuspense = type === Suspense || type === REACT_SUSPENSE_TYPE;
    var changed = false;

    if (boundary || isSuspense) {
      try {
        for (var i = 0; i < holder.children.length; i++) {
          var c = holder.children[i];
          if (c && (c.__dirty || c.__hasDirtyDescendant)) {
            if (walkDirty(c)) changed = true;
          }
        }
      } catch (thrown) {
        if (isSuspense && thrown && typeof thrown.then === "function") {
          handleSuspenseThrow(fiber, holder, thrown);
          return true;
        }
        if (boundary && !(thrown && typeof thrown.then === "function")) {
          handleBoundaryError(fiber, thrown);
          return true;
        }
        throw thrown;
      }
    } else {
      for (var j = 0; j < holder.children.length; j++) {
        var cj = holder.children[j];
        if (cj && (cj.__dirty || cj.__hasDirtyDescendant)) {
          if (walkDirty(cj)) changed = true;
        }
      }
    }

    if (changed) {
      refreshTransparentSurface(fiber);
    }
    return changed;
  }

  function refreshTransparentSurface(fiber) {
    var holder = fiber.__holder;
    var childNodes = holder ? surfaceNodes(holder.children) : [];
    var t = fiber.type;
    if (
      t === Fragment ||
      t === REACT_FRAGMENT_TYPE ||
      t === StrictMode ||
      t === REACT_STRICT_MODE_TYPE ||
      t === Suspense ||
      t === REACT_SUSPENSE_TYPE ||
      (t && t.__isProvider)
    ) {
      fiber.nodes = fiber.dom ? [fiber.dom].concat(childNodes) : childNodes;
    } else {
      fiber.nodes = childNodes;
    }
  }

  /**
   * Reconcile rendered children into parentFiber, diffing against
   * parentFiber.children. Only true DOM owners (place === true: root host
   * and DOM element fibers) place the resulting DOM surface into domParent —
   * transparent wrappers (components, Fragments, Context providers) pass
   * place = false and bubble their nodes up so sibling DOM elements in
   * the shared ancestor never get pushed behind re-rendered components.
   */
  function reconcileChildren(parentFiber, elements, domParent, place) {
    parentFiber.__dirty = false;
    parentFiber.__hasDirtyDescendant = false;
    var oldFibers = parentFiber.children;
    var used = {};
    var i;
    var hasDetachedText = place ? hasDetachedManagedText(oldFibers, domParent) : false;

    var list;
    if (Array.isArray(elements)) {
      list = elements;
    } else if (isIterableChild(elements)) {
      list = iterableToArray(elements);
    } else {
      list = [elements];
    }
    var newFibers = new Array(list.length);
    var created = [];

    try {
      for (var idx = 0; idx < list.length; idx++) {
        var el = list[idx];
        if (el === null || el === undefined || typeof el === "boolean") {
          newFibers[idx] = null;
          continue;
        }

        var isArr = Array.isArray(el);
        if (!isArr && isIterableChild(el)) {
          el = iterableToArray(el);
          isArr = true;
        }
        var elKey = (!isArr && typeof el === "object" && el.key != null) ? "k" + el.key : null;
        var type = isArr ? ARRAY_TYPE : (typeof el === "object" ? el.type : TEXT_TYPE);
        var elProps = isArr ? { children: el } : (typeof el === "object" ? el.props : { value: el });
        var elRef = (!isArr && typeof el === "object") ? el.ref : null;
        var match = null;

        if (elKey != null) {
          for (i = 0; i < oldFibers.length; i++) {
            if (used[i]) continue;
            var of = oldFibers[i];
            if (of && of.key != null && "k" + of.key === elKey && sameType(of.type, type)) {
              match = of;
              used[i] = true;
              break;
            }
          }
        } else {
          var cand = oldFibers[idx];
          if (!used[idx] && cand && cand.key == null && sameType(cand.type, type)) {
            match = cand;
            used[idx] = true;
          }
        }

        var fiber;
        if (match) {
          fiber = match;
          fiber.props = elProps;
          fiber.ref = elRef;
        } else {
          fiber = {
            type: type,
            props: elProps,
            key: (!isArr && typeof el === "object") ? el.key : null,
            ref: elRef,
            dom: null,
            nodes: [],
            children: [],
            hooks: null,
            parent: null,
            instance: null,
            __contexts: parentFiber.__contexts,
            __root: parentFiber.__root,
          };
          created.push(fiber);
        }
        fiber.parent = parentFiber;
        fiber.__root = parentFiber.__root;
        fiber.__contexts = parentFiber.__contexts;

        renderFiber(fiber);
        newFibers[idx] = fiber;
      }
    } catch (err) {
      for (var ci = created.length - 1; ci >= 0; ci--) unmountFiber(created[ci]);
      throw err;
    }

    // Unmount leftovers BEFORE placement so old refs detach before new refs
    // attach and the placement cursor never sees a detached node.
    for (i = 0; i < oldFibers.length; i++) {
      if (!used[i]) unmountFiber(oldFibers[i]);
    }
    parentFiber.children = newFibers;

    if (place) {
      placeChildren(domParent, newFibers, hasDetachedText);
    }
  }

  function unmountFiber(fiber) {
    if (!fiber || fiber.__unmounted) return;
    fiber.__unmounted = true;

    // Detach attached ref before any new refs attach in commit phase.
    if (fiber.__prevRef) {
      var prevRef = fiber.__prevRef;
      var refCleanup = fiber.__refCleanup;
      fiber.__prevRef = null;
      fiber.__prevRefVal = null;
      fiber.__refCleanup = null;
      try {
        if (typeof refCleanup === "function") refCleanup();
        else setRef(prevRef, null);
      } catch (err) { reportError(err); }
    }

    // Unmount descendants bottom-up so child cleanups run cleanly first.
    for (var i = 0; i < fiber.children.length; i++) unmountFiber(fiber.children[i]);
    if (fiber.__holder) unmountFiber(fiber.__holder);

    runCleanup(fiber);
    if (fiber.instance) {
      try {
        if (typeof fiber.instance.componentWillUnmount === "function") fiber.instance.componentWillUnmount();
      } catch (err) { reportError(err); }
      fiber.instance.__fiber = null;
    }

    if (fiber.dom && fiber.dom.__guFiber === fiber) {
      removeControlledRestoreListener(fiber.dom);
      fiber.dom.__guFiber = null;
    }

    if (fiber.__portalAnchor && fiber.__portalAnchor.parentNode) {
      fiber.__portalAnchor.parentNode.removeChild(fiber.__portalAnchor);
    }
    fiber.__portalAnchor = null;
    fiber.__portalContainer = null;

    for (i = 0; i < fiber.nodes.length; i++) {
      var node = fiber.nodes[i];
      if (node && node.parentNode) node.parentNode.removeChild(node);
    }
    fiber.nodes = [];
    fiber.children = [];
  }

  function handleSuspenseThrow(fiber, holder, thrown) {
    for (var si = 0; si < holder.children.length; si++) unmountFiber(holder.children[si]);
    holder.children = [];
    reconcileChildren(holder, fiber.props.fallback != null ? fiber.props.fallback : null, findDomParent(fiber), false);
    if (!fiber.__suspensePromises) {
      fiber.__suspensePromises = typeof WeakSet !== "undefined" ? new WeakSet() : null;
    }
    if (!fiber.__suspensePromises || !fiber.__suspensePromises.has(thrown)) {
      if (fiber.__suspensePromises) fiber.__suspensePromises.add(thrown);
      var wake = function () {
        if (!fiber.__unmounted) scheduleRender(fiber);
      };
      thrown.then(wake, wake);
    }
    fiber.nodes = [fiber.dom].concat(surfaceNodes(holder.children));
  }

  function isErrorBoundary(fiber) {
    if (!fiber) return false;
    var t = fiber.type;
    if (t && t.$$typeof === MEMO_TYPE) t = t.type;
    if (typeof t !== "function" || !t.prototype || !t.prototype.isReactComponent) return false;
    return (
      typeof t.getDerivedStateFromError === "function" ||
      (fiber.instance && typeof fiber.instance.componentDidCatch === "function")
    );
  }

  function handleBoundaryError(fiber, err) {
    var t = fiber.type;
    if (t && t.$$typeof === MEMO_TYPE) t = t.type;
    var inst = fiber.instance;
    if (fiber.__holder) {
      for (var i = 0; i < fiber.__holder.children.length; i++) {
        unmountFiber(fiber.__holder.children[i]);
      }
      fiber.__holder.children = [];
    }
    var hasDerived = typeof t.getDerivedStateFromError === "function";
    if (hasDerived) {
      var derived = t.getDerivedStateFromError(err);
      if (derived != null) {
        inst.state = Object.assign({}, inst.state == null ? {} : inst.state, derived);
      }
    }
    if (inst && typeof inst.componentDidCatch === "function") {
      pendingLayoutEffects.push({
        fiber: fiber,
        hook: null,
        fn: function () { inst.componentDidCatch(err, { componentStack: "" }); },
      });
    }
    if (hasDerived && inst) {
      var fallbackEl = inst.render();
      renderChildIntoFiber(fiber, fallbackEl);
    } else {
      fiber.nodes = [];
    }
  }

  /** Render one fiber in place; sets fiber.nodes (its DOM surface). */
  function renderFiber(fiber) {
    var type = fiber.type;
    var props = fiber.props;
    var isDirty = !!fiber.__dirty;
    var hasDirtyDesc = !!fiber.__hasDirtyDescendant;
    var ctxChanged = fiber.__prevContexts !== fiber.__contexts;
    fiber.__dirty = false;
    fiber.__hasDirtyDescendant = false;
    fiber.__prevContexts = fiber.__contexts;

    // Text / number.
    if (type === TEXT_TYPE) {
      var text = String(props.value);
      if (!fiber.dom) fiber.dom = document.createTextNode(text);
      else if (fiber.dom.nodeValue !== text) fiber.dom.nodeValue = text;
      fiber.nodes = [fiber.dom];
      return;
    }

    // Nested child array / iterable: keep positional slot isolation for siblings.
    if (type === ARRAY_TYPE) {
      var arrDom = findDomParent(fiber);
      var arrHolder = ensureHolder(fiber);
      reconcileChildren(arrHolder, props.children, arrDom, false);
      fiber.nodes = surfaceNodes(arrHolder.children);
      return;
    }

    // Portal: render children into props.container without touching other
    // children in container, preserving React Context from the parent tree.
    if (type === REACT_PORTAL_TYPE) {
      var nextContainer = props.container || null;
      var prevContainer = fiber.__portalContainer || null;
      var portalHolder = ensureHolder(fiber);
      if (prevContainer && prevContainer !== nextContainer) {
        if (fiber.__portalAnchor && fiber.__portalAnchor.parentNode) {
          fiber.__portalAnchor.parentNode.removeChild(fiber.__portalAnchor);
        }
        var oldNodes = surfaceNodes(portalHolder.children);
        for (var pni = 0; pni < oldNodes.length; pni++) {
          if (oldNodes[pni] && oldNodes[pni].parentNode) {
            oldNodes[pni].parentNode.removeChild(oldNodes[pni]);
          }
        }
      }
      fiber.__portalContainer = nextContainer;
      if (!nextContainer) {
        for (var pci = 0; pci < portalHolder.children.length; pci++) {
          unmountFiber(portalHolder.children[pci]);
        }
        portalHolder.children = [];
        fiber.nodes = [];
        return;
      }
      if (!fiber.__portalAnchor) fiber.__portalAnchor = document.createComment("");
      if (fiber.__portalAnchor.parentNode !== nextContainer) {
        nextContainer.appendChild(fiber.__portalAnchor);
      }
      reconcileChildren(portalHolder, props.children, nextContainer, false);
      placePortalNodes(fiber);
      // Portal never contributes DOM nodes to its React parent.
      fiber.nodes = [];
      return;
    }

    // Fragment / StrictMode: marker + children in the parent DOM.
    if (
      type === Fragment ||
      type === REACT_FRAGMENT_TYPE ||
      type === StrictMode ||
      type === REACT_STRICT_MODE_TYPE
    ) {
      if (!fiber.dom) fiber.dom = document.createComment("");
      var fragDom = findDomParent(fiber);
      var holder = ensureHolder(fiber);
      reconcileChildren(holder, props.children, fragDom, false);
      fiber.nodes = [fiber.dom].concat(surfaceNodes(holder.children));
      return;
    }

    // Suspense: renders children, or fallback when a child throws a thenable.
    if (type === Suspense || type === REACT_SUSPENSE_TYPE) {
      if (!fiber.dom) fiber.dom = document.createComment("");
      var suspDom = findDomParent(fiber);
      var suspHolder = ensureHolder(fiber);
      try {
        reconcileChildren(suspHolder, props.children, suspDom, false);
        fiber.nodes = [fiber.dom].concat(surfaceNodes(suspHolder.children));
      } catch (thrown) {
        if (thrown && typeof thrown.then === "function") {
          handleSuspenseThrow(fiber, suspHolder, thrown);
        } else {
          throw thrown;
        }
      }
      return;
    }

    // Plain DOM element.
    if (typeof type === "string") {
      var isNewDom = !fiber.dom;
      var prevProps = fiber.__prevProps || {};
      if (isNewDom) fiber.dom = createElementForType(type, findDomParent(fiber));
      fiber.dom.__guFiber = fiber;
      applyProps(fiber.dom, prevProps, props, isNewDom);
      fiber.__prevProps = props;
      var nextText = singleTextChildOf(props.children);
      var hadText = fiber.__textChild !== undefined;
      if (nextText !== null) {
        if (fiber.children.length > 0) {
          for (var ci = 0; ci < fiber.children.length; ci++) unmountFiber(fiber.children[ci]);
          fiber.children = [];
        }
        // Match React 18 single-text-child reconciliation: only write
        // textContent on mount, transition, or when JSX text actually changed,
        // so imperative ref.current.textContent updates (e.g. rAF timers) stay
        // intact across unrelated parent re-renders with zero text doubling.
        if (isNewDom || !hadText || fiber.__textChild !== nextText) {
          fiber.dom.textContent = nextText;
          fiber.__textChild = nextText;
        }
      } else {
        if (hadText) {
          fiber.dom.textContent = "";
          delete fiber.__textChild;
        }
        reconcileChildren(fiber, props.children, fiber.dom, true);
      }
      // Apply controlled / default form props AFTER all other props (type, min,
      // max, step, multiple) AND after children (<option> inside <select>).
      applyControlProps(fiber.dom, prevProps, props, isNewDom, type);
      if (isNewDom && props.autoFocus) pendingAutoFocus.push(fiber);
      fiber.nodes = [fiber.dom];
      queueRef(fiber, fiber.dom);
      return;
    }

    // memo(): compare props AND ref, render the wrapped component WITHOUT
    // mutating fiber.type (mutating fiber.type breaks sameType on the next
    // reconciliation pass and forces unmount/remount on every render).
    if (type && type.$$typeof === MEMO_TYPE) {
      if (
        !isDirty &&
        !ctxChanged &&
        fiber.__prevProps &&
        fiber.ref === fiber.__prevMemoRef &&
        type.compare &&
        type.compare(fiber.__prevProps, props)
      ) {
        fiber.__prevProps = props;
        fiber.__prevMemoRef = fiber.ref;
        if (hasDirtyDesc) {
          walkDirtyTransparent(fiber);
        } else {
          fiber.nodes = componentSurface(fiber);
        }
        return;
      }
      fiber.__prevProps = props;
      fiber.__prevMemoRef = fiber.ref;
      renderComponentType(fiber, type.type, props, isDirty, hasDirtyDesc, ctxChanged);
      return;
    }

    renderComponentType(fiber, type, props, isDirty, hasDirtyDesc, ctxChanged);
  }

  function renderComponentType(fiber, type, props, isDirty, hasDirtyDesc, ctxChanged) {
    // forwardRef
    if (type && type.$$typeof === FORWARD_REF_TYPE) {
      var prevFr = currentFiber;
      var prevFrLayout = currentLayoutQueue;
      var prevFrEffect = currentEffectQueue;
      var frLayout = [];
      var frEffect = [];
      currentFiber = fiber;
      currentLayoutQueue = frLayout;
      currentEffectQueue = frEffect;
      hookIndex = 0;
      var frEl;
      try {
        frEl = type.render(props, fiber.ref || null);
      } finally {
        currentFiber = prevFr;
        currentLayoutQueue = prevFrLayout;
        currentEffectQueue = prevFrEffect;
      }
      renderChildIntoFiber(fiber, frEl);
      if (!fiber.__unmounted) {
        enqueueEffects(frLayout, pendingLayoutEffects);
        enqueueEffects(frEffect, pendingEffects);
      }
      return;
    }

    // Context provider (<Ctx.Provider value={...}> or React 19 <Ctx value={...}>)
    if (type && type.__isProvider) {
      if (!fiber.dom) fiber.dom = document.createComment("");
      var parentCtx = fiber.parent ? fiber.parent.__contexts : {};
      var nextVal = Object.prototype.hasOwnProperty.call(props, "value") ? props.value : type.__defaultValue;
      var contexts;
      if (fiber.__providerContexts && fiber.__providerParentCtx === parentCtx && Object.is(fiber.__providerVal, nextVal)) {
        contexts = fiber.__providerContexts;
      } else {
        contexts = Object.assign({}, parentCtx);
        contexts[type.__id] = nextVal;
        fiber.__providerContexts = contexts;
        fiber.__providerParentCtx = parentCtx;
        fiber.__providerVal = nextVal;
      }
      fiber.__contexts = contexts;
      var provHolder = ensureHolder(fiber);
      provHolder.__contexts = contexts;
      var saved = currentFiber;
      currentFiber = fiber;
      try {
        reconcileChildren(provHolder, props.children, findDomParent(fiber), false);
      } finally {
        currentFiber = saved;
      }
      fiber.nodes = [fiber.dom].concat(surfaceNodes(provHolder.children));
      return;
    }

    // Class component.
    var isClass = typeof type === "function" && type.prototype && type.prototype.isReactComponent;
    if (isClass) {
      var inst = fiber.instance;
      var classLayout = [];
      var nextContext = type.contextType ? readContextFromFiber(fiber, type.contextType) : {};
      var isMount = !inst;
      if (isMount) {
        inst = new type(props, nextContext);
        fiber.instance = inst;
        inst.__fiber = fiber;
        inst.props = props;
        inst.context = nextContext;
        if (inst.state === undefined) inst.state = null;
        if (typeof type.getDerivedStateFromProps === "function") {
          var initDerived = type.getDerivedStateFromProps(props, inst.state);
          if (initDerived != null) {
            inst.state = Object.assign({}, inst.state == null ? {} : inst.state, initDerived);
          }
        }
        if (typeof inst.componentDidMount === "function") {
          classLayout.push({
            fiber: fiber,
            hook: null,
            fn: function () { inst.componentDidMount(); },
          });
        }
      } else {
        var prevProps = inst.props;
        var prevState = inst.state;
        var nextState = prevState;
        if (inst.__pendingQueue && inst.__pendingQueue.length > 0) {
          var queue = inst.__pendingQueue.splice(0, inst.__pendingQueue.length);
          for (var qi = 0; qi < queue.length; qi++) {
            var upd = queue[qi];
            var base = nextState == null ? {} : nextState;
            var partial = typeof upd === "function" ? upd.call(inst, base, props) : upd;
            if (partial != null) nextState = Object.assign({}, base, partial);
          }
        }
        if (typeof type.getDerivedStateFromProps === "function") {
          var updDerived = type.getDerivedStateFromProps(props, nextState);
          if (updDerived != null) {
            nextState = Object.assign({}, nextState == null ? {} : nextState, updDerived);
          }
        }
        var cbs = inst.__callbacks && inst.__callbacks.length > 0
          ? inst.__callbacks.splice(0, inst.__callbacks.length)
          : null;
        if (cbs) {
          for (var cbi = 0; cbi < cbs.length; cbi++) {
            (function (cb) {
              classLayout.push({
                fiber: fiber,
                hook: null,
                fn: function () { cb.call(inst); },
              });
            })(cbs[cbi]);
          }
        }

        var forced = !!fiber.__forceUpdate;
        fiber.__forceUpdate = false;
        var shouldUpdate = true;
        if (!forced && !ctxChanged) {
          if (typeof inst.shouldComponentUpdate === "function") {
            shouldUpdate = Boolean(inst.shouldComponentUpdate(props, nextState, nextContext));
          } else if (inst.isPureReactComponent) {
            shouldUpdate = !shallowEqual(prevProps, props) || !shallowEqual(prevState, nextState);
          }
        }

        inst.props = props;
        inst.state = nextState;
        inst.context = nextContext;

        if (!shouldUpdate) {
          queueRef(fiber, inst);
          if (hasDirtyDesc) {
            walkDirtyTransparent(fiber);
          } else {
            fiber.nodes = componentSurface(fiber);
          }
          if (!fiber.__unmounted && classLayout.length > 0) {
            enqueueEffects(classLayout, pendingLayoutEffects);
          }
          return;
        }

        if (typeof inst.componentDidUpdate === "function") {
          classLayout.unshift({
            fiber: fiber,
            hook: null,
            fn: function () { inst.componentDidUpdate(prevProps, prevState); },
          });
        }
      }

      var classEl = inst.render();
      var boundary = isErrorBoundary(fiber);
      if (boundary) {
        try {
          renderChildIntoFiber(fiber, classEl);
        } catch (err) {
          if (err && typeof err.then === "function") throw err;
          handleBoundaryError(fiber, err);
        }
      } else {
        renderChildIntoFiber(fiber, classEl);
      }
      queueRef(fiber, inst);
      if (!fiber.__unmounted && classLayout.length > 0) {
        enqueueEffects(classLayout, pendingLayoutEffects);
      }
      return;
    }

    // Function component.
    var prev = currentFiber;
    var prevLayout = currentLayoutQueue;
    var prevEffect = currentEffectQueue;
    var ownLayout = [];
    var ownEffect = [];
    currentFiber = fiber;
    currentLayoutQueue = ownLayout;
    currentEffectQueue = ownEffect;
    hookIndex = 0;
    var out;
    try {
      out = type(props);
    } finally {
      currentFiber = prev;
      currentLayoutQueue = prevLayout;
      currentEffectQueue = prevEffect;
    }
    renderChildIntoFiber(fiber, out);
    // Append own effects AFTER children so effects run strictly bottom-up.
    if (!fiber.__unmounted) {
      enqueueEffects(ownLayout, pendingLayoutEffects);
      enqueueEffects(ownEffect, pendingEffects);
    }
  }

  function componentSurface(fiber) {
    var holder = fiber.__holder;
    return holder ? surfaceNodes(holder.children) : (fiber.nodes || []);
  }

  function surfaceNodes(children) {
    var nodes = [];
    for (var i = 0; i < children.length; i++) {
      var c = children[i];
      if (c && c.nodes) {
        for (var j = 0; j < c.nodes.length; j++) {
          if (c.nodes[j]) nodes.push(c.nodes[j]);
        }
      }
    }
    return nodes;
  }

  function ensureHolder(fiber) {
    var holder = fiber.__holder;
    if (!holder) {
      holder = {
        type: null,
        props: {},
        key: null,
        ref: null,
        dom: null,
        nodes: [],
        children: [],
        hooks: null,
        parent: fiber,
        instance: null,
        __contexts: fiber.__contexts,
        __root: fiber.__root,
      };
      fiber.__holder = holder;
    }
    holder.parent = fiber;
    holder.__root = fiber.__root;
    holder.__contexts = fiber.__contexts;
    return holder;
  }

  /** Render a component's single output (may be an array) into its holder. */
  function renderChildIntoFiber(fiber, childEl) {
    var holder = ensureHolder(fiber);
    reconcileChildren(holder, childEl, findDomParent(fiber), false);
    fiber.nodes = surfaceNodes(holder.children);
  }

  function findDomParent(fiber) {
    var p = fiber.parent;
    while (p) {
      if (p.type === REACT_PORTAL_TYPE && p.props && p.props.container) return p.props.container;
      if (p.dom && p.dom.nodeType === 1) return p.dom;
      p = p.parent;
    }
    return (fiber.__root && fiber.__root.__container) || document.body;
  }

  function queueRef(fiber, value) {
    var prevRef = fiber.__prevRef || null;
    var nextRef = fiber.ref || null;
    if (prevRef && prevRef !== nextRef) {
      pendingRefDetach.push({ fiber: fiber, ref: prevRef, cleanup: fiber.__refCleanup });
      fiber.__prevRef = null;
      fiber.__prevRefVal = null;
      fiber.__refCleanup = null;
    }
    if (nextRef && (nextRef !== prevRef || value !== fiber.__prevRefVal)) {
      pendingRefAttach.push({ fiber: fiber, ref: nextRef, value: value });
    }
  }

  /* ---------------- props / DOM ---------------- */

  /**
   * Element factory with namespace awareness. React creates SVG/MathML
   * children with createElementNS — creating <svg>/<text>/<path> with plain
   * document.createElement produces HTMLUnknownElement-in-HTML-namespace
   * nodes that never render and have no SVG geometry API (getBBox,
   * getTotalLength, …). Tag-local names (a, title) stay in their parent
   * namespace, while <foreignObject> transitions back to HTML.
   */
  var SVG_NS = "http://www.w3.org/2000/svg";
  var MATHML_NS = "http://www.w3.org/1998/Math/MathML";
  var XLINK_NS = "http://www.w3.org/1999/xlink";
  var XML_NS = "http://www.w3.org/XML/1998/namespace";

  var SVG_TAGS = {
    svg: 1, animate: 1, animateMotion: 1, animateTransform: 1, circle: 1,
    clipPath: 1, defs: 1, desc: 1, ellipse: 1, feBlend: 1, feColorMatrix: 1,
    feComponentTransfer: 1, feComposite: 1, feConvolveMatrix: 1,
    feDiffuseLighting: 1, feDisplacementMap: 1, feDistantLight: 1,
    feDropShadow: 1, feFlood: 1, feFuncA: 1, feFuncB: 1, feFuncG: 1,
    feFuncR: 1, feGaussianBlur: 1, feImage: 1, feMerge: 1, feMergeNode: 1,
    feMorphology: 1, feOffset: 1, fePointLight: 1, feSpecularLighting: 1,
    feSpotLight: 1, feTile: 1, feTurbulence: 1, filter: 1, foreignObject: 1,
    g: 1, image: 1, line: 1, linearGradient: 1, marker: 1, mask: 1,
    metadata: 1, mpath: 1, path: 1, pattern: 1, polygon: 1, polyline: 1,
    radialGradient: 1, rect: 1, set: 1, stop: 1, switch: 1, symbol: 1,
    text: 1, textPath: 1, title: 1, tspan: 1, use: 1, view: 1
  };
  for (var svgKey in SVG_TAGS) SVG_TAGS[svgKey.toLowerCase()] = 1;

  var MATHML_TAGS = {
    math: 1, mrow: 1, mi: 1, mn: 1, mo: 1, ms: 1, mtext: 1, mfrac: 1,
    msqrt: 1, mroot: 1, mstyle: 1, merror: 1, mpadded: 1, mphantom: 1,
    mfenced: 1, menclose: 1, msub: 1, msup: 1, msubsup: 1, munder: 1,
    mover: 1, munderover: 1, mmultiscripts: 1, mtable: 1, mtr: 1, mtd: 1,
    maction: 1, semantics: 1
  };
  for (var mathKey in MATHML_TAGS) MATHML_TAGS[mathKey.toLowerCase()] = 1;

  /** Tags that stay HTML even inside SVG (foreignObject content) or that
      are tag-local between HTML and SVG (<a>, <title>, …). */
  var HTML_TAGS = {
    a: 1, abbr: 1, address: 1, article: 1, aside: 1, audio: 1, b: 1,
    bdi: 1, bdo: 1, blockquote: 1, br: 1, button: 1, canvas: 1, caption: 1,
    cite: 1, code: 1, col: 1, colgroup: 1, data: 1, datalist: 1, dd: 1,
    del: 1, details: 1, dfn: 1, dialog: 1, div: 1, dl: 1, dt: 1, em: 1,
    fieldset: 1, figcaption: 1, figure: 1, footer: 1, form: 1, h1: 1, h2: 1,
    h3: 1, h4: 1, h5: 1, h6: 1, header: 1, hr: 1, i: 1, iframe: 1, img: 1,
    input: 1, ins: 1, kbd: 1, label: 1, legend: 1, li: 1, main: 1, mark: 1,
    menu: 1, meter: 1, nav: 1, ol: 1, optgroup: 1, option: 1, output: 1,
    p: 1, picture: 1, pre: 1, progress: 1, q: 1, rp: 1, rt: 1, ruby: 1,
    s: 1, samp: 1, section: 1, select: 1, slot: 1, small: 1, source: 1,
    span: 1, strong: 1, sub: 1, summary: 1, sup: 1, table: 1, tbody: 1,
    td: 1, template: 1, textarea: 1, tfoot: 1, th: 1, thead: 1, time: 1,
    tr: 1, track: 1, u: 1, ul: 1, var: 1, video: 1, wbr: 1
  };

  function namespaceFor(type, parent) {
    var t = String(type);
    var lower = t.toLowerCase();
    var parentNs = parent && parent.namespaceURI;
    var parentTag = parent && parent.tagName ? String(parent.tagName).toLowerCase() : "";
    var inForeignObject = parentTag === "foreignobject";
    // Tag-local names shared between HTML and SVG stay in their parent
    // namespace, except directly inside <foreignObject> which switches to HTML.
    if (lower === "a" || lower === "title") {
      return parentNs === SVG_NS && !inForeignObject ? SVG_NS : null;
    }
    if (SVG_TAGS[t] || (SVG_TAGS[lower] && t !== lower)) return SVG_NS;
    if (MATHML_TAGS[t] || (MATHML_TAGS[lower] && t !== lower)) return MATHML_NS;
    if (t === lower && parentNs === SVG_NS && !inForeignObject && !HTML_TAGS[lower]) return SVG_NS;
    if (t === lower && parentNs === MATHML_NS && !HTML_TAGS[lower]) return MATHML_NS;
    return null;
  }

  function createElementForType(type, parent) {
    var ns = namespaceFor(type, parent);
    if (ns) {
      try { return document.createElementNS(ns, String(type)); } catch (ignore) {}
    }
    return document.createElement(String(type));
  }

  var SVG_ATTRS = {
    accentHeight: "accent-height", accentheight: "accent-height",
    alignmentBaseline: "alignment-baseline", alignmentbaseline: "alignment-baseline",
    arabicForm: "arabic-form", arabicform: "arabic-form",
    baselineShift: "baseline-shift", baselineshift: "baseline-shift",
    capHeight: "cap-height", capheight: "cap-height",
    clipPath: "clip-path", clippath: "clip-path",
    clipRule: "clip-rule", cliprule: "clip-rule",
    colorInterpolation: "color-interpolation", colorinterpolation: "color-interpolation",
    colorInterpolationFilters: "color-interpolation-filters",
    colorProfile: "color-profile", colorprofile: "color-profile",
    colorRendering: "color-rendering", colorrendering: "color-rendering",
    dominantBaseline: "dominant-baseline", dominantbaseline: "dominant-baseline",
    enableBackground: "enable-background", enablebackground: "enable-background",
    fillOpacity: "fill-opacity", fillopacity: "fill-opacity",
    fillRule: "fill-rule", fillrule: "fill-rule",
    floodColor: "flood-color", floodcolor: "flood-color",
    floodOpacity: "flood-opacity", floodopacity: "flood-opacity",
    fontFamily: "font-family", fontfamily: "font-family",
    fontSize: "font-size", fontsize: "font-size",
    fontSizeAdjust: "font-size-adjust", fontsizeadjust: "font-size-adjust",
    fontStretch: "font-stretch", fontstretch: "font-stretch",
    fontStyle: "font-style", fontstyle: "font-style",
    fontVariant: "font-variant", fontvariant: "font-variant",
    fontWeight: "font-weight", fontweight: "font-weight",
    glyphName: "glyph-name", glyphname: "glyph-name",
    glyphOrientationHorizontal: "glyph-orientation-horizontal",
    glyphOrientationVertical: "glyph-orientation-vertical",
    horizAdvX: "horiz-adv-x", horizadvx: "horiz-adv-x",
    horizOriginX: "horiz-origin-x", horizoriginx: "horiz-origin-x",
    imageRendering: "image-rendering", imagerendering: "image-rendering",
    letterSpacing: "letter-spacing", letterspacing: "letter-spacing",
    lightingColor: "lighting-color", lightingcolor: "lighting-color",
    markerEnd: "marker-end", markerend: "marker-end",
    markerMid: "marker-mid", markermid: "marker-mid",
    markerStart: "marker-start", markerstart: "marker-start",
    overlinePosition: "overline-position", overlineposition: "overline-position",
    overlineThickness: "overline-thickness", overlinethickness: "overline-thickness",
    paintOrder: "paint-order", paintorder: "paint-order",
    panose1: "panose-1", panose: "panose-1",
    pointerEvents: "pointer-events", pointerevents: "pointer-events",
    renderingIntent: "rendering-intent", renderingintent: "rendering-intent",
    shapeRendering: "shape-rendering", shaperendering: "shape-rendering",
    stopColor: "stop-color", stopcolor: "stop-color",
    stopOpacity: "stop-opacity", stopopacity: "stop-opacity",
    strikethroughPosition: "strikethrough-position", strikethroughposition: "strikethrough-position",
    strikethroughThickness: "strikethrough-thickness", strikethroughthickness: "strikethrough-thickness",
    strokeDasharray: "stroke-dasharray", strokedasharray: "stroke-dasharray",
    strokeDashoffset: "stroke-dashoffset", strokedashoffset: "stroke-dashoffset",
    strokeLinecap: "stroke-linecap", strokelinecap: "stroke-linecap",
    strokeLinejoin: "stroke-linejoin", strokelinejoin: "stroke-linejoin",
    strokeMiterlimit: "stroke-miterlimit", strokemiterlimit: "stroke-miterlimit",
    strokeOpacity: "stroke-opacity", strokeopacity: "stroke-opacity",
    strokeWidth: "stroke-width", strokewidth: "stroke-width",
    tabIndex: "tabindex", tabindex: "tabindex",
    textAnchor: "text-anchor", textanchor: "text-anchor",
    textDecoration: "text-decoration", textdecoration: "text-decoration",
    textRendering: "text-rendering", textrendering: "text-rendering",
    textLength: "textLength",
    markerWidth: "markerWidth", markerHeight: "markerHeight", markerUnits: "markerUnits",
    refX: "refX", refY: "refY",
    startOffset: "startOffset", lengthAdjust: "lengthAdjust",
    xChannelSelector: "xChannelSelector", yChannelSelector: "yChannelSelector",
    edgeMode: "edgeMode", keyPoints: "keyPoints", zoomAndPan: "zoomAndPan",
    baseProfile: "baseProfile", requiredFeatures: "requiredFeatures", viewTarget: "viewTarget",
    underlinePosition: "underline-position", underlineposition: "underline-position",
    underlineThickness: "underline-thickness", underlinethickness: "underline-thickness",
    unicodeBidi: "unicode-bidi", unicodedebi: "unicode-bidi",
    unicodeRange: "unicode-range", unicoderange: "unicode-range",
    unitsPerEm: "units-per-em", unitsperem: "units-per-em",
    vAlphabetic: "v-alphabetic", valphabetic: "v-alphabetic",
    vHanging: "v-hanging", vhanging: "v-hanging",
    vIdeographic: "v-ideographic", videographic: "v-ideographic",
    vMathematical: "v-mathematical", vmathematical: "v-mathematical",
    vectorEffect: "vector-effect", vectoreffect: "vector-effect",
    vertAdvY: "vert-adv-y", vertadvy: "vert-adv-y",
    vertOriginX: "vert-origin-x", vertoriginx: "vert-origin-x",
    vertOriginY: "vert-origin-y", vertoriginy: "vert-origin-y",
    wordSpacing: "word-spacing", wordspacing: "word-spacing",
    writingMode: "writing-mode", writingmode: "writing-mode",
    xHeight: "x-height", xheight: "x-height",
    xlinkActuate: "xlink:actuate", xlinkArcrole: "xlink:arcrole",
    xlinkHref: "xlink:href", xlinkRole: "xlink:role",
    xlinkShow: "xlink:show", xlinkTitle: "xlink:title",
    xlinkType: "xlink:type",
    xmlBase: "xml:base", xmlLang: "xml:lang", xmlSpace: "xml:space",
    xmlnsXlink: "xmlns:xlink",
    gradientTransform: "gradientTransform", gradientUnits: "gradientUnits",
    spreadMethod: "spreadMethod", transformOrigin: "transform-origin",
    viewBox: "viewBox", preserveAspectRatio: "preserveAspectRatio",
    pathLength: "pathLength", attributeName: "attributeName",
    attributeType: "attributeType", calcMode: "calcMode",
    keyTimes: "keyTimes", keySplines: "keySplines",
    repeatCount: "repeatCount", repeatDur: "repeatDur",
    requiredExtensions: "requiredExtensions", systemLanguage: "systemLanguage",
    clipPathUnits: "clipPathUnits", maskUnits: "maskUnits",
    maskContentUnits: "maskContentUnits", filterUnits: "filterUnits",
    primitiveUnits: "primitiveUnits", filterRes: "filterRes",
    patternContentUnits: "patternContentUnits", patternUnits: "patternUnits",
    patternTransform: "patternTransform", stdDeviation: "stdDeviation",
    surfaceScale: "surfaceScale", specularConstant: "specularConstant",
    specularExponent: "specularExponent", diffuseConstant: "diffuseConstant",
    kernelMatrix: "kernelMatrix", kernelUnitLength: "kernelUnitLength",
    targetX: "targetX", targetY: "targetY", order: "order",
    preserveAlpha: "preserveAlpha", pointsAtX: "pointsAtX",
    pointsAtY: "pointsAtY", pointsAtZ: "pointsAtZ",
    limitingConeAngle: "limitingConeAngle", azimuth: "azimuth",
    elevation: "elevation", baseFrequency: "baseFrequency",
    numOctaves: "numOctaves", seed: "seed", stitchTiles: "stitchTiles",
    tableValues: "tableValues", slope: "slope", intercept: "intercept",
    amplitude: "amplitude", exponent: "exponent", offset: "offset",
    crossOrigin: "crossorigin", referrerPolicy: "referrerpolicy",
    htmlFor: "for"
  };

  /** Enumerated HTML attributes that require explicit "true" / "false" strings. */
  var ENUMERATED_ATTRS = {
    draggable: "draggable",
    contentEditable: "contenteditable",
    contenteditable: "contenteditable",
    spellCheck: "spellcheck",
    spellcheck: "spellcheck",
    translate: "translate"
  };

  /** Boolean HTML attributes coerced via Boolean(v): truthy sets "", falsy removes. */
  var BOOLEAN_ATTRS = {
    disabled: "disabled",
    hidden: "hidden",
    readOnly: "readonly",
    readonly: "readonly",
    required: "required",
    checked: "checked",
    selected: "selected",
    multiple: "multiple",
    open: "open",
    loop: "loop",
    controls: "controls",
    playsInline: "playsinline",
    playsinline: "playsinline",
    noValidate: "novalidate",
    novalidate: "novalidate",
    formNoValidate: "formnovalidate",
    formnovalidate: "formnovalidate",
    reversed: "reversed",
    allowFullScreen: "allowfullscreen",
    allowfullscreen: "allowfullscreen",
    muted: "muted",
    autoPlay: "autoplay",
    autoplay: "autoplay",
    defer: "defer",
    async: "async",
    "default": "default",
    inert: "inert"
  };

  function isEventProp(k) {
    return k.length > 2 && k.charCodeAt(0) === 111 && k.charCodeAt(1) === 110 && k.charCodeAt(2) >= 65 && k.charCodeAt(2) <= 90;
  }

  /** Attribute name for a JSX prop on this element (React parity). */
  function attrNameFor(dom, name) {
    if (name === "className") return "class";
    if (name === "htmlFor") return "for";
    var ns = dom && dom.namespaceURI;
    if (ns === SVG_NS || ns === MATHML_NS) {
      var mapped = SVG_ATTRS[name];
      if (mapped) return mapped;
      if (name !== name.toLowerCase() && name.indexOf("data-") !== 0 && name.indexOf("aria-") !== 0) {
        return name.replace(/[A-Z]/g, function (ch) { return "-" + ch.toLowerCase(); });
      }
      return name;
    }
    return SVG_ATTRS[name] || name;
  }

  var RESERVED = {
    children: 1, key: 1, ref: 1, dangerouslySetInnerHTML: 1,
    __self: 1, __source: 1,
  };

  var DEFERRED_CONTROL = {
    value: 1, defaultValue: 1, checked: 1, defaultChecked: 1, selected: 1, autoFocus: 1
  };

  function applyProps(dom, oldProps, newProps, isNewDom) {
    var k;
    // Pass 1: remove props that disappeared or became undefined.
    for (k in oldProps) {
      if (!Object.prototype.hasOwnProperty.call(oldProps, k)) continue;
      if (RESERVED[k] || DEFERRED_CONTROL[k]) continue;
      if (newProps[k] !== undefined) continue;
      if (k === "className") dom.removeAttribute("class");
      else if (k === "style") dom.removeAttribute("style");
      else if (isEventProp(k)) removeEventListener(dom, k);
      else if (k === "htmlFor") dom.removeAttribute("for");
      else if (k === "muted") {
        setControlProp(dom, "muted", false);
        dom.removeAttribute("muted");
      } else if (k === "multiple") {
        setControlProp(dom, "multiple", false);
        dom.removeAttribute("multiple");
      } else if (ENUMERATED_ATTRS[k]) {
        dom.removeAttribute(ENUMERATED_ATTRS[k]);
      } else if (BOOLEAN_ATTRS[k]) {
        dom.removeAttribute(BOOLEAN_ATTRS[k]);
      } else {
        removeAttr(dom, attrNameFor(dom, k));
      }
    }

    // Apply type before min/max/step/value so <input type="range" ...> never clamps.
    if (Object.prototype.hasOwnProperty.call(newProps, "type") && newProps.type !== oldProps.type && newProps.type !== undefined) {
      if (newProps.type === false || newProps.type === null) dom.removeAttribute("type");
      else setAttr(dom, "type", newProps.type);
    }

    // Pass 2: apply added/changed props.
    for (k in newProps) {
      if (!Object.prototype.hasOwnProperty.call(newProps, k)) continue;
      if (RESERVED[k] || DEFERRED_CONTROL[k] || k === "type") continue;
      var v = newProps[k];
      var ov = oldProps[k];
      if (v === undefined) continue;
      if (v === ov) continue;
      if (k === "className") {
        if (v === false || v === null) dom.removeAttribute("class");
        else setAttr(dom, "class", v);
      } else if (k === "style") {
        applyStyle(dom, ov, v);
      } else if (k === "htmlFor") {
        if (v === false || v === null) dom.removeAttribute("for");
        else setAttr(dom, "for", v);
      } else if (isEventProp(k)) {
        if (typeof v === "function") addEventListener(dom, k, v);
        else removeEventListener(dom, k);
      } else if (k === "muted") {
        var isMuted = Boolean(v);
        setControlProp(dom, "muted", isMuted);
        if (isMuted) setAttr(dom, "muted", "");
        else dom.removeAttribute("muted");
      } else if (k === "multiple") {
        var isMult = Boolean(v);
        setControlProp(dom, "multiple", isMult);
        if (isMult) setAttr(dom, "multiple", "");
        else dom.removeAttribute("multiple");
      } else if (ENUMERATED_ATTRS[k]) {
        if (v === null) dom.removeAttribute(ENUMERATED_ATTRS[k]);
        else setAttr(dom, ENUMERATED_ATTRS[k], v === true ? "true" : v === false ? "false" : v);
      } else if (BOOLEAN_ATTRS[k]) {
        if (Boolean(v)) setAttr(dom, BOOLEAN_ATTRS[k], "");
        else dom.removeAttribute(BOOLEAN_ATTRS[k]);
      } else if (k.slice(0, 5) === "aria-" || k.slice(0, 5) === "data-") {
        if (v === null) dom.removeAttribute(k);
        else setAttr(dom, k, v === true ? "true" : v === false ? "false" : v);
      } else if (v === true) {
        setAttr(dom, attrNameFor(dom, k), "");
      } else if (v === false || v === null) {
        removeAttr(dom, attrNameFor(dom, k));
      } else {
        setAttr(dom, attrNameFor(dom, k), v);
      }
    }
  }

  function walkOptionNodes(node, fn) {
    if (!node || !node.childNodes) return;
    for (var i = 0; i < node.childNodes.length; i++) {
      var child = node.childNodes[i];
      if (!child || child.nodeType !== 1) continue;
      var tag = child.tagName ? String(child.tagName).toLowerCase() : "";
      if (tag === "option") fn(child);
      else if (tag === "optgroup") walkOptionNodes(child, fn);
    }
  }

  function optionValueOf(opt) {
    if (opt.value !== undefined) return String(opt.value);
    if (typeof opt.getAttribute === "function") {
      var attr = opt.getAttribute("value");
      if (attr !== null && attr !== undefined) return String(attr);
    } else if (opt.attrs && opt.attrs.value !== undefined) {
      return String(opt.attrs.value);
    }
    return String(opt.textContent || "");
  }

  function syncControlValue(dom, val, tagName) {
    var lower = tagName ? String(tagName).toLowerCase() : "";
    if (lower === "select" && (dom.multiple || Array.isArray(val))) {
      var wanted = Array.isArray(val) ? val.map(String) : (val == null ? [] : [String(val)]);
      if (dom.options && typeof dom.options.length === "number") {
        for (var i = 0; i < dom.options.length; i++) {
          var opt = dom.options[i];
          var sel = wanted.indexOf(optionValueOf(opt)) !== -1;
          if (opt.selected !== sel) setControlProp(opt, "selected", sel);
        }
      } else {
        walkOptionNodes(dom, function (opt) {
          var sel = wanted.indexOf(optionValueOf(opt)) !== -1;
          if (opt.selected !== sel) setControlProp(opt, "selected", sel);
        });
      }
      return;
    }
    var strVal = val == null ? "" : String(val);
    // Never overwrite dom.value when already equal — prevents cursor teleportation.
    if (dom.value !== strVal) setControlProp(dom, "value", strVal);
  }

  function ensureControlledRestoreListener(dom, isControlled) {
    if (!dom || typeof dom.addEventListener !== "function") return;
    var map = LISTENERS ? LISTENERS.get(dom) : null;
    var hasUserHandler = !!(map && (map.onChange || map.onInput || map.onChangeCapture || map.onInputCapture));
    if (isControlled && !hasUserHandler) {
      if (!dom.__guRestoreFn) {
        var fn = function () { scheduleControlledSync(dom); };
        dom.__guRestoreFn = fn;
        dom.addEventListener("input", fn, false);
        dom.addEventListener("change", fn, false);
      }
    } else if (dom.__guRestoreFn) {
      removeControlledRestoreListener(dom);
    }
  }

  function removeControlledRestoreListener(dom) {
    if (dom && dom.__guRestoreFn && typeof dom.removeEventListener === "function") {
      var fn = dom.__guRestoreFn;
      dom.__guRestoreFn = null;
      dom.removeEventListener("input", fn, false);
      dom.removeEventListener("change", fn, false);
    }
  }

  function applyControlProps(dom, oldProps, newProps, isNewDom, tagName) {
    if (!newProps) return;
    var hasVal = Object.prototype.hasOwnProperty.call(newProps, "value") && newProps.value !== undefined;
    var hasChecked = Object.prototype.hasOwnProperty.call(newProps, "checked") && newProps.checked !== undefined;
    var hasSelected = Object.prototype.hasOwnProperty.call(newProps, "selected") && newProps.selected !== undefined;

    if (hasVal) {
      syncControlValue(dom, newProps.value, tagName);
    } else if (oldProps && Object.prototype.hasOwnProperty.call(oldProps, "value") && oldProps.value !== undefined) {
      syncControlValue(dom, "", tagName);
    } else if (isNewDom && newProps.defaultValue !== undefined && newProps.defaultValue !== null) {
      syncControlValue(dom, newProps.defaultValue, tagName);
    }

    if (hasChecked) {
      var nextChecked = Boolean(newProps.checked);
      if (dom.checked !== nextChecked) setControlProp(dom, "checked", nextChecked);
    } else if (oldProps && Object.prototype.hasOwnProperty.call(oldProps, "checked") && oldProps.checked !== undefined) {
      if (dom.checked !== false) setControlProp(dom, "checked", false);
    } else if (isNewDom && newProps.defaultChecked !== undefined && newProps.defaultChecked !== null) {
      var defChecked = Boolean(newProps.defaultChecked);
      if (dom.checked !== defChecked) setControlProp(dom, "checked", defChecked);
    }

    if (hasSelected) {
      var nextSel = Boolean(newProps.selected);
      if (dom.selected !== nextSel) setControlProp(dom, "selected", nextSel);
    } else if (oldProps && Object.prototype.hasOwnProperty.call(oldProps, "selected") && oldProps.selected !== undefined) {
      if (dom.selected !== false) setControlProp(dom, "selected", false);
    }

    var lower = tagName ? String(tagName).toLowerCase() : "";
    if (lower === "input" || lower === "textarea" || lower === "select") {
      ensureControlledRestoreListener(dom, hasVal || hasChecked);
    }
  }

  function setControlProp(dom, k, v) {
    try { dom[k] = v; } catch (ignore) {}
  }

  function setAttr(dom, name, v) {
    try {
      if (name.slice(0, 6) === "xlink:" && typeof dom.setAttributeNS === "function") {
        dom.setAttributeNS(XLINK_NS, name, String(v));
        return;
      }
      if (name.slice(0, 4) === "xml:" && typeof dom.setAttributeNS === "function") {
        dom.setAttributeNS(XML_NS, name, String(v));
        return;
      }
      dom.setAttribute(name, String(v));
    } catch (ignore) {}
  }

  function removeAttr(dom, name) {
    try {
      if (name.slice(0, 6) === "xlink:" && typeof dom.removeAttributeNS === "function") {
        dom.removeAttributeNS(XLINK_NS, name.slice(6));
        return;
      }
      if (name.slice(0, 4) === "xml:" && typeof dom.removeAttributeNS === "function") {
        dom.removeAttributeNS(XML_NS, name.slice(4));
        return;
      }
      dom.removeAttribute(name);
    } catch (ignore) {}
  }

  /* ---------------- events / SyntheticEvent ---------------- */

  var LISTENERS = typeof WeakMap !== "undefined" ? new WeakMap() : null;
  var EVENT_STATE = typeof WeakMap !== "undefined" ? new WeakMap() : null;

  function noop() {}
  function returnTrue() { return true; }

  function wrapEvent(e) {
    if (!e || typeof e !== "object") return e;
    var state = EVENT_STATE ? EVENT_STATE.get(e) : null;
    if (!state) {
      state = { defaultPrevented: !!e.defaultPrevented, propagationStopped: false };
      if (EVENT_STATE) EVENT_STATE.set(e, state);
    }
    var overrides = {
      nativeEvent: e,
      persist: noop,
      isPersistent: returnTrue,
      isDefaultPrevented: function () { return state.defaultPrevented || !!e.defaultPrevented; },
      isPropagationStopped: function () { return state.propagationStopped; },
      preventDefault: function () {
        state.defaultPrevented = true;
        if (typeof e.preventDefault === "function") e.preventDefault();
      },
      stopPropagation: function () {
        state.propagationStopped = true;
        if (typeof e.stopPropagation === "function") e.stopPropagation();
      },
      stopImmediatePropagation: function () {
        state.propagationStopped = true;
        if (typeof e.stopImmediatePropagation === "function") e.stopImmediatePropagation();
      },
    };
    if (typeof Proxy === "function") {
      return new Proxy(e, {
        get: function (target, prop) {
          if (Object.prototype.hasOwnProperty.call(overrides, prop)) return overrides[prop];
          var val = target[prop];
          return typeof val === "function" ? val.bind(target) : val;
        },
        has: function (target, prop) {
          return Object.prototype.hasOwnProperty.call(overrides, prop) || (prop in target);
        },
        set: function (target, prop, value) {
          try { target[prop] = value; } catch (ignore) {}
          return true;
        },
      });
    }
    return e;
  }

  function controlSnapshot(el) {
    if (!el || typeof el !== "object") return undefined;
    var type = el.type ? String(el.type).toLowerCase() : "";
    if (type === "checkbox" || type === "radio") return "c:" + Boolean(el.checked);
    var tag = el.tagName ? String(el.tagName).toLowerCase() : "";
    if (tag === "select" && el.multiple) {
      var vals = [];
      if (el.options && typeof el.options.length === "number") {
        for (var i = 0; i < el.options.length; i++) {
          if (el.options[i].selected) vals.push(optionValueOf(el.options[i]));
        }
      } else {
        walkOptionNodes(el, function (opt) {
          if (opt.selected) vals.push(optionValueOf(opt));
        });
      }
      return "m:" + vals.join("\u0000");
    }
    if ("value" in el) return "v:" + String(el.value);
    if ("checked" in el) return "c:" + Boolean(el.checked);
    return undefined;
  }

  function parseEventProp(prop) {
    var capture = false;
    var raw = prop.slice(2);
    if (raw.length > 7 && raw.slice(-7) === "Capture") {
      capture = true;
      raw = raw.slice(0, -7);
    }
    var name = raw.toLowerCase();
    if (name === "doubleclick") name = "dblclick";
    else if (name === "focus") name = "focusin";
    else if (name === "blur") name = "focusout";
    return { ev: name, capture: capture, isChange: name === "change", isInput: name === "input" };
  }

  function getListenerMap(dom, create) {
    if (LISTENERS) {
      var map = LISTENERS.get(dom);
      if (!map && create) {
        map = {};
        LISTENERS.set(dom, map);
      }
      return map;
    }
    if (!dom.__guListeners && create) dom.__guListeners = {};
    return dom.__guListeners || null;
  }

  function addEventListener(dom, prop, fn) {
    var map = getListenerMap(dom, true);
    if (map[prop]) {
      map[prop].fn = fn;
      return;
    }
    var info = parseEventProp(prop);

    if (info.ev === "keydown" || info.ev === "keyup") {
      dom.__guKeyCount = (dom.__guKeyCount || 0) + 1;
      dom.__guHasKey = true;
    }

    var bindings = [];
    var entry = { ev: info.ev, fn: fn, bindings: bindings };
    if (info.isChange) {
      // React parity: onChange fires on live "input" edits AND supports
      // programmatic "change" events without double-firing when a browser
      // dispatches input followed immediately by change for the same edit.
      var lastTarget = null;
      var lastSnap = undefined;
      var hadInput = false;

      var onInputForChange = function (e) {
        var target = (e && e.target && e.target.nodeType === 1) ? e.target : dom;
        var snapTarget = (e && e.target) ? e.target : dom;
        lastTarget = target;
        lastSnap = controlSnapshot(snapTarget);
        hadInput = true;
        try {
          entry.fn.call(this, wrapEvent(e));
        } finally {
          scheduleControlledSync(dom);
          if (e && e.target && e.target !== dom) scheduleControlledSync(e.target);
        }
      };

      var onCommitChange = function (e) {
        var target = (e && e.target && e.target.nodeType === 1) ? e.target : dom;
        var snapTarget = (e && e.target) ? e.target : dom;
        var snap = controlSnapshot(snapTarget);
        if (hadInput && target === lastTarget && snap === lastSnap) {
          hadInput = false;
          scheduleControlledSync(dom);
          if (e && e.target && e.target !== dom) scheduleControlledSync(e.target);
          return;
        }
        hadInput = false;
        try {
          entry.fn.call(this, wrapEvent(e));
        } finally {
          scheduleControlledSync(dom);
          if (e && e.target && e.target !== dom) scheduleControlledSync(e.target);
        }
      };

      dom.addEventListener("input", onInputForChange, info.capture);
      dom.addEventListener("change", onCommitChange, info.capture);
      bindings.push({ ev: "input", wrapper: onInputForChange, capture: info.capture });
      bindings.push({ ev: "change", wrapper: onCommitChange, capture: info.capture });
    } else if (info.isInput) {
      var inputWrapper = function (e) {
        try {
          entry.fn.call(this, wrapEvent(e));
        } finally {
          scheduleControlledSync(dom);
          if (e && e.target && e.target !== dom) scheduleControlledSync(e.target);
        }
      };
      dom.addEventListener("input", inputWrapper, info.capture);
      bindings.push({ ev: "input", wrapper: inputWrapper, capture: info.capture });
    } else {
      var wrapper = function (e) {
        return entry.fn.call(this, wrapEvent(e));
      };
      dom.addEventListener(info.ev, wrapper, info.capture);
      bindings.push({ ev: info.ev, wrapper: wrapper, capture: info.capture });
    }

    map[prop] = entry;
  }

  function removeEventListener(dom, prop) {
    var map = getListenerMap(dom, false);
    if (!map || !map[prop]) return;
    var entry = map[prop];
    delete map[prop];
    if (entry.ev === "keydown" || entry.ev === "keyup") {
      dom.__guKeyCount = Math.max(0, (dom.__guKeyCount || 1) - 1);
      dom.__guHasKey = dom.__guKeyCount > 0;
    }
    for (var i = 0; i < entry.bindings.length; i++) {
      var b = entry.bindings[i];
      dom.removeEventListener(b.ev, b.wrapper, b.capture);
    }
  }

  // Standard React 18 unitless CSS properties: every other numeric value in a
  // style object gets a "px" suffix so style={{ width: 320, gap: 12 }} works.
  var UNITLESS_CSS = {
    animationIterationCount: 1, aspectRatio: 1, borderImageOutset: 1,
    borderImageSlice: 1, borderImageWidth: 1, boxFlex: 1, boxFlexGroup: 1,
    boxOrdinalGroup: 1, columnCount: 1, columns: 1, flex: 1, flexGrow: 1,
    flexPositive: 1, flexShrink: 1, flexNegative: 1, flexOrder: 1,
    gridArea: 1, gridRow: 1, gridRowEnd: 1, gridRowSpan: 1, gridRowStart: 1,
    gridColumn: 1, gridColumnEnd: 1, gridColumnSpan: 1, gridColumnStart: 1,
    fontWeight: 1, lineClamp: 1, lineHeight: 1, opacity: 1, order: 1,
    orphans: 1, scale: 1, tabSize: 1, widows: 1, zIndex: 1, zoom: 1,
    fillOpacity: 1, floodOpacity: 1, stopOpacity: 1, strokeDasharray: 1,
    strokeDashoffset: 1, strokeMiterlimit: 1, strokeOpacity: 1, strokeWidth: 1,
    WebkitLineClamp: 1, webkitLineClamp: 1,
    WebkitFlex: 1, WebkitFlexGrow: 1, WebkitFlexShrink: 1, WebkitOrder: 1,
    WebkitColumnCount: 1, MozColumnCount: 1
  };

  function formatStyleValue(k, v) {
    if (typeof v === "number") {
      if (!isFinite(v)) return "";
      if (k.slice(0, 2) === "--" || UNITLESS_CSS[k]) return String(v);
      return v + "px";
    }
    return String(v);
  }

  function applyStyle(dom, oldV, newV) {
    // SVG/MathML elements have no CSSStyleDeclaration in every engine;
    // style there is an SVGAnimatedString. Never write through it.
    var css = dom.style;
    if (!css) {
      if (typeof newV === "string") setAttr(dom, "style", newV);
      else if (newV && typeof newV === "object") {
        var flat = "";
        for (var sk in newV) {
          if (!Object.prototype.hasOwnProperty.call(newV, sk)) continue;
          if (newV[sk] === null || newV[sk] === undefined || newV[sk] === false) continue;
          var cssKey = sk.slice(0, 2) === "--" ? sk : sk.replace(/[A-Z]/g, function (ch) { return "-" + ch.toLowerCase(); });
          flat += cssKey + ":" + formatStyleValue(sk, newV[sk]) + ";";
        }
        if (flat) setAttr(dom, "style", flat);
        else dom.removeAttribute("style");
      } else dom.removeAttribute("style");
      return;
    }
    if (typeof newV === "string") {
      css.cssText = newV;
      return;
    }
    if (typeof oldV === "string") css.cssText = "";
    if (!newV || typeof newV !== "object") {
      dom.removeAttribute("style");
      return;
    }
    if (oldV && typeof oldV === "object") {
      for (var ok in oldV) {
        if (!Object.prototype.hasOwnProperty.call(oldV, ok)) continue;
        if (newV[ok] === undefined) {
          if (ok.slice(0, 2) === "--") css.removeProperty(ok);
          else css[ok] = "";
        }
      }
    }
    for (var k in newV) {
      if (!Object.prototype.hasOwnProperty.call(newV, k)) continue;
      var v = newV[k];
      if (v === null || v === undefined || v === false) {
        if (k.slice(0, 2) === "--") css.removeProperty(k);
        else css[k] = "";
      } else if (k.slice(0, 2) === "--") {
        css.setProperty(k, String(v));
      } else {
        css[k] = formatStyleValue(k, v);
      }
    }
  }

  function setRef(ref, value) {
    if (!ref) return undefined;
    if (typeof ref === "function") return ref(value);
    if (typeof ref === "object") ref.current = value;
    return undefined;
  }

  /* ---------------- legacy ReactDOM & createPortal ---------------- */

  var legacyRoots = [];

  function legacyRender(element, container) {
    var entry = null;
    for (var i = 0; i < legacyRoots.length; i++) {
      if (legacyRoots[i].container === container) entry = legacyRoots[i];
    }
    if (!entry) {
      entry = { container: container, root: createRoot(container) };
      legacyRoots.push(entry);
    }
    entry.root.render(element);
  }

  function unmountComponentAtNode(container) {
    for (var i = legacyRoots.length - 1; i >= 0; i--) {
      if (legacyRoots[i].container === container) {
        legacyRoots[i].root.unmount();
        legacyRoots.splice(i, 1);
        return true;
      }
    }
    return false;
  }

  function createPortal(children, container, key) {
    return {
      $$typeof: REACT_PORTAL_TYPE,
      type: REACT_PORTAL_TYPE,
      key: key != null ? "" + key : null,
      ref: null,
      props: { children: children, container: container },
    };
  }

  /* ---------------- exports ---------------- */

  var React = {
    version: "18.3.1-gu",
    Children: Children,
    Component: Component,
    PureComponent: PureComponent,
    Fragment: Fragment,
    StrictMode: StrictMode,
    Suspense: Suspense,
    createElement: createElement,
    cloneElement: cloneElement,
    createContext: createContext,
    createRef: createRef,
    isValidElement: isValidElement,
    jsx: jsx,
    jsxs: jsx,
    jsxDEV: jsx,
    __jsx: jsx,
    forwardRef: forwardRef,
    memo: memo,
    useState: useState,
    useReducer: useReducer,
    useEffect: useEffect,
    useLayoutEffect: useLayoutEffect,
    useInsertionEffect: useInsertionEffect,
    useMemo: useMemo,
    useCallback: useCallback,
    useRef: useRef,
    useContext: useContext,
    useId: useId,
    useDebugValue: useDebugValue,
    useImperativeHandle: useImperativeHandle,
    useTransition: useTransition,
    useDeferredValue: useDeferredValue,
    useSyncExternalStore: useSyncExternalStore,
    startTransition: startTransition,
    flushSync: flushSync,
  };

  var ReactDOM = {
    version: React.version,
    render: legacyRender,
    unmountComponentAtNode: unmountComponentAtNode,
    createPortal: createPortal,
    flushSync: flushSync,
  };

  var ReactDOMClient = {
    createRoot: createRoot,
    hydrateRoot: function (container, element) {
      var root = createRoot(container);
      root.render(element);
      return root;
    },
  };

  Object.freeze(React);
  Object.freeze(ReactDOM);
  Object.freeze(ReactDOMClient);

  function defineReadOnlyGlobal(name, value) {
    try {
      Object.defineProperty(window, name, {
        value: value,
        writable: false,
        enumerable: true,
        configurable: false,
      });
    } catch (_) {
      window[name] = value;
    }
  }
  defineReadOnlyGlobal("React", React);
  defineReadOnlyGlobal("ReactDOM", ReactDOM);
  defineReadOnlyGlobal("ReactDOMClient", ReactDOMClient);
  // Import-free hooks for models that skip the react import line.
  window.useState = useState;
  window.useReducer = useReducer;
  window.useEffect = useEffect;
  window.useLayoutEffect = useLayoutEffect;
  window.useInsertionEffect = useInsertionEffect;
  window.useMemo = useMemo;
  window.useCallback = useCallback;
  window.useRef = useRef;
  window.useContext = useContext;
  window.useId = useId;
  window.Fragment = Fragment;
})();`;
