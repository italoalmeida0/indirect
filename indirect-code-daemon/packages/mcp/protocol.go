// Package mcp implements a pure-Go Model Context Protocol (MCP 2025-03-26)
// client supporting stdio and Streamable HTTP transports, OAuth 2.0 + PKCE,
// and on-disk lazy tool schema materialization.
package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// ProtocolVersion is the target MCP specification revision.
	ProtocolVersion = "2025-03-26"

	// DefaultConnectTimeout bounds initialize + tools/list when timeoutSeconds is omitted/0.
	DefaultConnectTimeout = 300 * time.Second

	// DefaultCallTimeout bounds tools/call and resources/* when timeoutSeconds is omitted/0.
	DefaultCallTimeout = 180 * time.Second

	// MaxStructuredContentBytes caps CallToolResult.StructuredContent at 1 MiB.
	MaxStructuredContentBytes = 1 << 20

	// MaxToolJSONBytes caps a single materialized <tool>.json file at 64 KiB.
	MaxToolJSONBytes = 64 << 10

	// MaxInstructionsBytes caps materialized instructions.md at 24 KiB.
	MaxInstructionsBytes = 24 << 10

	// MaxToolsPerServer bounds tools materialized per MCP server.
	MaxToolsPerServer = 500

	// MaxResourceReadBytes caps resources/read response payloads at 10 MiB.
	MaxResourceReadBytes = 10 << 20

	// MaxRPCFrameBytes caps a single HTTP JSON-RPC response body at 32 MiB.
	MaxRPCFrameBytes = 32 << 20

	// Standard JSON-RPC 2.0 error codes.
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

var (
	// ErrClosed is returned when operations are invoked on a closed client/transport.
	ErrClosed = errors.New("mcp: client closed")
	// ErrUnauthorized indicates an HTTP 401 authentication challenge.
	ErrUnauthorized = errors.New("mcp: authentication required")
	// ErrSessionExpired indicates an HTTP 404 for an existing Mcp-Session-Id.
	ErrSessionExpired = errors.New("mcp: session expired")
	// ErrLegacySSEUnsupported indicates a legacy MCP 2024-11-05 HTTP+SSE endpoint.
	ErrLegacySSEUnsupported = errors.New("mcp: legacy HTTP+SSE transport (2024-11-05) is not supported; use Streamable HTTP (2025-03-26) or bridge via stdio: npx -y mcp-remote <url>")
	// ErrTooManyTools indicates a server exceeded MaxToolsPerServer.
	ErrTooManyTools = errors.New("mcp: server exceeds maximum tool count")
	// ErrToolSchemaTooLarge indicates a tool JSON exceeds MaxToolJSONBytes.
	ErrToolSchemaTooLarge = errors.New("mcp: tool schema exceeds 64 KiB limit")
)

// RPCError is a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("mcp rpc error %d: %s (%s)", e.Code, e.Message, string(e.Data))
	}
	return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message)
}

// Request is an outbound JSON-RPC 2.0 request or notification (when ID == nil).
type Request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// Response is a JSON-RPC 2.0 response frame.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// rawMessage discriminates incoming JSON-RPC requests, responses, and notifications.
type rawMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// ClientInfo identifies this MCP client during initialize.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ServerInfo identifies a connected MCP server.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// ToolsCapability describes server tool capabilities.
type ToolsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// ResourcesCapability describes server resource capabilities.
type ResourcesCapability struct {
	Subscribe   bool `json:"subscribe,omitempty"`
	ListChanged bool `json:"listChanged,omitempty"`
}

// PromptsCapability describes server prompt capabilities.
type PromptsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// Capabilities captures MCP client/server capabilities exchanged at initialize.
type Capabilities struct {
	Tools        *ToolsCapability           `json:"tools,omitempty"`
	Resources    *ResourcesCapability       `json:"resources,omitempty"`
	Prompts      *PromptsCapability         `json:"prompts,omitempty"`
	Logging      map[string]any             `json:"logging,omitempty"`
	Experimental map[string]json.RawMessage `json:"experimental,omitempty"`
}

// InitializeParams is the request body for the MCP initialize handshake.
type InitializeParams struct {
	ProtocolVersion string       `json:"protocolVersion"`
	Capabilities    Capabilities `json:"capabilities"`
	ClientInfo      ClientInfo   `json:"clientInfo"`
}

// InitializeResult is returned by the MCP initialize handshake.
type InitializeResult struct {
	ProtocolVersion string                     `json:"protocolVersion"`
	Capabilities    Capabilities               `json:"capabilities"`
	ServerInfo      ServerInfo                 `json:"serverInfo"`
	Instructions    string                     `json:"instructions,omitempty"`
	Meta            map[string]json.RawMessage `json:"_meta,omitempty"`
}

