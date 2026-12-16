package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/mcp"
	"indirect/indirect-code-daemon/packages/provider"
)

// MCPToolInfo describes one discovered MCP tool exposed by MCPHost.
type MCPToolInfo struct {
	ServerID       string
	ServerName     string
	RemoteToolName string
	WireName       string
	Description    string
	InputSchema    json.RawMessage
	UIResourceURI  string
	HasUI          bool
	AppOnly        bool
	BackgroundMode string // "" | "off" | "always"
	Enabled        bool
}

// MCPToolCallOutput wraps the raw MCP tools/call result with canonical server/tool metadata.
type MCPToolCallOutput struct {
	ServerID       string
	ServerName     string
	RemoteToolName string
	Result         mcp.CallToolResult
	UIResourceURI  string
	BackgroundMode string
}

// MCPHost is the daemon-provided runtime adapter backing MCP bridge and eager tools.
type MCPHost interface {
	CallTool(ctx context.Context, serverName, toolName string, arguments any, progress func(string)) (MCPToolCallOutput, error)
	ListResources(ctx context.Context, serverName string) (resources []mcp.Resource, canonicalServer string, err error)
	ReadResource(ctx context.Context, serverName, uri string) (res mcp.ReadResourceResult, canonicalServer string, err error)
	ToolSchema(serverName, toolName string) (MCPToolInfo, error)
}

// EagerMCPToolSpec binds an eager wire tool name (`mcp_<srv>_<tool>`) to
// structured server/tool metadata so callers never split on `_`.
type EagerMCPToolSpec struct {
	WireName       string
	ServerID       string
	ServerName     string
	RemoteToolName string
	Description    string
	InputSchema    json.RawMessage
	UIResourceURI  string
	BackgroundMode string // "" | "off" | "always"
}

// ---- call_mcp_tool ----

// CallMCPTool invokes any enabled lazy or eager tool on a connected MCP server.
type CallMCPTool struct {
	Host     MCPHost
	BrainDir string
	Slow     SlowHook
}

func NewCallMCPTool(host MCPHost, brainDir string, slow SlowHook) *CallMCPTool {
	return &CallMCPTool{Host: host, BrainDir: brainDir, Slow: slow}
}

func (t *CallMCPTool) Name() string { return "call_mcp_tool" }

func (t *CallMCPTool) Description() string {
	return "Call a tool on a connected MCP server. Inspect the tool's schema first (read its JSON file under the MCP schema directory, or call mcp_tool_schema when read is unavailable)."
}

