package core

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

type classifiedTestTool struct {
	name      string
	class     string
	delayByID map[string]time.Duration
	onRun     func(ctx context.Context, callID string, args json.RawMessage) (ToolResult, error)
}

func (t *classifiedTestTool) Name() string        { return t.name }
func (t *classifiedTestTool) Description() string { return "classified test tool" }
func (t *classifiedTestTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"tag":{"type":"string"}}}`)
}
func (t *classifiedTestTool) ToolConcurrencyClass(_ json.RawMessage) string {
	return t.class
}
func (t *classifiedTestTool) ToolTargetPaths(raw json.RawMessage) []string {
	var in struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(raw, &in) == nil && in.Path != "" {
		return []string{in.Path}
	}
	return nil
}
func (t *classifiedTestTool) Execute(ctx context.Context, args json.RawMessage, _ func(string)) (ToolResult, error) {
	id := ToolCallID(ctx)
	if t.delayByID != nil {
		if d := t.delayByID[id]; d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return ToolResult{}, ctx.Err()
			}
		}
	}
	if t.onRun != nil {
		return t.onRun(ctx, id, args)
	}
	return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ok:" + id}}}, nil
}

func TestParallelReadWaveConcurrencyAndDeterministicOrder(t *testing.T) {
	t.Parallel()
	var inFlight int32
	var maxInFlight int32
	startedCh := make(chan string, 4)

	readTool := &classifiedTestTool{
		name:  "read",
		class: ToolConcurrencyRead,
		delayByID: map[string]time.Duration{
			"c0": 30 * time.Millisecond, // finishes LAST
			"c1": 15 * time.Millisecond,
			"c2": 0, // finishes FIRST
		},
		onRun: func(ctx context.Context, callID string, args json.RawMessage) (ToolResult, error) {
			cur := atomic.AddInt32(&inFlight, 1)
			for {
				prev := atomic.LoadInt32(&maxInFlight)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxInFlight, prev, cur) {
					break
				}
			}
			startedCh <- callID
			time.Sleep(60 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "res-" + callID}}}, nil
		},
	}

	reg := NewRegistry(readTool)
	a := NewAgent(nil, "m", "", reg)
	a.PersistentTurns = true

	var appendedCallIDs []string
	a.OnMessageAppended = func(m provider.Message) {
		if m.Role == provider.RoleTool {
			for _, c := range m.Content {
				if tr, ok := c.(provider.ToolResultBlock); ok {
					appendedCallIDs = append(appendedCallIDs, tr.CallID)
				}
			}
		}
	}

	var resultEventIDs []string
	sink := func(ev AgentEvent) {
		if r, ok := ev.(EvToolResult); ok {
			resultEventIDs = append(resultEventIDs, r.ID)
		}
	}

	msg := provider.Message{
		Role: provider.RoleAssistant,
		Content: []provider.Content{
			provider.ToolCallBlock{ID: "c0", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			provider.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{"path":"b.go"}`)},
			provider.ToolCallBlock{ID: "c2", Name: "read", Arguments: json.RawMessage(`{"path":"c.go"}`)},
		},
	}

	toolMsg, hadErr, _ := a.executeToolsBatch(context.Background(), msg, sink)
	if hadErr {
		t.Fatalf("unexpected error in parallel read wave")
	}
	if got := atomic.LoadInt32(&maxInFlight); got < 2 {
		t.Fatalf("expected concurrent execution (maxInFlight >= 2), got %d", got)
	}
	wantOrder := []string{"c0", "c1", "c2"}
	if len(toolMsg.Content) != 3 {
		t.Fatalf("toolMsg content len = %d, want 3", len(toolMsg.Content))
	}
	for i, want := range wantOrder {
		tr := toolMsg.Content[i].(provider.ToolResultBlock)
		if tr.CallID != want {
			t.Fatalf("ToolResultBlock[%d].CallID = %q, want %q", i, tr.CallID, want)
		}
		if resultEventIDs[i] != want {
			t.Fatalf("EvToolResult[%d].ID = %q, want %q", i, resultEventIDs[i], want)
		}
		if appendedCallIDs[i] != want {
			t.Fatalf("WAL appended[%d].CallID = %q, want %q", i, appendedCallIDs[i], want)
		}
	}
}

