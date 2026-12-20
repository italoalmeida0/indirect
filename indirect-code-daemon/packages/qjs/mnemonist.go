package qjs

// mnemonist.go retains thin delegation helpers for mnemonist callers; the
// unified lazy gzip-compressed Yomgui bundle registry (mnemonist, obliterator,
// pandemonium, graphology + graphology-library, talisman) lives in yomgui.go.

func isMnemonistNamespace(spec string) bool {
	return isYomguiNamespace(spec)
}

func canonicalMnemonistName(spec string) (string, bool) {
	canon, _, ok := canonicalYomguiName(spec)
	return canon, ok
}

func mnemonistESMSource(canon string) (string, error) {
	return yomguiESMSource(canon)
}
