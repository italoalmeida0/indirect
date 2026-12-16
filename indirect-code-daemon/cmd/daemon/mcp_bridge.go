package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/mcp"
)

// sessionMCPHost adapts mcpSupervisor + pluginsActor to tools.MCPHost for a
// single session working directory, enforcing live workspace trust and
// enablement checks on every tool/resource invocation.
type sessionMCPHost struct {
	sup        *mcpSupervisor
	plugins    *pluginsActor
	sessionCWD string
}

func newSessionMCPHost(sup *mcpSupervisor, plugins *pluginsActor, sessionCWD string) *sessionMCPHost {
	return &sessionMCPHost{
		sup:        sup,
		plugins:    plugins,
		sessionCWD: sessionCWD,
	}
}

// ActiveServersForSession returns all connected, currently-enabled MCP servers
// visible to sessionCWD, enforcing live Workspace Trust checks for workspace-
// scoped servers. Deterministic sorted order preserves prompt-cache stability.
func ActiveServersForSession(sup *mcpSupervisor, pa *pluginsActor, sessionCWD string) []*mcpServerSnapshot {
	if sup == nil {
		return nil
	}
	mcpSnap := sup.Snapshot()
	if len(mcpSnap.Servers) == 0 {
		return nil
	}

	var plugSnap *pluginSnapshot
	if pa != nil {
		plugSnap = pa.Snapshot()
	}

	canonCWD := ""
	if strings.TrimSpace(sessionCWD) != "" {
		if c, err := canonicalTrustPath(sessionCWD); err == nil {
			canonCWD = c
		}
	}

	trustCache := map[string]bool{}
	isWorkspaceTrusted := func(wsPath string) bool {
		if wsPath == "" {
			return true
		}
		if v, ok := trustCache[wsPath]; ok {
			return v
		}
		trusted := false
		if pa != nil {
			trusted = pa.EvaluateTrust(wsPath).Trusted
		}
		trustCache[wsPath] = trusted
		return trusted
	}

	var out []*mcpServerSnapshot
	for _, srv := range mcpSnap.Servers {
		if srv == nil || srv.Status != "connected" || !srv.Spec.Enabled {
			continue
		}
		if plugSnap != nil {
			if desired, ok := plugSnap.DesiredByID[srv.Spec.ID]; !ok || !desired.Enabled {
				continue
			}
		}
		if srv.Spec.WorkspacePath != "" {
			if canonCWD == "" || !pathWithinOrEqual(srv.Spec.WorkspacePath, canonCWD) {
				continue
			}
			if !isWorkspaceTrusted(srv.Spec.WorkspacePath) {
				continue
			}
		}
		out = append(out, srv)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Spec.Name != out[j].Spec.Name {
			return out[i].Spec.Name < out[j].Spec.Name
		}
		return out[i].Spec.ID < out[j].Spec.ID
	})
	return out
}

// ResolveServerForSession resolves serverRef (exact ID or logical Name) against
// the live active servers visible to sessionCWD. When both a global and a
// workspace server share the same Name, the workspace server wins.
func ResolveServerForSession(sup *mcpSupervisor, pa *pluginsActor, sessionCWD, serverRef string) (*mcpServerSnapshot, bool) {
	ref := strings.TrimSpace(serverRef)
	if ref == "" {
		return nil, false
	}
	active := ActiveServersForSession(sup, pa, sessionCWD)
	var byName *mcpServerSnapshot
	for _, srv := range active {
		if srv.Spec.ID == ref {
			return srv, true
		}
		if srv.Spec.Name == ref {
			if byName == nil || (srv.Spec.WorkspacePath != "" && byName.Spec.WorkspacePath == "") {
				byName = srv
			}
		}
	}
	if byName != nil {
		return byName, true
	}
	return nil, false
}

// disambiguateGlobalMCPWireName deterministically derives a globally unique
// wire tool name (`mcp_...`, <= 64 bytes) when two active MCP servers produce
// colliding per-server wire names (e.g. server "foo" tool "bar_baz" vs server
// "foo_bar" tool "baz", or global "github" vs workspace "github").
func disambiguateGlobalMCPWireName(baseWire, serverID, remoteToolName string, used map[string]bool) string {
	sum := sha256.Sum256([]byte(serverID + "\x00" + remoteToolName))
	tag := hex.EncodeToString(sum[:4]) // 8 hex chars
	prefix := baseWire
	if !strings.HasPrefix(prefix, "mcp_") {
		prefix = "mcp_" + prefix
	}
	const maxLen = 64
	if len(prefix) > maxLen-9 {
		prefix = prefix[:maxLen-9]
	}
	prefix = strings.TrimRight(prefix, "_")
	cand := prefix + "_" + tag
	for i := 2; used[cand]; i++ {
		suf := "_" + tag + "_" + strconv.Itoa(i)
		p := prefix
		if len(p)+len(suf) > maxLen {
			p = strings.TrimRight(p[:maxLen-len(suf)], "_")
		}
		cand = p + suf
	}
	return cand
}

