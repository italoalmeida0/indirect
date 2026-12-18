package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/linereader"
	"indirect/indirect-code-daemon/packages/processutil"
)

// TestHelperProcess runs as a real child-process mock MCP stdio server (or
// sleeper grandchild) when GO_WANT_MCP_HELPER_PROCESS is set.
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("GO_WANT_MCP_HELPER_PROCESS")
	if mode == "" {
		return
	}
	switch mode {
	case "sleep":
		// Sleeps until killed; used to test process-tree reaping and orphan sweep.
		time.Sleep(5 * time.Minute)
		os.Exit(0)
	case "server":
		runMockStdioServer()
		os.Exit(0)
	}
}

func runMockStdioServer() {
	var writeMu sync.Mutex
	send := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var (
		cancelledMu sync.Mutex
		cancelled   = map[string]chan struct{}{}
		srvReqMu    sync.Mutex
		srvReqReply = make(chan Response, 4)
	)

	getCancelCh := func(idStr string) chan struct{} {
		cancelledMu.Lock()
		defer cancelledMu.Unlock()
		ch, ok := cancelled[idStr]
		if !ok {
			ch = make(chan struct{})
			cancelled[idStr] = ch
		}
		return ch
	}

	dupMode := os.Getenv("MCP_HELPER_DUP_TOOLS") == "1"
	ignoreEOF := os.Getenv("MCP_HELPER_IGNORE_EOF") == "1"

	// Emit a secret on stderr to verify Redact scrubbing.
	if sec := os.Getenv("MCP_HELPER_SECRET_STDERR"); sec != "" {
		fmt.Fprintf(os.Stderr, "boot debug token=%s ready\n", sec)
	}

	sc := linereader.New(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimSuffix(sc.Text(), "\r"))
		if line == "" {
			continue
		}
		var msg rawMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		// Capture client responses to server-initiated requests.
		if msg.Method == "" && len(msg.ID) > 0 {
			srvReqMu.Lock()
			select {
			case srvReqReply <- Response{JSONRPC: msg.JSONRPC, ID: msg.ID, Result: msg.Result, Error: msg.Error}:
			default:
			}
			srvReqMu.Unlock()
			continue
		}

		switch msg.Method {
		case "initialize":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"protocolVersion": ProtocolVersion,
					"serverInfo":      map[string]any{"name": "mock-stdio", "version": "1.0.0"},
					"instructions":    "Always verify query syntax before executing.",
					"capabilities": map[string]any{
						"tools":     map[string]any{"listChanged": true},
						"resources": map[string]any{"listChanged": true},
					},
				},
			})
		case "notifications/initialized":
			// No response.
		case "notifications/cancelled":
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(msg.Params, &p) == nil {
				ch := getCancelCh(strings.TrimSpace(string(p.RequestID)))
				select {
				case <-ch:
				default:
					close(ch)
				}
			}
		case "ping":
			send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
		case "tools/list":
			var p ListToolsParams
			_ = json.Unmarshal(msg.Params, &p)
			if dupMode {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{"name": "ReadFile", "description": "first"},
							{"name": "readfile", "description": "colliding"},
						},
					},
				})
				continue
			}
			if p.Cursor == "" {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{
								"name":        "echo",
								"description": "Echo input text",
								"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
							},
							{
								"name":        "big_payload",
								"description": "Returns > 100 KiB text",
								"inputSchema": map[string]any{"type": "object"},
							},
						},
						"nextCursor": "page2",
					},
				})
			} else {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{
								"name":        "env_dump",
								"description": "Returns selected env vars and cwd",
								"inputSchema": map[string]any{"type": "object"},
								"_meta": map[string]any{
									"ui": map[string]any{
										"resourceUri": "ui://mock/env.html",
										"visibility":  []string{"model", "app"},
									},
								},
							},
							{
								"name":        "app_only_helper",
								"description": "UI only",
								"_meta": map[string]any{
									"ui": map[string]any{
										"resourceUri": "ui://mock/env.html",
										"visibility":  []string{"app"},
									},
								},
							},
						},
					},
				})
			}
		case "resources/list":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"resources": []map[string]any{
						{"uri": "mem://doc1", "name": "Doc 1", "mimeType": "text/plain"},
					},
				},
			})
		case "resources/templates/list":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"resourceTemplates": []map[string]any{
						{"uriTemplate": "mem://{id}", "name": "Memory Doc"},
					},
				},
			})
		case "resources/read":
			var p ReadResourceParams
			_ = json.Unmarshal(msg.Params, &p)
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"contents": []map[string]any{
						{"uri": p.URI, "mimeType": "text/plain", "text": "resource-body:" + p.URI},
					},
				},
			})
		case "tools/call":
			reqID := msg.ID
			paramsRaw := msg.Params
			go func() {
				var p struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
					Meta      map[string]any `json:"_meta"`
				}
				_ = json.Unmarshal(paramsRaw, &p)
				switch p.Name {
				case "echo":
					if tok := p.Meta["progressToken"]; tok != nil {
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "notifications/progress",
							"params":  map[string]any{"progressToken": tok, "progress": 1, "total": 2, "message": "working"},
						})
					}
					text, _ := p.Arguments["text"].(string)
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result": map[string]any{
							"content":           []map[string]any{{"type": "text", "text": "echo:" + text}},
							"structuredContent": map[string]any{"echoed": text},
						},
					})
				case "big_payload":
					big := strings.Repeat("X", 128*1024)
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result": map[string]any{
							"content": []map[string]any{{"type": "text", "text": big}},
						},
					})
				case "oversized_structured":
					huge := strings.Repeat("Z", MaxStructuredContentBytes+1024)
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result": map[string]any{
							"content":           []map[string]any{{"type": "text", "text": "summary"}},
							"structuredContent": map[string]any{"blob": huge},
						},
					})
				case "trigger_list_changed":
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "notifications/tools/list_changed",
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "notified"}}},
					})
				case "test_server_request":
					// Send an unsupported server-initiated request and wait for client's -32601.
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      9999,
						"method":  "sampling/createMessage",
						"params":  map[string]any{},
					})
					select {
					case reply := <-srvReqReply:
						code := 0
						if reply.Error != nil {
							code = reply.Error.Code
						}
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": strconv.Itoa(code)}}},
						})
					case <-time.After(5 * time.Second):
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "timeout"}}},
						})
					}
				case "slow_cancellable":
					ch := getCancelCh(strings.TrimSpace(string(reqID)))
					select {
					case <-ch:
						fmt.Fprintln(os.Stderr, "slow_cancellable received notifications/cancelled")
					case <-time.After(30 * time.Second):
					}
				case "spawn_grandchild":
					gc := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
					gc.Env = append(os.Environ(), "GO_WANT_MCP_HELPER_PROCESS=sleep")
					if err := gc.Start(); err != nil {
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": err.Error()}}},
						})
						return
					}
					ident, _ := processutil.Identity(gc.Process.Pid)
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result": map[string]any{
							"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("%d|%s", gc.Process.Pid, ident)}},
						},
					})
				case "env_dump":
					wd, _ := os.Getwd()
					dump := map[string]string{
						"PLUGIN_ROOT":    os.Getenv("PLUGIN_ROOT"),
						"PLUGIN_DATA":    os.Getenv("PLUGIN_DATA"),
						"API_KEY":        os.Getenv("API_KEY"),
						"LITERAL_OS":     os.Getenv("LITERAL_OS"),
						"INDIRECT_TEST":  os.Getenv("INDIRECT_TEST"),
						"GATEWAY_SECRET": os.Getenv("GATEWAY_SECRET"),
						"META_API_KEY":   os.Getenv("META_API_KEY"),
						"PYTHONUTF8":     os.Getenv("PYTHONUTF8"),
						"CWD":            wd,
					}
					raw, _ := json.Marshal(dump)
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}},
					})
				default:
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"error":   map[string]any{"code": CodeMethodNotFound, "message": "unknown tool"},
					})
				}
			}()
		}
	}

	if ignoreEOF {
		// Deliberately ignore stdin EOF to test SIGTERM/JobObject tree reaping.
		time.Sleep(5 * time.Minute)
	}
}

