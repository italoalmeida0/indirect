package main

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"indirect/indirect-code-daemon/packages/plugins"
)

//go:embed all:builtin_plugins
var builtinPluginsFS embed.FS

var (
	builtinPluginsTestMu       sync.RWMutex
	builtinPluginsTestOverride func() []*plugins.Plugin
)

// setBuiltinPluginsOverride allows tests to register synthetic built-in
// plugins without mutating the embedded directory tree.
func setBuiltinPluginsOverride(fn func() []*plugins.Plugin) func() {
	builtinPluginsTestMu.Lock()
	prev := builtinPluginsTestOverride
	builtinPluginsTestOverride = fn
	builtinPluginsTestMu.Unlock()
	return func() {
		builtinPluginsTestMu.Lock()
		builtinPluginsTestOverride = prev
		builtinPluginsTestMu.Unlock()
	}
}

// loadBuiltinPlugins materializes any embedded built-in plugin directories
// (subdirectories under builtin_plugins/ containing plugin.json) into a
// root-shared cache directory and loads them with ScopeBuiltin / IsBuiltin.
// Existing builtin_skills/*.js are untouched.
func loadBuiltinPlugins(rootDir string) []*plugins.Plugin {
	builtinPluginsTestMu.RLock()
	override := builtinPluginsTestOverride
	builtinPluginsTestMu.RUnlock()
	if override != nil {
		list := override()
		for _, p := range list {
			if p != nil {
				p.Scope = plugins.ScopeBuiltin
				p.IsBuiltin = true
			}
		}
		return list
	}

	entries, err := fs.ReadDir(builtinPluginsFS, "builtin_plugins")
	if err != nil || len(entries) == 0 {
		return nil
	}
	var dirs []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || !plugins.IsValidInstallDir(e.Name()) {
			continue
		}
		if _, err := fs.Stat(builtinPluginsFS, "builtin_plugins/"+e.Name()+"/plugin.json"); err != nil {
			continue
		}
		dirs = append(dirs, e.Name())
	}
	if len(dirs) == 0 {
		return nil
	}
	sort.Strings(dirs)

	cacheRoot := filepath.Join(rootDir, "builtin_plugins")
	var out []*plugins.Plugin
	for _, dir := range dirs {
		dst := filepath.Join(cacheRoot, dir)
		if err := extractEmbeddedPluginDir("builtin_plugins/"+dir, dst); err != nil {
			continue
		}
		p := plugins.LoadPlugin(dst, plugins.ScopeBuiltin, false)
		p.Dir = dir
		p.Scope = plugins.ScopeBuiltin
		p.IsBuiltin = true
		out = append(out, p)
	}
	return out
}

func extractEmbeddedPluginDir(srcRoot, dstRoot string) error {
	if err := os.MkdirAll(dstRoot, 0o700); err != nil {
		return err
	}
	return fs.WalkDir(builtinPluginsFS, srcRoot, func(curr string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel := strings.TrimPrefix(curr, srcRoot)
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" {
			return nil
		}
		target := filepath.Join(dstRoot, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := builtinPluginsFS.ReadFile(curr)
		if err != nil {
			return err
		}
		if existing, err := os.ReadFile(target); err == nil && string(existing) == string(data) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}
