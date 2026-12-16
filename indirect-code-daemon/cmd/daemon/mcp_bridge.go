package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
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

// ResolveEagerWireTool maps an eager wire name (`mcp_<srv>_<tool>`) to its
// structured (serverID, serverName, remoteToolName) binding without ever
// splitting the name on `_`.
func ResolveEagerWireTool(sup *mcpSupervisor, pa *pluginsActor, sessionCWD, wireName string) (mcpToolBinding, bool) {
	if wireName == "" {
		return mcpToolBinding{}, false
	}
	for _, srv := range ActiveServersForSession(sup, pa, sessionCWD) {
		if b, ok := srv.WireBindings[wireName]; ok {
			return b, true
		}
	}
	return mcpToolBinding{}, false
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

func (h *sessionMCPHost) CallTool(ctx context.Context, serverName, toolName string, arguments any, progress func(string)) (tools.MCPToolCallOutput, error) {
	srv, rt, err := ValidateLiveMCPCall(h.sup, h.plugins, h.sessionCWD, serverName, toolName)
	if err != nil {
		return tools.MCPToolCallOutput{ServerName: serverName, RemoteToolName: toolName}, err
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
		}, fmt.Errorf("%s", h.sup.redact(err.Error()))
	}
	return tools.MCPToolCallOutput{
		ServerID:       srv.Spec.ID,
		ServerName:     srv.Spec.Name,
		RemoteToolName: rt.Tool.Name,
		Result:         res,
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
		return nil, srv.Spec.Name, fmt.Errorf("%s", h.sup.redact(err.Error()))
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
		return mcp.ReadResourceResult{}, srv.Spec.Name, fmt.Errorf("%s", h.sup.redact(err.Error()))
	}
	return res, srv.Spec.Name, nil
}