// buildGlobalEagerWireBindings assigns globally unique wire names across all
// active servers in deterministic sorted order, returning both the per-server
// tool wire names (keyed by serverID+"\x00"+remoteToolName) and the exact
// wireName -> mcpToolBinding map. Used by BOTH ComputeCustomizationBudget and
// ResolveEagerWireTool so approval evaluation and tool registration can never
// diverge across colliding servers.
func buildGlobalEagerWireBindings(servers []*mcpServerSnapshot) (wireByTool map[string]string, bindings map[string]mcpToolBinding) {
	sorted := make([]*mcpServerSnapshot, 0, len(servers))
	for _, s := range servers {
		if s != nil {
			sorted = append(sorted, s)
		}
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Spec.Name != sorted[j].Spec.Name {
			return sorted[i].Spec.Name < sorted[j].Spec.Name
		}
		return sorted[i].Spec.ID < sorted[j].Spec.ID
	})

	wireByTool = make(map[string]string)
	bindings = make(map[string]mcpToolBinding)
	usedWire := make(map[string]bool)

	// Pass 1: assign globally unique wire names for all enabled non-AppOnly eager tools.
	for _, srv := range sorted {
		for _, rt := range srv.Tools {
			if !rt.Enabled || rt.Tool.AppOnly || !rt.Eager {
				continue
			}
			wireName := rt.WireName
			if wireName == "" {
				wireName = mcp.SanitizeMCPName(srv.Spec.Name, rt.Tool.Name)
			}
			if usedWire[wireName] {
				wireName = disambiguateGlobalMCPWireName(wireName, srv.Spec.ID, rt.Tool.Name, usedWire)
			}
			usedWire[wireName] = true
			wireByTool[srv.Spec.ID+"\x00"+rt.Tool.Name] = wireName
			bindings[wireName] = mcpToolBinding{
				WireName:       wireName,
				ServerID:       srv.Spec.ID,
				ServerName:     srv.Spec.Name,
				RemoteToolName: rt.Tool.Name,
				WorkspaceKey:   srv.Spec.WorkspaceKey,
				WorkspacePath:  srv.Spec.WorkspacePath,
				IsWorkspace:    srv.Spec.WorkspaceKey != "",
				Background:     rt.Background,
				UIResourceURI:  rt.Tool.UIResourceURI,
			}
		}
	}

	// Pass 2: include any remaining non-colliding server WireBindings so callers
	// resolving a valid non-eager wire name still get a deterministic binding.
	for _, srv := range sorted {
		for w, b := range srv.WireBindings {
			if !usedWire[w] {
				usedWire[w] = true
				bindings[w] = b
			}
		}
	}
	return wireByTool, bindings
}

// ResolveEagerWireTool maps an eager wire name (`mcp_<srv>_<tool>`) to its
// structured (serverID, serverName, remoteToolName) binding without ever
// splitting the name on `_`, using the exact same cross-server disambiguation
// as ComputeCustomizationBudget.
func ResolveEagerWireTool(sup *mcpSupervisor, pa *pluginsActor, sessionCWD, wireName string) (mcpToolBinding, bool) {
	if wireName == "" {
		return mcpToolBinding{}, false
	}
	_, bindings := buildGlobalEagerWireBindings(ActiveServersForSession(sup, pa, sessionCWD))
	b, ok := bindings[wireName]
	return b, ok
}