func (t *CallMCPTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"server_name": {"type": "string", "description": "Name of the connected MCP server"},
			"tool_name": {"type": "string", "description": "Exact tool name on that MCP server"},
			"arguments": {"type": "object", "description": "Arguments object matching the tool's inputSchema", "additionalProperties": true}
		},
		"required": ["server_name", "tool_name"]
	}`)
}

// mcpServerIDResolver is optionally implemented by MCPHost implementations
// to resolve canonical ServerID from a logical name or ID (for UI deep-links
// and auth CTAs).
type mcpServerIDResolver interface {
	ResolveServerID(serverRef string) string
}

func resolveHostServerID(host MCPHost, refs ...string) string {
	r, ok := host.(mcpServerIDResolver)
	if !ok || r == nil {
		return ""
	}
	for _, ref := range refs {
		if id := strings.TrimSpace(r.ResolveServerID(ref)); id != "" {
			return id
		}
	}
	return ""
}

func (t *CallMCPTool) Execute(ctx context.Context, rawArgs json.RawMessage, progress func(string)) (core.ToolResult, error) {
	var in struct {
		ServerName string         `json:"server_name"`
		ToolName   string         `json:"tool_name"`
		Arguments  map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return mcpErrorResult("", "", "", "", fmt.Sprintf("invalid arguments: %v", err), false), nil
	}
	in.ServerName = strings.TrimSpace(in.ServerName)
	in.ToolName = strings.TrimSpace(in.ToolName)
	if in.ServerName == "" || in.ToolName == "" {
		return mcpErrorResult("", in.ServerName, in.ToolName, "", "server_name and tool_name are required", false), nil
	}
	if t.Host == nil {
		return mcpErrorResult("", in.ServerName, in.ToolName, "", "MCP runtime is not available", false), nil
	}
	bgMode := ""
	uiURI := ""
	serverID := ""
	displayServer := in.ServerName
	serverRef := in.ServerName
	if info, err := t.Host.ToolSchema(in.ServerName, in.ToolName); err == nil {
		if info.AppOnly {
			return mcpErrorResult(info.ServerID, info.ServerName, info.RemoteToolName, "", fmt.Sprintf("MCP tool %s/%s is app-only and cannot be called directly by the model", info.ServerName, info.RemoteToolName), false), nil
		}
		if !info.Enabled {
			return mcpErrorResult(info.ServerID, info.ServerName, info.RemoteToolName, "", fmt.Sprintf("MCP tool %s/%s is disabled", info.ServerName, info.RemoteToolName), false), nil
		}
		bgMode = info.BackgroundMode
		uiURI = info.UIResourceURI
		serverID = info.ServerID
		if info.ServerName != "" {
			displayServer = info.ServerName
			serverRef = info.ServerName
		}
		if serverID != "" {
			serverRef = serverID
		}
	} else {
		serverID = resolveHostServerID(t.Host, in.ServerName)
	}
	args := in.Arguments
	if args == nil {
		args = map[string]any{}
	}
	return executeMCPToolCall(ctx, t.Host, t.BrainDir, t.Slow, serverRef, serverID, displayServer, in.ToolName, args, bgMode, uiURI, progress), nil
}

// ---- EagerMCPTool (mcp_<srv>_<tool>) ----

// EagerMCPTool exposes a single eager MCP tool directly in the LLM tool list
// with its exact inputSchema and structured (ServerID, ServerName, RemoteToolName) binding.
type EagerMCPTool struct {
	Host     MCPHost
	Spec     EagerMCPToolSpec
	BrainDir string
	Slow     SlowHook
}

func NewEagerMCPTool(host MCPHost, spec EagerMCPToolSpec, brainDir string, slow SlowHook) *EagerMCPTool {
	return &EagerMCPTool{
		Host:     host,
		Spec:     spec,
		BrainDir: brainDir,
		Slow:     slow,
	}
}

func (t *EagerMCPTool) Name() string { return t.Spec.WireName }

func (t *EagerMCPTool) Description() string {
	desc := strings.TrimSpace(t.Spec.Description)
	if desc == "" {
		return fmt.Sprintf("MCP tool %s on server %s", t.Spec.RemoteToolName, t.Spec.ServerName)
	}
	return fmt.Sprintf("[MCP: %s] %s", t.Spec.ServerName, desc)
}

func (t *EagerMCPTool) Schema() json.RawMessage {
	if len(t.Spec.InputSchema) > 0 && json.Valid(t.Spec.InputSchema) {
		return t.Spec.InputSchema
	}
	return json.RawMessage(`{"type":"object","properties":{}}`)
}

// EagerBinding returns the structured server/tool binding without splitting the wire name.
func (t *EagerMCPTool) EagerBinding() (serverID, serverName, remoteToolName string) {
	return t.Spec.ServerID, t.Spec.ServerName, t.Spec.RemoteToolName
}

func (t *EagerMCPTool) Execute(ctx context.Context, rawArgs json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return mcpErrorResult(t.Spec.ServerID, t.Spec.ServerName, t.Spec.RemoteToolName, "", "MCP runtime is not available", false), nil
	}
	args := map[string]any{}
	if len(strings.TrimSpace(string(rawArgs))) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return mcpErrorResult(t.Spec.ServerID, t.Spec.ServerName, t.Spec.RemoteToolName, "", fmt.Sprintf("invalid arguments: %v", err), false), nil
		}
	}
	targetServer := t.Spec.ServerID
	if targetServer == "" {
		targetServer = t.Spec.ServerName
	}
	displayServer := t.Spec.ServerName
	if displayServer == "" {
		displayServer = targetServer
	}
	return executeMCPToolCall(ctx, t.Host, t.BrainDir, t.Slow, targetServer, t.Spec.ServerID, displayServer, t.Spec.RemoteToolName, args, t.Spec.BackgroundMode, t.Spec.UIResourceURI, progress), nil
}

// ---- list_resources ----

type ListMCPResourcesTool struct {
	Host     MCPHost
	BrainDir string
}

func NewListMCPResourcesTool(host MCPHost, brainDir string) *ListMCPResourcesTool {
	return &ListMCPResourcesTool{Host: host, BrainDir: brainDir}
}

func (t *ListMCPResourcesTool) Name() string { return "list_resources" }

func (t *ListMCPResourcesTool) Description() string {
	return "List resources advertised by a connected MCP server."
}

func (t *ListMCPResourcesTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"server_name": {"type": "string", "description": "Name of the connected MCP server"}
		},
		"required": ["server_name"]
	}`)
}