func TestStdioTransportEndToEnd(t *testing.T) {
	t.Setenv("INDIRECT_TEST", "secret-indirect-should-strip")
	t.Setenv("GATEWAY_SECRET", "secret-gateway-should-strip")
	t.Setenv("META_API_KEY", "secret-meta-should-strip")
	t.Setenv("AMBIENT_VAR", "must-not-expand-in-plugin")

	pidDir := t.TempDir()
	pluginRoot := t.TempDir()
	pluginData := t.TempDir()
	secretVal := "super-secret-token-987654321"

	var toolsChanged atomic.Int32
	listChangedCh := make(chan struct{}, 1)

	tr := NewStdioTransport(StdioConfig{
		ServerID:   "demo-plugin_mock",
		Command:    os.Args[0],
		Args:       []string{"-test.run=TestHelperProcess", "--", "${PLUGIN_ROOT}", "${PLUGIN_DATA}"},
		PluginRoot: pluginRoot,
		PluginData: pluginData,
		IsPlugin:   true,
		PIDDir:     pidDir,
		Variables: map[string]string{
			"MY_TOKEN": secretVal,
		},
		Env: map[string]string{
			"GO_WANT_MCP_HELPER_PROCESS": "server",
			"MCP_HELPER_SECRET_STDERR":   secretVal,
			"API_KEY":                    "${MY_TOKEN}",
			"LITERAL_OS":                 "${AMBIENT_VAR}",
		},
		Redact: func(s string) string {
			return strings.ReplaceAll(s, secretVal, "[REDACTED]")
		},
		TimeoutSeconds: 30,
	})

	client := NewClient(tr, ClientOptions{
		TimeoutSeconds: 30,
		OnToolsChanged: func() {
			toolsChanged.Add(1)
			select {
			case listChangedCh <- struct{}{}:
			default:
			}
		},
	})
	defer func() {
		_ = client.Close(context.Background())
	}()

	ctx := context.Background()
	initRes, err := client.Initialize(ctx)
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	if initRes.ServerInfo.Name != "mock-stdio" || !strings.Contains(initRes.Instructions, "verify query syntax") {
		t.Fatalf("unexpected InitializeResult: %+v", initRes)
	}

	// Paginated tools/list + UI metadata parsing.
	tools, err := client.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(tools) != 4 {
		t.Fatalf("expected 4 tools across 2 pages, got %d", len(tools))
	}
	var envTool, appOnlyTool *Tool
	for i := range tools {
		switch tools[i].Name {
		case "env_dump":
			envTool = &tools[i]
		case "app_only_helper":
			appOnlyTool = &tools[i]
		}
	}
	if envTool == nil || !envTool.HasUI || envTool.AppOnly || envTool.UIResourceURI != "ui://mock/env.html" {
		t.Fatalf("unexpected env_dump UI meta: %+v", envTool)
	}
	if appOnlyTool == nil || !appOnlyTool.HasUI || !appOnlyTool.AppOnly {
		t.Fatalf("unexpected app_only_helper UI meta: %+v", appOnlyTool)
	}

	// Call tool with progress notification + structuredContent.
	var progressMsgs []string
	var progMu sync.Mutex
	res, err := client.CallTool(ctx, "echo", map[string]any{"text": "hello"}, func(msg string) {
		progMu.Lock()
		progressMsgs = append(progressMsgs, msg)
		progMu.Unlock()
	})
	if err != nil {
		t.Fatalf("CallTool echo failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "echo:hello" {
		t.Fatalf("unexpected echo content: %+v", res.Content)
	}
	if !strings.Contains(string(res.StructuredContent), `"hello"`) {
		t.Fatalf("unexpected structuredContent: %s", string(res.StructuredContent))
	}
	progMu.Lock()
	gotProg := append([]string(nil), progressMsgs...)
	progMu.Unlock()
	if len(gotProg) == 0 || gotProg[0] != "working" {
		t.Fatalf("expected progress 'working', got %v", gotProg)
	}

	// Unbounded > 64 KiB JSON-RPC frame via linereader (128 KiB).
	bigRes, err := client.CallTool(ctx, "big_payload", nil, nil)
	if err != nil {
		t.Fatalf("big_payload failed: %v", err)
	}
	if len(bigRes.Content) != 1 || len(bigRes.Content[0].Text) != 128*1024 {
		t.Fatalf("expected 128 KiB text, got %d", len(bigRes.Content[0].Text))
	}

	// Oversized structuredContent (> 1 MiB) is stripped while preserving content.
	overRes, err := client.CallTool(ctx, "oversized_structured", nil, nil)
	if err != nil {
		t.Fatalf("oversized_structured failed: %v", err)
	}
	if !overRes.StructuredContentTruncated || len(overRes.StructuredContent) != 0 {
		t.Fatalf("expected >1MiB structuredContent to be capped, got len=%d truncated=%v", len(overRes.StructuredContent), overRes.StructuredContentTruncated)
	}

	// Verify variable expansion, plugin env exports, scrubbed daemon env, Windows UTF-8 env.
	envRes, err := client.CallTool(ctx, "env_dump", nil, nil)
	if err != nil {
		t.Fatalf("env_dump failed: %v", err)
	}
	var dump map[string]string
	if err := json.Unmarshal([]byte(envRes.Content[0].Text), &dump); err != nil {
		t.Fatalf("parse env_dump: %v", err)
	}
	if dump["PLUGIN_ROOT"] != pluginRoot || dump["PLUGIN_DATA"] != pluginData {
		t.Fatalf("plugin env mismatch: %+v", dump)
	}
	if dump["API_KEY"] != secretVal {
		t.Fatalf("declared variable did not expand: %q", dump["API_KEY"])
	}
	if dump["LITERAL_OS"] != "${AMBIENT_VAR}" {
		t.Fatalf("ambient OS var leaked/expanded in plugin config: %q", dump["LITERAL_OS"])
	}
	if dump["INDIRECT_TEST"] != "" || dump["GATEWAY_SECRET"] != "" || dump["META_API_KEY"] != "" {
		t.Fatalf("daemon secret env vars leaked to child: %+v", dump)
	}
	if runtime.GOOS == "windows" && dump["PYTHONUTF8"] != "1" {
		t.Fatalf("expected PYTHONUTF8=1 on Windows, got %q", dump["PYTHONUTF8"])
	}

	// Verify server-initiated unsupported request receives -32601 automatically.
	srvReqRes, err := client.CallTool(ctx, "test_server_request", nil, nil)
	if err != nil {
		t.Fatalf("test_server_request failed: %v", err)
	}
	if srvReqRes.Content[0].Text != strconv.Itoa(CodeMethodNotFound) {
		t.Fatalf("expected -32601 reply, got %q", srvReqRes.Content[0].Text)
	}

	// Verify notifications/tools/list_changed callback fires.
	if _, err := client.CallTool(ctx, "trigger_list_changed", nil, nil); err != nil {
		t.Fatalf("trigger_list_changed failed: %v", err)
	}
	select {
	case <-listChangedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnToolsChanged")
	}

	// Verify resources/list, resources/templates/list, resources/read, ping.
	resources, err := client.ListResources(ctx)
	if err != nil || len(resources) != 1 || resources[0].URI != "mem://doc1" {
		t.Fatalf("ListResources unexpected: %v %+v", err, resources)
	}
	templates, err := client.ListResourceTemplates(ctx)
	if err != nil || len(templates) != 1 {
		t.Fatalf("ListResourceTemplates unexpected: %v %+v", err, templates)
	}
	readRes, err := client.ReadResource(ctx, "mem://doc1")
	if err != nil || len(readRes.Contents) != 1 || readRes.Contents[0].Text != "resource-body:mem://doc1" {
		t.Fatalf("ReadResource unexpected: %v %+v", err, readRes)
	}
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	// Verify cancellation sends notifications/cancelled and unblocks caller.
	cancelCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, err = client.CallTool(cancelCtx, "slow_cancellable", nil, nil)
	if err == nil {
		t.Fatal("expected cancelled error")
	}

	// Wait briefly for stderr flush and verify secret redaction.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tail := strings.Join(client.StderrTail(), "\n")
		if strings.Contains(tail, "[REDACTED]") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	tail := strings.Join(client.StderrTail(), "\n")
	if strings.Contains(tail, secretVal) {
		t.Fatalf("stderr ring buffer leaked secret: %s", tail)
	}
	if !strings.Contains(tail, "[REDACTED]") {
		t.Fatalf("stderr ring buffer missing redacted line: %s", tail)
	}

	// Verify PID file exists while running and is removed on Close.
	entries, _ := os.ReadDir(pidDir)
	if len(entries) != 1 {
		t.Fatalf("expected 1 pid file while running, got %d", len(entries))
	}
	if err := client.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	entries, _ = os.ReadDir(pidDir)
	if len(entries) != 0 {
		t.Fatalf("expected pid file removed after Close, got %d", len(entries))
	}
}

func TestStdioRejectsDuplicateCaseCollidingTools(t *testing.T) {
	t.Parallel()
	tr := NewStdioTransport(StdioConfig{
		ServerID: "dup-test",
		Command:  os.Args[0],
		Args:     []string{"-test.run=TestHelperProcess"},
		Env: map[string]string{
			"GO_WANT_MCP_HELPER_PROCESS": "server",
			"MCP_HELPER_DUP_TOOLS":       "1",
		},
	})
	client := NewClient(tr, ClientOptions{TimeoutSeconds: 15})
	defer func() { _ = client.Close(context.Background()) }()

	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	if _, err := client.ListTools(ctx); err == nil || !strings.Contains(err.Error(), "colliding") {
		t.Fatalf("expected case-colliding duplicate tool error, got %v", err)
	}
}

func TestStdioReapsGrandchildTreeAndSweepsOrphans(t *testing.T) {
	t.Parallel()
	pidDir := t.TempDir()
	tr := NewStdioTransport(StdioConfig{
		ServerID: "tree-reap-test",
		Command:  os.Args[0],
		Args:     []string{"-test.run=TestHelperProcess"},
		PIDDir:   pidDir,
		Env: map[string]string{
			"GO_WANT_MCP_HELPER_PROCESS": "server",
			"MCP_HELPER_IGNORE_EOF":      "1",
		},
	})
	client := NewClient(tr, ClientOptions{TimeoutSeconds: 15})
	ctx := context.Background()
	if _, err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	childPID := tr.PID()
	childIdent, _ := processutil.Identity(childPID)

	res, err := client.CallTool(ctx, "spawn_grandchild", nil, nil)
	if err != nil {
		t.Fatalf("spawn_grandchild failed: %v", err)
	}
	parts := strings.SplitN(res.Content[0].Text, "|", 2)
	gcPID, err := strconv.Atoi(parts[0])
	if err != nil || gcPID <= 0 {
		t.Fatalf("invalid grandchild pid: %q", res.Content[0].Text)
	}
	gcIdent := parts[1]

	// Close must kill BOTH child (which ignores stdin EOF) AND its grandchild.
	if err := client.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !processutil.Matches(childPID, childIdent) && !processutil.Matches(gcPID, gcIdent) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if processutil.Matches(childPID, childIdent) {
		t.Fatalf("child pid %d survived Close", childPID)
	}
	if processutil.Matches(gcPID, gcIdent) {
		t.Fatalf("grandchild pid %d survived Close", gcPID)
	}

	// Test SweepOrphanPIDs on a standalone sleeper simulating a daemon SIGKILL orphan.
	orphanDir := t.TempDir()
	orphan := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
	orphan.Env = append(os.Environ(), "GO_WANT_MCP_HELPER_PROCESS=sleep")
	configureProcAttr(orphan)
	if err := orphan.Start(); err != nil {
		t.Fatalf("start orphan: %v", err)
	}
	oPID := orphan.Process.Pid
	oIdent, err := processutil.Identity(oPID)
	if err != nil {
		_ = orphan.Process.Kill()
		t.Fatalf("orphan identity: %v", err)
	}
	doneWait := make(chan struct{})
	go func() {
		_ = orphan.Wait()
		close(doneWait)
	}()

	pf := writeServerPIDFile(orphanDir, "orphan-srv", oPID, processGroupOf(oPID))
	if pf == "" {
		_ = orphan.Process.Kill()
		t.Fatal("failed to write orphan pid file")
	}

	reaped := SweepOrphanPIDs(orphanDir)
	if reaped != 1 {
		t.Fatalf("expected SweepOrphanPIDs to reap 1 orphan, got %d", reaped)
	}
	select {
	case <-doneWait:
	case <-time.After(5 * time.Second):
		_ = orphan.Process.Kill()
		t.Fatal("orphan process was not reaped")
	}
	if _, err := os.Stat(filepath.Join(orphanDir, filepath.Base(pf))); !os.IsNotExist(err) {
		t.Fatalf("expected orphan pid file to be removed")
	}
	_ = oIdent
}