// ValidateLiveMCPCall performs a live mid-turn re-check of server enablement,
// workspace trust (SHA-256 digest verification), tool enablement, and AppOnly
// visibility. Called both at approval evaluation AND right before execution.
func ValidateLiveMCPCall(sup *mcpSupervisor, pa *pluginsActor, sessionCWD, serverRef, toolName string) (*mcpServerSnapshot, *mcpResolvedTool, error) {
	if sup == nil {
		return nil, nil, fmt.Errorf("MCP subsystem unavailable")
	}
	srv, ok := ResolveServerForSession(sup, pa, sessionCWD, serverRef)
	if !ok {
		// Provide an actionable error if the server exists but is disabled,
		// auth_needed, or untrusted.
		mcpSnap := sup.Snapshot()
		for _, cand := range mcpSnap.Servers {
			if cand.Spec.ID == serverRef || cand.Spec.Name == serverRef {
				switch cand.Status {
				case "auth_needed":
					return nil, nil, fmt.Errorf("%w: MCP server %q requires authentication", mcp.ErrUnauthorized, cand.Spec.Name)
				case "trust_required":
					return nil, nil, fmt.Errorf("MCP server %q requires workspace trust", cand.Spec.Name)
				case "reapproval_required":
					return nil, nil, fmt.Errorf("MCP server %q requires workspace re-approval because .indirect/ files changed", cand.Spec.Name)
				case "setup_needed":
					return nil, nil, fmt.Errorf("MCP server %q requires configuration of missing variables", cand.Spec.Name)
				case "disabled":
					return nil, nil, fmt.Errorf("MCP server %q is disabled", cand.Spec.Name)
				default:
					return nil, nil, fmt.Errorf("MCP server %q is not connected (status: %s)", cand.Spec.Name, cand.Status)
				}
			}
		}
		return nil, nil, fmt.Errorf("MCP server %q is not connected or unavailable in this workspace", serverRef)
	}

	// Re-verify live Workspace Trust against disk digests right now (closes TOCTOU).
	if srv.Spec.WorkspacePath != "" && pa != nil {
		trust := pa.EvaluateTrust(srv.Spec.WorkspacePath)
		if !trust.Trusted {
			return nil, nil, fmt.Errorf("workspace trust revoked or .indirect/ files changed for MCP server %q", srv.Spec.Name)
		}
	}

	if toolName == "" {
		return srv, nil, nil
	}
	rt, exists := srv.ToolsByName[toolName]
	if !exists {
		return srv, nil, fmt.Errorf("MCP tool %q not found on server %q", toolName, srv.Spec.Name)
	}
	if rt.Tool.AppOnly {
		return srv, nil, fmt.Errorf("MCP tool %s/%s is app-only and cannot be called by the model", srv.Spec.Name, toolName)
	}
	if !rt.Enabled {
		return srv, nil, fmt.Errorf("MCP tool %s/%s is disabled", srv.Spec.Name, toolName)
	}
	return srv, &rt, nil
}

// ServerCallTimeout returns the effective call timeout for serverRef so the
// turn watchdog can extend its declared tool wait window accurately.
func ServerCallTimeout(sup *mcpSupervisor, pa *pluginsActor, sessionCWD, serverRef string) time.Duration {
	srv, ok := ResolveServerForSession(sup, pa, sessionCWD, serverRef)
	if !ok {
		return mcp.DefaultCallTimeout
	}
	if srv.TimeoutSeconds > 0 {
		return time.Duration(srv.TimeoutSeconds) * time.Second
	}
	if srv.TimeoutSeconds < 0 {
		return 30 * time.Minute
	}
	return mcp.DefaultCallTimeout
}

// ---- tools.MCPHost implementation ----

func (h *sessionMCPHost) ToolSchema(serverName, toolName string) (tools.MCPToolInfo, error) {
	srv, rt, err := ValidateLiveMCPCall(h.sup, h.plugins, h.sessionCWD, serverName, toolName)
	if err != nil {
		return tools.MCPToolInfo{}, err
	}
	return tools.MCPToolInfo{
		ServerID:       srv.Spec.ID,
		ServerName:     srv.Spec.Name,
		RemoteToolName: rt.Tool.Name,
		WireName:       rt.WireName,
		Description:    rt.Tool.Description,
		InputSchema:    rt.Tool.InputSchema,
		UIResourceURI:  rt.Tool.UIResourceURI,
		HasUI:          rt.Tool.HasUI,
		AppOnly:        rt.Tool.AppOnly,
		BackgroundMode: rt.Background,
		Enabled:        rt.Enabled,
	}, nil
}