func (t *ListMCPResourcesTool) Execute(ctx context.Context, rawArgs json.RawMessage, _ func(string)) (core.ToolResult, error) {
	var in struct {
		ServerName string `json:"server_name"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return mcpErrorResult("", "", "", "", fmt.Sprintf("invalid arguments: %v", err), false), nil
	}
	in.ServerName = strings.TrimSpace(in.ServerName)
	if in.ServerName == "" {
		return mcpErrorResult("", "", "", "", "server_name is required", false), nil
	}
	if t.Host == nil {
		return mcpErrorResult("", in.ServerName, "", "", "MCP runtime is not available", false), nil
	}
	resources, canonServer, err := t.Host.ListResources(ctx, in.ServerName)
	if canonServer == "" {
		canonServer = in.ServerName
	}
	serverID := resolveHostServerID(t.Host, in.ServerName, canonServer)
	if err != nil {
		return mcpErrorResult(serverID, canonServer, "", "", err.Error(), errors.Is(err, mcp.ErrUnauthorized)), nil
	}

	detailsResources := make([]map[string]any, 0, len(resources))
	for _, r := range resources {
		row := map[string]any{"uri": r.URI}
		if r.Name != "" {
			row["name"] = r.Name
		}
		if r.Description != "" {
			row["description"] = r.Description
		}
		if r.MimeType != "" {
			row["mimeType"] = r.MimeType
		}
		detailsResources = append(detailsResources, row)
	}
	rawJSON, _ := json.MarshalIndent(detailsResources, "", "  ")
	text, attrs, spillPath := applyMCPOutputBudget(ctx, t.BrainDir, string(rawJSON), nil)
	details := map[string]any{
		"server_name":    canonServer,
		"resources":      detailsResources,
		"resource_count": len(detailsResources),
	}
	if serverID != "" {
		details["server_id"] = serverID
	}
	if spillPath != "" {
		details["spill_path"] = spillPath
		details["spilled"] = true
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Attrs:   attrs,
		Details: details,
	}, nil
}

// ---- read_resource ----

type ReadMCPResourceTool struct {
	Host     MCPHost
	BrainDir string
}

func NewReadMCPResourceTool(host MCPHost, brainDir string) *ReadMCPResourceTool {
	return &ReadMCPResourceTool{Host: host, BrainDir: brainDir}
}

func (t *ReadMCPResourceTool) Name() string { return "read_resource" }

func (t *ReadMCPResourceTool) Description() string {
	return "Read one resource by URI from a connected MCP server."
}

func (t *ReadMCPResourceTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"server_name": {"type": "string", "description": "Name of the connected MCP server"},
			"uri": {"type": "string", "description": "Resource URI returned by list_resources"}
		},
		"required": ["server_name", "uri"]
	}`)
}