// ToolAnnotations holds optional MCP tool behavior hints.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// Tool is one tool definition advertised by tools/list.
type Tool struct {
	Name        string                     `json:"name"`
	Description string                     `json:"description,omitempty"`
	InputSchema json.RawMessage            `json:"inputSchema,omitempty"`
	Annotations *ToolAnnotations           `json:"annotations,omitempty"`
	Meta        map[string]json.RawMessage `json:"_meta,omitempty"`

	// Derived SEP-1865 UI metadata populated via PopulateUIMeta.
	UIResourceURI string   `json:"uiResourceUri,omitempty"`
	Visibility    []string `json:"visibility,omitempty"`
	HasUI         bool     `json:"hasUI,omitempty"`
	AppOnly       bool     `json:"appOnly,omitempty"`
}

// PopulateUIMeta parses SEP-1865 `_meta.ui` and legacy `_meta["ui/resourceUri"]`
// fields onto t.
func (t *Tool) PopulateUIMeta() {
	if t == nil {
		return
	}
	uri, vis, appOnly := ExtractUIMeta(t.Meta)
	t.UIResourceURI = uri
	t.Visibility = vis
	t.HasUI = uri != ""
	t.AppOnly = appOnly
}

// ExtractUIMeta parses SEP-1865 `_meta.ui` (`resourceUri`, `visibility`) and
// legacy flat `_meta["ui/resourceUri"]` metadata.
//
// resourceURI is returned only when it starts with "ui://".
// appOnly is true iff visibility is non-empty, contains "app", and omits "model".
func ExtractUIMeta(meta map[string]json.RawMessage) (resourceURI string, visibility []string, appOnly bool) {
	if len(meta) == 0 {
		return "", nil, false
	}
	if rawUI, ok := meta["ui"]; ok && len(rawUI) > 0 {
		var ui struct {
			ResourceURI string   `json:"resourceUri"`
			Visibility  []string `json:"visibility"`
		}
		if err := json.Unmarshal(rawUI, &ui); err == nil {
			if uri := strings.TrimSpace(ui.ResourceURI); strings.HasPrefix(uri, "ui://") {
				resourceURI = uri
			}
			for _, v := range ui.Visibility {
				norm := strings.ToLower(strings.TrimSpace(v))
				if norm != "" {
					visibility = append(visibility, norm)
				}
			}
		}
	}
	if resourceURI == "" {
		if rawLegacy, ok := meta["ui/resourceUri"]; ok && len(rawLegacy) > 0 {
			var legacy string
			if err := json.Unmarshal(rawLegacy, &legacy); err == nil {
				if uri := strings.TrimSpace(legacy); strings.HasPrefix(uri, "ui://") {
					resourceURI = uri
				}
			}
		}
	}
	if len(visibility) > 0 {
		hasModel := false
		hasApp := false
		for _, v := range visibility {
			switch v {
			case "model":
				hasModel = true
			case "app":
				hasApp = true
			}
		}
		appOnly = hasApp && !hasModel
	}
	return resourceURI, visibility, appOnly
}

// ListToolsParams carries optional pagination cursor for tools/list.
type ListToolsParams struct {
	Cursor string `json:"cursor,omitempty"`
}