// ResolveServerID resolves a logical server name or canonical server ID to the
// canonical ServerID (even if the server is currently auth_needed or disabled,
// so UI deep-links and inline auth CTAs always target the exact server).
func (h *sessionMCPHost) ResolveServerID(serverRef string) string {
	ref := strings.TrimSpace(serverRef)
	if ref == "" || h == nil || h.sup == nil {
		return ""
	}
	if srv, ok := ResolveServerForSession(h.sup, h.plugins, h.sessionCWD, ref); ok && srv != nil {
		return srv.Spec.ID
	}
	canonCWD := ""
	if strings.TrimSpace(h.sessionCWD) != "" {
		if c, err := canonicalTrustPath(h.sessionCWD); err == nil {
			canonCWD = c
		}
	}
	snap := h.sup.Snapshot()
	if srv, ok := snap.ByID[ref]; ok && srv != nil {
		return srv.Spec.ID
	}
	var fallback *mcpServerSnapshot
	for _, srv := range snap.Servers {
		if srv == nil || srv.Spec.Name != ref {
			continue
		}
		if srv.Spec.WorkspacePath != "" && canonCWD != "" && pathWithinOrEqual(srv.Spec.WorkspacePath, canonCWD) {
			return srv.Spec.ID
		}
		if fallback == nil && srv.Spec.WorkspacePath == "" {
			fallback = srv
		}
	}
	if fallback != nil {
		return fallback.Spec.ID
	}
	for _, srv := range snap.Servers {
		if srv != nil && srv.Spec.Name == ref {
			return srv.Spec.ID
		}
	}
	return ""
}

func (h *sessionMCPHost) redactMCPErr(err error) error {
	if err == nil {
		return nil
	}
	msg := h.sup.redact(err.Error())
	if errors.Is(err, mcp.ErrUnauthorized) {
		return fmt.Errorf("%w: %s", mcp.ErrUnauthorized, msg)
	}
	return fmt.Errorf("%s", msg)
}

func redactJSONValue(v any, redact func(string) string) any {
	switch x := v.(type) {
	case string:
		return redact(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = redactJSONValue(item, redact)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = redactJSONValue(val, redact)
		}
		return out
	default:
		return v
	}
}

func (h *sessionMCPHost) redactCallToolResult(res mcp.CallToolResult) mcp.CallToolResult {
	if h == nil || h.sup == nil {
		return res
	}
	if len(res.Content) > 0 {
		blocks := make([]mcp.ContentBlock, len(res.Content))
		for i, blk := range res.Content {
			if blk.Text != "" {
				blk.Text = h.sup.redact(blk.Text)
			}
			if blk.URI != "" {
				blk.URI = h.sup.redact(blk.URI)
			}
			if blk.Name != "" {
				blk.Name = h.sup.redact(blk.Name)
			}
			if blk.Description != "" {
				blk.Description = h.sup.redact(blk.Description)
			}
			if blk.Resource != nil {
				rc := *blk.Resource
				if rc.Text != "" {
					rc.Text = h.sup.redact(rc.Text)
				}
				if rc.URI != "" {
					rc.URI = h.sup.redact(rc.URI)
				}
				blk.Resource = &rc
			}
			blocks[i] = blk
		}
		res.Content = blocks
	}
	if len(res.StructuredContent) > 0 {
		var parsed any
		if json.Unmarshal(res.StructuredContent, &parsed) == nil {
			scrubbed := redactJSONValue(parsed, h.sup.redact)
			if encoded, err := json.Marshal(scrubbed); err == nil {
				res.StructuredContent = encoded
			}
		} else {
			res.StructuredContent = json.RawMessage(h.sup.redact(string(res.StructuredContent)))
		}
	}
	return res
}

func (h *sessionMCPHost) redactReadResourceResult(res mcp.ReadResourceResult) mcp.ReadResourceResult {
	if h == nil || h.sup == nil || len(res.Contents) == 0 {
		return res
	}
	contents := make([]mcp.ResourceContent, len(res.Contents))
	for i, c := range res.Contents {
		if c.Text != "" {
			c.Text = h.sup.redact(c.Text)
		}
		if c.URI != "" {
			c.URI = h.sup.redact(c.URI)
		}
		contents[i] = c
	}
	res.Contents = contents
	return res
}