func TestParallelWritePathDisjointConcurrentSamePathSerialized(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []string
	var activeDisjoint int32
	var maxDisjoint int32
	var activeSamePath int32
	var overlapViolation int32

	writeTool := &classifiedTestTool{
		name:  "edit",
		class: ToolConcurrencyWritePath,
		onRun: func(ctx context.Context, callID string, args json.RawMessage) (ToolResult, error) {
			var in struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(args, &in)
			if in.Path == "same.go" || in.Path == "./same.go" {
				if atomic.AddInt32(&activeSamePath, 1) > 1 {
					atomic.StoreInt32(&overlapViolation, 1)
				}
				mu.Lock()
				events = append(events, "start:"+callID)
				mu.Unlock()
				time.Sleep(40 * time.Millisecond)
				mu.Lock()
				events = append(events, "end:"+callID)
				mu.Unlock()
				atomic.AddInt32(&activeSamePath, -1)
				return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "edited " + callID}}}, nil
			}
			cur := atomic.AddInt32(&activeDisjoint, 1)
			for {
				prev := atomic.LoadInt32(&maxDisjoint)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxDisjoint, prev, cur) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			atomic.AddInt32(&activeDisjoint, -1)
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "edited " + callID}}}, nil
		},
	}

	readTool := &classifiedTestTool{
		name:  "read",
		class: ToolConcurrencyRead,
		onRun: func(ctx context.Context, callID string, args json.RawMessage) (ToolResult, error) {
			var in struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(args, &in)
			if in.Path == "same.go" {
				if atomic.LoadInt32(&activeSamePath) > 0 {
					atomic.StoreInt32(&overlapViolation, 1)
				}
				mu.Lock()
				events = append(events, "read:"+callID)
				mu.Unlock()
			}
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "read " + callID}}}, nil
		},
	}

	a := NewAgent(nil, "m", "", NewRegistry(writeTool, readTool))
	msg := provider.Message{
		Role: provider.RoleAssistant,
		Content: []provider.Content{
			provider.ToolCallBlock{ID: "w_same_1", Name: "edit", Arguments: json.RawMessage(`{"path":"same.go"}`)},
			provider.ToolCallBlock{ID: "w_disj_1", Name: "edit", Arguments: json.RawMessage(`{"path":"other1.go"}`)},
			provider.ToolCallBlock{ID: "w_disj_2", Name: "edit", Arguments: json.RawMessage(`{"path":"other2.go"}`)},
			provider.ToolCallBlock{ID: "r_same_after", Name: "read", Arguments: json.RawMessage(`{"path":"same.go"}`)},
			provider.ToolCallBlock{ID: "w_same_2", Name: "edit", Arguments: json.RawMessage(`{"path":"./same.go"}`)},
		},
	}

	toolMsg, hadErr, _ := a.executeToolsBatch(context.Background(), msg, nil)
	if hadErr {
		t.Fatalf("unexpected error: %+v", toolMsg)
	}
	if atomic.LoadInt32(&overlapViolation) != 0 {
		t.Fatalf("detected concurrent access on same canonical path: %v", events)
	}
	if got := atomic.LoadInt32(&maxDisjoint); got < 2 {
		t.Fatalf("expected disjoint write_path calls to run concurrently, maxDisjoint=%d", got)
	}
	wantSameOrder := []string{"start:w_same_1", "end:w_same_1", "read:r_same_after", "start:w_same_2", "end:w_same_2"}
	if len(events) != len(wantSameOrder) {
		t.Fatalf("same.go event order = %v, want %v", events, wantSameOrder)
	}
	for i := range wantSameOrder {
		if events[i] != wantSameOrder[i] {
			t.Fatalf("same.go event[%d] = %q, want %q (all: %v)", i, events[i], wantSameOrder[i], events)
		}
	}
}