// ListToolsResult is one page returned by tools/list.
type ListToolsResult struct {
	Tools      []Tool `json:"tools"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// CallToolParams is sent on tools/call.
type CallToolParams struct {
	Name      string         `json:"name"`
	Arguments any            `json:"arguments,omitempty"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

// EmbeddedResource is inline resource content inside a ContentBlock.
type EmbeddedResource struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// ContentBlock represents one item in CallToolResult.Content.
type ContentBlock struct {
	Type        string                     `json:"type"` // "text" | "image" | "audio" | "resource" | "resource_link"
	Text        string                     `json:"text,omitempty"`
	Data        string                     `json:"data,omitempty"`
	MimeType    string                     `json:"mimeType,omitempty"`
	URI         string                     `json:"uri,omitempty"`
	Name        string                     `json:"name,omitempty"`
	Description string                     `json:"description,omitempty"`
	Resource    *EmbeddedResource          `json:"resource,omitempty"`
	Annotations map[string]json.RawMessage `json:"annotations,omitempty"`
}

// CallToolResult is returned by tools/call.
type CallToolResult struct {
	Content                    []ContentBlock             `json:"content"`
	StructuredContent          json.RawMessage            `json:"structuredContent,omitempty"`
	IsError                    bool                       `json:"isError,omitempty"`
	Meta                       map[string]json.RawMessage `json:"_meta,omitempty"`
	StructuredContentTruncated bool                       `json:"-"`
}

// Resource describes one MCP resource returned by resources/list.
type Resource struct {
	URI         string                     `json:"uri"`
	Name        string                     `json:"name"`
	Description string                     `json:"description,omitempty"`
	MimeType    string                     `json:"mimeType,omitempty"`
	Size        *int64                     `json:"size,omitempty"`
	Meta        map[string]json.RawMessage `json:"_meta,omitempty"`
}

// ResourceTemplate describes one URI template returned by resources/templates/list.
type ResourceTemplate struct {
	URITemplate string                     `json:"uriTemplate"`
	Name        string                     `json:"name"`
	Description string                     `json:"description,omitempty"`
	MimeType    string                     `json:"mimeType,omitempty"`
	Meta        map[string]json.RawMessage `json:"_meta,omitempty"`
}

// ListResourcesParams carries optional pagination cursor.
type ListResourcesParams struct {
	Cursor string `json:"cursor,omitempty"`
}

// ListResourcesResult is one page returned by resources/list.
type ListResourcesResult struct {
	Resources  []Resource `json:"resources"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

// ListResourceTemplatesResult is one page returned by resources/templates/list.
type ListResourceTemplatesResult struct {
	ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	NextCursor        string             `json:"nextCursor,omitempty"`
}

// ReadResourceParams is sent on resources/read.
type ReadResourceParams struct {
	URI string `json:"uri"`
}

// ResourceContent is one content entry returned by resources/read.
type ResourceContent struct {
	URI      string                     `json:"uri"`
	MimeType string                     `json:"mimeType,omitempty"`
	Text     string                     `json:"text,omitempty"`
	Blob     string                     `json:"blob,omitempty"`
	Meta     map[string]json.RawMessage `json:"_meta,omitempty"`
}

// ReadResourceResult is returned by resources/read.
type ReadResourceResult struct {
	Contents []ResourceContent `json:"contents"`
}

// SanitizeMCPName produces a cross-provider safe tool name matching
// `^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$` (max 64 chars, compatible with OpenAI,
// Gemini, and Anthropic).
//
// When server and tool contain only `[a-zA-Z0-9_-]` and `mcp_<server>_<tool>`
// fits in 64 bytes, it is returned verbatim. Otherwise disallowed characters are
// replaced with `_` and a deterministic `_<sha256[:8]>` suffix is appended,
// truncating the prefix to at most 55 bytes so the result never exceeds 64 bytes.
func SanitizeMCPName(server, tool string) string {
	sanServer, lossyServer := sanitizeIdentRunes(server)
	sanTool, lossyTool := sanitizeIdentRunes(tool)
	base := "mcp_" + sanServer + "_" + sanTool
	if !lossyServer && !lossyTool && len(base) <= 64 {
		return base
	}
	return hashShorten(base, server+"\x00"+tool, 64)
}

// DisambiguateMCPName returns a deterministic `<55>_<sha256[:8]>` name for
// (server, tool) when the clean SanitizeMCPName collides with another tool.
func DisambiguateMCPName(server, tool string) string {
	sanServer, _ := sanitizeIdentRunes(server)
	sanTool, _ := sanitizeIdentRunes(tool)
	base := "mcp_" + sanServer + "_" + sanTool
	return hashShorten(base, server+"\x00"+tool, 64)
}

// SanitizePathSegment returns a path-safe filename/directory stem matching
// `^[a-zA-Z0-9_-]{1,64}$`. If name contains disallowed characters, exceeds 64
// bytes, is empty, or matches a Windows reserved device name, a deterministic
// `_<sha256[:8]>` suffix is applied.
func SanitizePathSegment(name string) string {
	if name == "" {
		return hashShorten("item", name, 64)
	}
	san, lossy := sanitizeIdentRunes(name)
	if !lossy && len(san) > 0 && len(san) <= 64 && !isWindowsReservedName(san) {
		return san
	}
	stem := strings.Trim(san, "_")
	if stem == "" || isWindowsReservedName(stem) {
		stem = "item"
	}
	return hashShorten(stem, name, 64)
}

// DisambiguatePathSegment forces a deterministic `_<sha256[:8]>` path segment
// when two distinct names map to the same clean path segment.
func DisambiguatePathSegment(name string) string {
	san, _ := sanitizeIdentRunes(name)
	stem := strings.Trim(san, "_")
	if stem == "" || isWindowsReservedName(stem) {
		stem = "item"
	}
	return hashShorten(stem, name, 64)
}

func sanitizeIdentRunes(s string) (string, bool) {
	if s == "" {
		return "", true
	}
	var b strings.Builder
	b.Grow(len(s))
	lossy := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
			lossy = true
		}
	}
	return b.String(), lossy
}

func hashShorten(prefix, hashInput string, maxLen int) string {
	sum := sha256.Sum256([]byte(hashInput))
	suffix := hex.EncodeToString(sum[:4]) // 8 lowercase hex chars
	maxPrefix := maxLen - 1 - len(suffix)
	if maxPrefix < 1 {
		return suffix
	}
	if len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	prefix = strings.TrimRight(prefix, "_")
	if prefix == "" {
		prefix = "item"
		if len(prefix) > maxPrefix {
			prefix = prefix[:maxPrefix]
		}
	}
	return prefix + "_" + suffix
}

func isWindowsReservedName(s string) bool {
	upper := strings.ToUpper(s)
	switch upper {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// resolveTimeouts maps timeoutSeconds onto (connectTimeout, callTimeout).
// Positive overrides both; negative disables timeouts (0); 0 uses defaults.
func resolveTimeouts(timeoutSeconds int) (connectTimeout, callTimeout time.Duration) {
	switch {
	case timeoutSeconds < 0:
		return 0, 0
	case timeoutSeconds > 0:
		d := time.Duration(timeoutSeconds) * time.Second
		return d, d
	default:
		return DefaultConnectTimeout, DefaultCallTimeout
	}
}