func (h *sessionMCPHost) CallTool(ctx context.Context, serverName, toolName string, arguments any, progress func(string)) (tools.MCPToolCallOutput, error) {
	srv, rt, err := ValidateLiveMCPCall(h.sup, h.plugins, h.sessionCWD, serverName, toolName)
	if err != nil {
		return tools.MCPToolCallOutput{
			ServerID:       h.ResolveServerID(serverName),
			ServerName:     serverName,
			RemoteToolName: toolName,
		}, err
	}
	act := h.sup.lookupActor(srv.Spec.ID)
	if act == nil {
		return tools.MCPToolCallOutput{ServerID: srv.Spec.ID, ServerName: srv.Spec.Name, RemoteToolName: toolName}, fmt.Errorf("MCP server %q is not running", srv.Spec.Name)
	}
	client := act.Client()
	if client == nil {
		return tools.MCPToolCallOutput{ServerID: srv.Spec.ID, ServerName: srv.Spec.Name, RemoteToolName: toolName}, fmt.Errorf("MCP server %q is disconnected", srv.Spec.Name)
	}
	act.Touch()
	res, err := client.CallTool(ctx, rt.Tool.Name, arguments, progress)
	if err != nil {
		if errors.Is(err, mcp.ErrUnauthorized) {
			var uerr *mcp.UnauthorizedError
			www := ""
			if errors.As(err, &uerr) {
				www = uerr.WWWAuthenticate
			}
			h.sup.reportAuthFailed(srv.Spec.ID, www)
		}
		return tools.MCPToolCallOutput{
			ServerID:       srv.Spec.ID,
			ServerName:     srv.Spec.Name,
			RemoteToolName: rt.Tool.Name,
		}, h.redactMCPErr(err)
	}
	return tools.MCPToolCallOutput{
		ServerID:       srv.Spec.ID,
		ServerName:     srv.Spec.Name,
		RemoteToolName: rt.Tool.Name,
		Result:         h.redactCallToolResult(res),
		UIResourceURI:  rt.Tool.UIResourceURI,
		BackgroundMode: rt.Background,
	}, nil
}

func (h *sessionMCPHost) ListResources(ctx context.Context, serverName string) ([]mcp.Resource, string, error) {
	srv, _, err := ValidateLiveMCPCall(h.sup, h.plugins, h.sessionCWD, serverName, "")
	if err != nil {
		return nil, serverName, err
	}
	act := h.sup.lookupActor(srv.Spec.ID)
	if act == nil {
		return nil, srv.Spec.Name, fmt.Errorf("MCP server %q is disconnected", srv.Spec.Name)
	}
	client := act.Client()
	if client == nil {
		return nil, srv.Spec.Name, fmt.Errorf("MCP server %q is disconnected", srv.Spec.Name)
	}
	act.Touch()
	list, err := client.ListResources(ctx)
	if err != nil {
		if errors.Is(err, mcp.ErrUnauthorized) {
			var uerr *mcp.UnauthorizedError
			www := ""
			if errors.As(err, &uerr) {
				www = uerr.WWWAuthenticate
			}
			h.sup.reportAuthFailed(srv.Spec.ID, www)
		}
		return nil, srv.Spec.Name, h.redactMCPErr(err)
	}
	if len(list) > 0 && h.sup != nil {
		scrubbed := make([]mcp.Resource, len(list))
		for i, r := range list {
			r.URI = h.sup.redact(r.URI)
			r.Name = h.sup.redact(r.Name)
			r.Description = h.sup.redact(r.Description)
			scrubbed[i] = r
		}
		list = scrubbed
	}
	return list, srv.Spec.Name, nil
}

func (h *sessionMCPHost) ReadResource(ctx context.Context, serverName, uri string) (mcp.ReadResourceResult, string, error) {
	srv, _, err := ValidateLiveMCPCall(h.sup, h.plugins, h.sessionCWD, serverName, "")
	if err != nil {
		return mcp.ReadResourceResult{}, serverName, err
	}
	act := h.sup.lookupActor(srv.Spec.ID)
	if act == nil {
		return mcp.ReadResourceResult{}, srv.Spec.Name, fmt.Errorf("MCP server %q is disconnected", srv.Spec.Name)
	}
	client := act.Client()
	if client == nil {
		return mcp.ReadResourceResult{}, srv.Spec.Name, fmt.Errorf("MCP server %q is disconnected", srv.Spec.Name)
	}
	act.Touch()
	res, err := client.ReadResource(ctx, uri)
	if err != nil {
		if errors.Is(err, mcp.ErrUnauthorized) {
			var uerr *mcp.UnauthorizedError
			www := ""
			if errors.As(err, &uerr) {
				www = uerr.WWWAuthenticate
			}
			h.sup.reportAuthFailed(srv.Spec.ID, www)
		}
		return mcp.ReadResourceResult{}, srv.Spec.Name, h.redactMCPErr(err)
	}
	return h.redactReadResourceResult(res), srv.Spec.Name, nil
}