func TestParallelExclusiveBarrierAndSemaphoreCap(t *testing.T) {
	t.Parallel()
	var inFlight int32
	var maxInFlight int32
	var barrierOverlap int32
	var readsActive int32

	readTool := &classifiedTestTool{
		name:  "read",
		class: ToolConcurrencyRead,
		onRun: func(ctx context.Context, callID string, args json.RawMessage) (ToolResult, error) {
			atomic.AddInt32(&readsActive, 1)
			cur := atomic.AddInt32(&inFlight, 1)
			for {
				prev := atomic.LoadInt32(&maxInFlight)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxInFlight, prev, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			atomic.AddInt32(&readsActive, -1)
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: callID}}}, nil
		},
	}
	// Plain dummyTool does NOT implement ToolConcurrencyClassifier -> exclusive barrier.
	execTool := &classifiedTestTool{
		name:  "bash",
		class: ToolConcurrencyExclusive,
		onRun: func(ctx context.Context, callID string, args json.RawMessage) (ToolResult, error) {
			if atomic.LoadInt32(&readsActive) > 0 {
				atomic.StoreInt32(&barrierOverlap, 1)
			}
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "barrier"}}}, nil
		},
	}

	a := NewAgent(nil, "m", "", NewRegistry(readTool, execTool))
	var blocks []provider.Content
	// 14 parallel reads -> capped by maxParallelTools (10), followed by an exclusive barrier, then 2 reads.
	for i := 0; i < 14; i++ {
		blocks = append(blocks, provider.ToolCallBlock{
			ID:        fmt.Sprintf("r%d", i),
			Name:      "read",
			Arguments: json.RawMessage(fmt.Sprintf(`{"path":"f%d.go"}`, i)),
		})
	}
	blocks = append(blocks, provider.ToolCallBlock{ID: "b0", Name: "bash", Arguments: json.RawMessage(`{"tag":"sync"}`)})
	blocks = append(blocks,
		provider.ToolCallBlock{ID: "r14", Name: "read", Arguments: json.RawMessage(`{"path":"f14.go"}`)},
		provider.ToolCallBlock{ID: "r15", Name: "read", Arguments: json.RawMessage(`{"path":"f15.go"}`)},
	)

	toolMsg, hadErr, _ := a.executeToolsBatch(context.Background(), provider.Message{
		Role:    provider.RoleAssistant,
		Content: blocks,
	}, nil)
	if hadErr {
		t.Fatal("unexpected error")
	}
	if len(toolMsg.Content) != 17 {
		t.Fatalf("got %d tool results, want 17", len(toolMsg.Content))
	}
	if atomic.LoadInt32(&barrierOverlap) != 0 {
		t.Fatal("exclusive barrier ran concurrently with read wave")
	}
	if got := atomic.LoadInt32(&maxInFlight); got > maxParallelTools {
		t.Fatalf("semaphore cap violated: maxInFlight=%d > %d", got, maxParallelTools)
	}
	if got := atomic.LoadInt32(&maxInFlight); got < 2 {
		t.Fatalf("expected concurrent reads, got maxInFlight=%d", got)
	}
}

func TestParallelWaveCancelsSiblingsCleanly(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var started int32
	readTool := &classifiedTestTool{
		name:  "read",
		class: ToolConcurrencyRead,
		onRun: func(c context.Context, callID string, _ json.RawMessage) (ToolResult, error) {
			if atomic.AddInt32(&started, 1) == 2 {
				cancel()
			}
			<-c.Done()
			return ToolResult{}, c.Err()
		},
	}

	a := NewAgent(nil, "m", "", NewRegistry(readTool))
	toolMsg, hadErr, _ := a.executeToolsBatch(ctx, provider.Message{
		Role: provider.RoleAssistant,
		Content: []provider.Content{
			provider.ToolCallBlock{ID: "c0", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			provider.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{"path":"b.go"}`)},
		},
	}, nil)
	if !hadErr {
		t.Fatal("expected aborted error results")
	}
	if len(toolMsg.Content) != 2 {
		t.Fatalf("expected 2 results preserving call pairing, got %d", len(toolMsg.Content))
	}
}