func (t *ReadMCPResourceTool) Execute(ctx context.Context, rawArgs json.RawMessage, _ func(string)) (core.ToolResult, error) {
	var in struct {
		ServerName string `json:"server_name"`
		URI        string `json:"uri"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return mcpErrorResult("", "", "", "", fmt.Sprintf("invalid arguments: %v", err), false), nil
	}
	in.ServerName = strings.TrimSpace(in.ServerName)
	in.URI = strings.TrimSpace(in.URI)
	if in.ServerName == "" || in.URI == "" {
		return mcpErrorResult("", in.ServerName, "", in.URI, "server_name and uri are required", false), nil
	}
	if t.Host == nil {
		return mcpErrorResult("", in.ServerName, "", in.URI, "MCP runtime is not available", false), nil
	}
	res, canonServer, err := t.Host.ReadResource(ctx, in.ServerName, in.URI)
	if canonServer == "" {
		canonServer = in.ServerName
	}
	serverID := resolveHostServerID(t.Host, in.ServerName, canonServer)
	if err != nil {
		return mcpErrorResult(serverID, canonServer, "", in.URI, err.Error(), errors.Is(err, mcp.ErrUnauthorized)), nil
	}

	var parts []string
	var contentBlocks []provider.Content
	var uiImages []map[string]any

	for _, c := range res.Contents {
		if c.Text != "" {
			parts = append(parts, c.Text)
			continue
		}
		if c.Blob != "" {
			raw, decErr := base64.StdEncoding.DecodeString(c.Blob)
			if decErr == nil && strings.HasPrefix(strings.ToLower(c.MimeType), "image/") {
				if norm, nErr := NormalizeImage(raw, c.MimeType); nErr == nil {
					contentBlocks = append(contentBlocks, normalizedToImageBlock(norm))
					uiImages = append(uiImages, map[string]any{"mimeType": norm.MimeType, "data": norm.Data})
					parts = append(parts, fmt.Sprintf("[Image resource %s (%s, %dx%d)]", c.URI, norm.MimeType, norm.Width, norm.Height))
					continue
				}
			}
			parts = append(parts, fmt.Sprintf("[Binary resource %s (%s, %d bytes base64)]", c.URI, c.MimeType, len(c.Blob)))
		}
	}

	fullText := strings.Join(parts, "\n\n")
	if fullText == "" && len(contentBlocks) == 0 {
		fullText = "(empty resource)"
	}
	shownText, attrs, spillPath := applyMCPOutputBudget(ctx, t.BrainDir, fullText, nil)
	finalContent := make([]provider.Content, 0, 1+len(contentBlocks))
	if shownText != "" {
		finalContent = append(finalContent, provider.TextBlock{Text: shownText})
	}
	finalContent = append(finalContent, contentBlocks...)

	details := map[string]any{
		"server_name": canonServer,
		"uri":         in.URI,
	}
	if serverID != "" {
		details["server_id"] = serverID
	}
	if len(uiImages) > 0 {
		details["images"] = uiImages
	}
	if spillPath != "" {
		details["spill_path"] = spillPath
		details["spilled"] = true
	}
	return core.ToolResult{
		Content: finalContent,
		Attrs:   attrs,
		Details: details,
	}, nil
}

// ---- mcp_tool_schema (auto-registered when read is unavailable, e.g. talk mode) ----

type MCPToolSchemaTool struct {
	Host MCPHost
}

func NewMCPToolSchemaTool(host MCPHost) *MCPToolSchemaTool {
	return &MCPToolSchemaTool{Host: host}
}

func (t *MCPToolSchemaTool) Name() string { return "mcp_tool_schema" }

func (t *MCPToolSchemaTool) Description() string {
	return "Inspect the description and JSON input schema of one MCP tool before calling call_mcp_tool."
}

func (t *MCPToolSchemaTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"server_name": {"type": "string", "description": "Name of the connected MCP server"},
			"tool_name": {"type": "string", "description": "Tool name on that MCP server"}
		},
		"required": ["server_name", "tool_name"]
	}`)
}

func (t *MCPToolSchemaTool) Execute(_ context.Context, rawArgs json.RawMessage, _ func(string)) (core.ToolResult, error) {
	var in struct {
		ServerName string `json:"server_name"`
		ToolName   string `json:"tool_name"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return mcpErrorResult("", "", "", "", fmt.Sprintf("invalid arguments: %v", err), false), nil
	}
	in.ServerName = strings.TrimSpace(in.ServerName)
	in.ToolName = strings.TrimSpace(in.ToolName)
	if in.ServerName == "" || in.ToolName == "" {
		return mcpErrorResult("", in.ServerName, in.ToolName, "", "server_name and tool_name are required", false), nil
	}
	if t.Host == nil {
		return mcpErrorResult("", in.ServerName, in.ToolName, "", "MCP runtime is not available", false), nil
	}
	info, err := t.Host.ToolSchema(in.ServerName, in.ToolName)
	if err != nil {
		return mcpErrorResult(resolveHostServerID(t.Host, in.ServerName), in.ServerName, in.ToolName, "", err.Error(), errors.Is(err, mcp.ErrUnauthorized)), nil
	}
	if info.AppOnly {
		return mcpErrorResult(info.ServerID, info.ServerName, info.RemoteToolName, "", fmt.Sprintf("MCP tool %s/%s is app-only and unavailable to the model", info.ServerName, info.RemoteToolName), false), nil
	}
	if !info.Enabled {
		return mcpErrorResult(info.ServerID, info.ServerName, info.RemoteToolName, "", fmt.Sprintf("MCP tool %s/%s is disabled", info.ServerName, info.RemoteToolName), false), nil
	}
	schema := info.InputSchema
	if len(schema) == 0 || !json.Valid(schema) {
		schema = json.RawMessage(`{"type":"object"}`)
	}
	doc := struct {
		Server      string          `json:"server"`
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	}{
		Server:      info.ServerName,
		Name:        info.RemoteToolName,
		Description: info.Description,
		Parameters:  schema,
	}
	raw, _ := json.MarshalIndent(doc, "", "  ")
	details := map[string]any{
		"server_name": info.ServerName,
		"tool_name":   info.RemoteToolName,
	}
	if info.ServerID != "" {
		details["server_id"] = info.ServerID
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: string(raw)}},
		Details: details,
	}, nil
}

// ---- shared MCP call execution, background detach, spillover & image normalization ----

func executeMCPToolCall(
	ctx context.Context,
	host MCPHost,
	brainDir string,
	slow SlowHook,
	serverRef string,
	serverID string,
	displayServer string,
	toolName string,
	arguments any,
	backgroundMode string,
	uiResourceURI string,
	progress func(string),
) core.ToolResult {
	if strings.TrimSpace(displayServer) == "" {
		displayServer = serverRef
	}
	if strings.TrimSpace(serverID) == "" {
		serverID = resolveHostServerID(host, serverRef, displayServer)
	}
	// Background "always": detach immediately via SlowHook as BgTask (Kind: "mcp").
	if strings.EqualFold(strings.TrimSpace(backgroundMode), "always") && slow != nil {
		bgCtx, cancel := context.WithCancel(context.Background())
		startedAt := time.Now().UnixMilli()
		label := fmt.Sprintf("mcp %s/%s", displayServer, toolName)
		jobID, logPath, stream, deliver := slow("mcp", label, BackgroundProcess{
			Label:     label,
			NoDedupe:  true,
			Stop:      cancel,
			StartedAt: startedAt,
		})
		if strings.TrimSpace(jobID) == "" {
			cancel()
			return mcpErrorResult(serverID, displayServer, toolName, "", fmt.Sprintf("failed to start background task for MCP tool %s/%s", displayServer, toolName), false)
		}
		go func() {
			defer cancel()
			out, err := host.CallTool(bgCtx, serverRef, toolName, arguments, func(msg string) {
				if stream != nil && msg != "" {
					stream(msg + "\n")
				}
			})
			if err != nil {
				errMsg := err.Error()
				if stream != nil {
					stream(errMsg + "\n")
				}
				if deliver != nil {
					deliver(errMsg, true, 1)
				}
				return
			}
			formatted, _, _ := formatMCPCallBlocks(out.Result)
			if stream != nil && formatted != "" {
				stream(formatted + "\n")
			}
			exitCode := 0
			if out.Result.IsError {
				exitCode = 1
			}
			if deliver != nil {
				deliver(formatted, out.Result.IsError, exitCode)
			}
		}()

		body := fmt.Sprintf("Started MCP tool %s/%s in background (job_id: %s).", displayServer, toolName, jobID)
		if logPath != "" {
			body += fmt.Sprintf(" Output log: %s", logPath)
		}
		details := map[string]any{
			"server_name":       displayServer,
			"tool_name":         toolName,
			"job_id":            jobID,
			"background_job_id": jobID,
			"background":        true,
		}
		if serverID != "" {
			details["server_id"] = serverID
		}
		return core.ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: body}},
			Attrs: []core.Attr{
				{Key: "status", Value: "running"},
				{Key: "job_id", Value: jobID},
			},
			Details: details,
		}
	}

	out, err := host.CallTool(ctx, serverRef, toolName, arguments, progress)
	if out.ServerID != "" {
		serverID = out.ServerID
	}
	serverName := out.ServerName
	if serverName == "" {
		serverName = displayServer
	}
	if serverID == "" {
		serverID = resolveHostServerID(host, serverRef, serverName)
	}
	remoteTool := out.RemoteToolName
	if remoteTool == "" {
		remoteTool = toolName
	}
	if err != nil {
		return mcpErrorResult(serverID, serverName, remoteTool, "", err.Error(), errors.Is(err, mcp.ErrUnauthorized))
	}

	fullText, imgBlocks, uiImages := formatMCPCallBlocks(out.Result)
	if fullText == "" && len(imgBlocks) == 0 {
		fullText = "(no output)"
	}

	var attrs []core.Attr
	if out.Result.IsError {
		attrs = append(attrs, core.Attr{Key: "status", Value: "error"})
	}
	shownText, attrs, spillPath := applyMCPOutputBudget(ctx, brainDir, fullText, attrs)

	finalContent := make([]provider.Content, 0, 1+len(imgBlocks))
	if shownText != "" {
		finalContent = append(finalContent, provider.TextBlock{Text: shownText})
	}
	finalContent = append(finalContent, imgBlocks...)

	details := map[string]any{
		"server_name": serverName,
		"tool_name":   remoteTool,
	}
	if serverID != "" {
		details["server_id"] = serverID
	}
	if len(uiImages) > 0 {
		details["images"] = uiImages
	}
	if spillPath != "" {
		details["spill_path"] = spillPath
		details["spilled"] = true
	}
	effectiveUI := out.UIResourceURI
	if effectiveUI == "" {
		effectiveUI = uiResourceURI
	}
	if effectiveUI != "" {
		details["uiResourceUri"] = effectiveUI
	}
	if len(out.Result.StructuredContent) > 0 {
		var parsed any
		if json.Unmarshal(out.Result.StructuredContent, &parsed) == nil {
			details["structuredContent"] = parsed
		} else {
			details["structuredContent"] = string(out.Result.StructuredContent)
		}
	}

	return core.ToolResult{
		Content: finalContent,
		IsError: out.Result.IsError,
		Attrs:   attrs,
		Details: details,
	}
}

func formatMCPCallBlocks(res mcp.CallToolResult) (text string, imgBlocks []provider.Content, uiImages []map[string]any) {
	var parts []string
	for _, blk := range res.Content {
		switch strings.ToLower(strings.TrimSpace(blk.Type)) {
		case "text":
			if blk.Text != "" {
				parts = append(parts, blk.Text)
			}
		case "image":
			if blk.Data == "" {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(blk.Data)
			if err != nil {
				parts = append(parts, fmt.Sprintf("[Image omitted: invalid base64 payload (%v)]", err))
				continue
			}
			norm, err := NormalizeImage(raw, blk.MimeType)
			if err != nil {
				parts = append(parts, err.Error())
				continue
			}
			imgBlocks = append(imgBlocks, normalizedToImageBlock(norm))
			uiImages = append(uiImages, map[string]any{
				"mimeType": norm.MimeType,
				"data":     norm.Data,
			})
		case "audio":
			parts = append(parts, fmt.Sprintf("[Audio content (%s, %d bytes base64) omitted]", blk.MimeType, len(blk.Data)))
		case "resource":
			if blk.Resource != nil {
				if blk.Resource.Text != "" {
					parts = append(parts, fmt.Sprintf("[Resource %s]\n%s", blk.Resource.URI, blk.Resource.Text))
				} else if blk.Resource.Blob != "" {
					parts = append(parts, fmt.Sprintf("[Binary resource %s (%s, %d bytes base64)]", blk.Resource.URI, blk.Resource.MimeType, len(blk.Resource.Blob)))
				}
			}
		case "resource_link":
			label := blk.URI
			if blk.Name != "" && blk.Name != blk.URI {
				label = fmt.Sprintf("%s (%s)", blk.Name, blk.URI)
			}
			if blk.Description != "" {
				parts = append(parts, fmt.Sprintf("[Resource link: %s — %s]", label, blk.Description))
			} else {
				parts = append(parts, fmt.Sprintf("[Resource link: %s]", label))
			}
		default:
			if blk.Text != "" {
				parts = append(parts, blk.Text)
			}
		}
	}

	if len(parts) == 0 && len(res.StructuredContent) > 0 {
		var pretty json.RawMessage
		if json.Unmarshal(res.StructuredContent, &pretty) == nil {
			if indented, err := json.MarshalIndent(pretty, "", "  "); err == nil {
				parts = append(parts, string(indented))
			} else {
				parts = append(parts, string(res.StructuredContent))
			}
		} else {
			parts = append(parts, string(res.StructuredContent))
		}
	}

	return strings.Join(parts, "\n\n"), imgBlocks, uiImages
}

func applyMCPOutputBudget(ctx context.Context, brainDir, fullText string, attrs []core.Attr) (shown string, nextAttrs []core.Attr, spillPath string) {
	if len(fullText) <= MCPMaxOutputBytes {
		return fullText, attrs, ""
	}
	if strings.TrimSpace(brainDir) != "" {
		if spillRes, ok := MaybeSpillOutputAt(ctx, brainDir, fullText, MCPMaxOutputBytes, "mcp-"); ok {
			return spillRes.Preview, ApplySpillAttrs(attrs, spillRes), spillRes.Path
		}
	}
	// Talk mode (no brainDir) or spill write failure: UTF-8 safe inline truncation at 10 KiB.
	const suffix = "\n… [MCP output truncated at 10 KiB]"
	budget := MCPMaxOutputBytes - len(suffix)
	if budget < 64 {
		budget = 64
	}
	cut := budget
	if cut > len(fullText) {
		cut = len(fullText)
	}
	for cut > 0 && !utf8.RuneStart(fullText[cut]) {
		cut--
	}
	nextAttrs = append(attrs, core.Attr{Key: "truncated", Value: "true"})
	return fullText[:cut] + suffix, nextAttrs, ""
}

func normalizedToImageBlock(norm NormalizedImage) provider.ImageBlock {
	return provider.ImageBlock{
		MimeType:   norm.MimeType,
		Data:       norm.RawBytes,
		SHA256:     norm.SHA256,
		Width:      norm.Width,
		Height:     norm.Height,
		OrigWidth:  norm.OrigWidth,
		OrigHeight: norm.OrigHeight,
	}
}

func mcpErrorResult(serverID, serverName, toolName, uri, msg string, authNeeded bool) core.ToolResult {
	details := map[string]any{}
	if serverID != "" {
		details["server_id"] = serverID
	}
	if serverName != "" {
		details["server_name"] = serverName
	}
	if toolName != "" {
		details["tool_name"] = toolName
	}
	if uri != "" {
		details["uri"] = uri
	}
	if authNeeded {
		details["auth_needed"] = true
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: msg}},
		IsError: true,
		Details: details,
	}
}
