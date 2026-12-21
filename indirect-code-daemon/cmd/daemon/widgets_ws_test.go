package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
)

func (h *wsHarness) waitForEvent(t *testing.T, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.mu.Lock()
		for i := len(h.sent) - 1; i >= 0; i-- {
			if match(h.sent[i]) {
				m := h.sent[i]
				h.mu.Unlock()
				return m
			}
		}
		h.mu.Unlock()
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWSHostBusyErrorIncludesRequestIDAndSessionID(t *testing.T) {
	t.Parallel()
	h := newWSHarness(t)
	h.mkSession(t, "s_busy")

	// Saturate hostLane so subsequent pushes immediately invoke onBusy.
	h.server.hostLane.mu.Lock()
	h.server.hostLane.running = true
	h.server.hostLane.queue = make([]func(), tuneDispatchQueue)
	h.server.hostLane.mu.Unlock()
	defer func() {
		h.server.hostLane.mu.Lock()
		h.server.hostLane.running = false
		h.server.hostLane.queue = nil
		h.server.hostLane.mu.Unlock()
	}()

	// 1) Host-level command (sessionId == "") overflow -> includes requestId.
	h.send(map[string]any{
		"type":      "create_session",
		"requestId": "req_host_busy",
		"cwd":       "/tmp",
		"title":     "x",
		"model":     "m",
	})
	ev1 := h.waitForEvent(t, func(m map[string]any) bool {
		return m["type"] == "error" && m["requestId"] == "req_host_busy"
	})
	if ev1 == nil {
		t.Fatalf("missing Host busy error with requestId=req_host_busy; sent=%+v", h.sent)
	}
	if ev1["message"] != "Host busy" {
		t.Fatalf("message = %v, want Host busy", ev1["message"])
	}

	// 2) Cancel command (routed to hostLane with sessionId) -> includes requestId and sessionId.
	h.send(map[string]any{
		"type":      "cancel",
		"sessionId": "s_busy",
		"requestId": "req_cancel_busy",
	})
	ev2 := h.waitForEvent(t, func(m map[string]any) bool {
		return m["type"] == "error" && m["requestId"] == "req_cancel_busy"
	})
	if ev2 == nil {
		t.Fatalf("missing Host busy error with requestId=req_cancel_busy")
	}
	if ev2["sessionId"] != "s_busy" || ev2["message"] != "Host busy" {
		t.Fatalf("unexpected cancel busy error: %+v", ev2)
	}

	// 3) configure_session host-lane half overflow -> includes requestId and sessionId.
	h.send(map[string]any{
		"type":      "configure_session",
		"sessionId": "s_busy",
		"requestId": "req_cfg_busy",
		"model":     "m2",
		"options":   map[string]any{},
	})
	ev3 := h.waitForEvent(t, func(m map[string]any) bool {
		return m["type"] == "error" && m["requestId"] == "req_cfg_busy" && m["message"] == "Host busy"
	})
	if ev3 == nil {
		t.Fatalf("missing Host busy error for configure_session with requestId=req_cfg_busy")
	}
	if ev3["sessionId"] != "s_busy" {
		t.Fatalf("configure_session busy sessionId = %v, want s_busy", ev3["sessionId"])
	}
}

func TestWSGetWidgetOffLaneFoundNotFoundAndBusy(t *testing.T) {
	t.Parallel()
	h := newWSHarness(t)
	st := newDiskStore(h.dir)
	rec := &SessionRecord{
		ID: "s_wid", CWD: "/tmp", Title: "widgets", Model: "m", Status: "idle", CreatedAt: 1, UpdatedAt: 1,
		Widgets: []tools.WidgetFile{{
			ID:          "chart_1",
			Source:      "export default function App(){ return <div>hi</div>; }",
			Placeholder: "Chart 1",
			Size:        53,
			UpdatedAt:   100,
		}},
	}
	if err := st.saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}

	// Start a real running turn worker that stays blocked, AND block the session
	// dispatch lane for s_wid, proving get_widget executes off-lane without stalling.
	workerStarted := make(chan struct{})
	releaseWorker := make(chan struct{})
	h.sup.testStartWorker = func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		close(workerStarted)
		select {
		case <-releaseWorker:
		case <-ctx.Done():
		}
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerFinishedMsg{gen: snap.gen}}
	}
	defer close(releaseWorker)

	h.send(map[string]any{
		"type":      "prompt",
		"sessionId": "s_wid",
		"requestId": "req_prompt",
		"text":      "keep running",
	})
	select {
	case <-workerStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for running turn worker")
	}

	// Also occupy the session dispatch lane for s_wid with a blocking closure.
	laneEntered := make(chan struct{})
	releaseLane := make(chan struct{})
	h.server.lanesMu.Lock()
	lane := h.server.lanes["s_wid"]
	if lane == nil {
		lane = &dispatchLane{}
		h.server.lanes["s_wid"] = lane
	}
	h.server.lanesMu.Unlock()
	lane.pushFn(func() {
		close(laneEntered)
		<-releaseLane
	}, func() {})
	defer close(releaseLane)
	select {
	case <-laneEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for session lane blocker")
	}

	// 1) Existing widget returns found: true + widget payload immediately while turn & lane are blocked.
	h.send(map[string]any{
		"type":      "get_widget",
		"sessionId": "s_wid",
		"requestId": "wg_found",
		"widgetId":  "chart_1",
	})
	gotFound := h.waitForEvent(t, func(m map[string]any) bool {
		return m["type"] == "widget_data" && m["requestId"] == "wg_found"
	})
	if gotFound == nil {
		t.Fatal("get_widget stalled behind blocked session lane / running turn")
	}
	if gotFound["found"] != true {
		t.Fatalf("found = %v, want true (resp=%+v)", gotFound["found"], gotFound)
	}
	wMap, _ := gotFound["widget"].(map[string]any)
	if wMap["id"] != "chart_1" || wMap["source"] != rec.Widgets[0].Source {
		t.Fatalf("unexpected widget payload: %+v", wMap)
	}

	// 2) Missing widget in existing session returns authoritative found: false.
	h.send(map[string]any{
		"type":      "get_widget",
		"sessionId": "s_wid",
		"requestId": "wg_missing",
		"widgetId":  "no_such_widget",
	})
	gotMissing := h.waitForEvent(t, func(m map[string]any) bool {
		return m["type"] == "widget_data" && m["requestId"] == "wg_missing"
	})
	if gotMissing == nil {
		t.Fatal("no widget_data for missing widget")
	}
	if gotMissing["found"] != false {
		t.Fatalf("found = %v, want false (resp=%+v)", gotMissing["found"], gotMissing)
	}
	if _, hasWidget := gotMissing["widget"]; hasWidget {
		t.Fatalf("missing widget must not carry widget payload: %+v", gotMissing)
	}

	// 3) Nonexistent session returns found: false (not busy).
	h.send(map[string]any{
		"type":      "get_widget",
		"sessionId": "s_nonexistent",
		"requestId": "wg_nosess",
		"widgetId":  "chart_1",
	})
	gotNoSess := h.waitForEvent(t, func(m map[string]any) bool {
		return m["type"] == "widget_data" && m["requestId"] == "wg_nosess"
	})
	if gotNoSess == nil || gotNoSess["found"] != false {
		t.Fatalf("nonexistent session widget_data = %+v, want found:false", gotNoSess)
	}
	if gotNoSess["busy"] == true {
		t.Fatalf("nonexistent session must not report busy: %+v", gotNoSess)
	}

	// 4) Session exists on disk (v2 directory present) but cannot be read right now -> busy: true (NOT found: false).
	busyDir := filepath.Join(h.dir, "sessions", "s_corrupt_busy")
	if err := os.MkdirAll(busyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(busyDir, "meta.json"), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.send(map[string]any{
		"type":      "get_widget",
		"sessionId": "s_corrupt_busy",
		"requestId": "wg_busy",
		"widgetId":  "chart_1",
	})
	gotBusy := h.waitForEvent(t, func(m map[string]any) bool {
		return m["type"] == "widget_data" && m["requestId"] == "wg_busy"
	})
	if gotBusy == nil {
		t.Fatal("no widget_data for unreadable existing session")
	}
	if gotBusy["busy"] != true || gotBusy["error"] != "Session busy" {
		t.Fatalf("expected busy:true error:Session busy, got %+v", gotBusy)
	}
	if _, hasFound := gotBusy["found"]; hasFound {
		t.Fatalf("busy response must NOT emit found:false: %+v", gotBusy)
	}

	// 5) Media read queue overflow emits busy: true with requestId and NO found: false.
	h.server.mediaMu.Lock()
	h.server.mediaDispatching = true
	h.server.mediaQueue = make([]func(), tuneDispatchQueue)
	h.server.mediaMu.Unlock()
	h.send(map[string]any{
		"type":      "get_widget",
		"sessionId": "s_wid",
		"requestId": "wg_qbusy",
		"widgetId":  "chart_1",
	})
	h.server.mediaMu.Lock()
	h.server.mediaDispatching = false
	h.server.mediaQueue = nil
	h.server.mediaMu.Unlock()
	gotQBusy := h.waitForEvent(t, func(m map[string]any) bool {
		return m["type"] == "widget_data" && m["requestId"] == "wg_qbusy"
	})
	if gotQBusy == nil || gotQBusy["busy"] != true || gotQBusy["error"] != "Host busy" {
		t.Fatalf("queue overflow widget_data = %+v, want busy:true error:Host busy", gotQBusy)
	}
	if _, hasFound := gotQBusy["found"]; hasFound {
		t.Fatalf("queue overflow must not emit found:false: %+v", gotQBusy)
	}
}

func TestWidgetStoreWALPersistenceCommitReloadAndGenGate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st := newDiskStore(dir)
	sid := "s_wal_widgets"
	initRec := &SessionRecord{
		ID: sid, CWD: "/tmp", Title: "wal widgets", Model: "m", Status: "idle",
		CreatedAt: 10, UpdatedAt: 10,
	}
	if err := st.saveSessionSync(initRec); err != nil {
		t.Fatal(err)
	}

	wal, err := st.openWAL(sid, &walHeader{TurnIndex: 1, StartedAt: 20, Model: "m", Prompt: "build widget"})
	if err != nil {
		t.Fatalf("openWAL failed: %v", err)
	}
	act := &sessionActor{
		id:    sid,
		rec:   cloneRecord(initRec),
		store: st,
		wal:   wal,
		gen:   2,
	}

	// 1) Stale worker gen is rejected without mutating rec.Widgets.
	staleCh := make(chan widgetStoreResult, 1)
	act.onWidgetStore(widgetStoreMsg{
		gen:   1,
		op:    "set",
		id:    "stale_w",
		file:  tools.WidgetFile{ID: "stale_w", Source: "stale"},
		Reply: staleCh,
	})
	if res := <-staleCh; res.err != errStaleWorker {
		t.Fatalf("stale gen err = %v, want errStaleWorker", res.err)
	}
	if len(act.rec.Widgets) != 0 {
		t.Fatalf("stale write mutated rec.Widgets: %+v", act.rec.Widgets)
	}

	// 2) Active worker writes widget -> flushed into WAL immediately before commitWAL.
	w1 := tools.WidgetFile{
		ID:          "sim_3d",
		Source:      "export default function App(){ return <canvas />; }",
		Placeholder: "3D Sim",
		Size:        51,
		UpdatedAt:   200,
	}
	setCh := make(chan widgetStoreResult, 1)
	act.onWidgetStore(widgetStoreMsg{gen: 2, op: "set", id: w1.ID, file: w1, Reply: setCh})
	if res := <-setCh; res.err != nil || !res.found {
		t.Fatalf("set widget failed: %+v", res)
	}

	// Disk hot-fused read BEFORE commitWAL must recover the widget from WAL replay.
	fusedBefore, _, err := newDiskStore(dir).loadSessionHotFused(sid, false)
	if err != nil {
		t.Fatalf("loadSessionHotFused before commit failed: %v", err)
	}
	if len(fusedBefore.Widgets) != 1 || fusedBefore.Widgets[0].ID != "sim_3d" || fusedBefore.Widgets[0].Source != w1.Source {
		t.Fatalf("WAL replay lost widget before commit: %+v", fusedBefore.Widgets)
	}

	// 3) Commit WAL and reload from a fresh diskStore -> widget persists in v2 meta.json.
	if err := st.commitWAL(sid, act.rec, act.wal); err != nil {
		t.Fatalf("commitWAL failed: %v", err)
	}
	act.wal = nil

	reloadedHot, _, err := newDiskStore(dir).loadSessionHotFused(sid, false)
	if err != nil {
		t.Fatalf("loadSessionHotFused after commit failed: %v", err)
	}
	if len(reloadedHot.Widgets) != 1 || reloadedHot.Widgets[0].ID != "sim_3d" || reloadedHot.Widgets[0].Source != w1.Source {
		t.Fatalf("widget lost after commitWAL + hot reload: %+v", reloadedHot.Widgets)
	}
	reloadedFull, err := newDiskStore(dir).loadSession(sid)
	if err != nil {
		t.Fatalf("loadSession after commit failed: %v", err)
	}
	if len(reloadedFull.Widgets) != 1 || reloadedFull.Widgets[0].ID != "sim_3d" {
		t.Fatalf("widget lost after commitWAL + full reload: %+v", reloadedFull.Widgets)
	}

	// 4) Delete widget when idle persists cleanly without aliasing previous slice.
	snapBeforeDelete := act.rec.Widgets
	delCh := make(chan widgetStoreResult, 1)
	act.onWidgetStore(widgetStoreMsg{gen: 2, op: "delete", id: "sim_3d", Reply: delCh})
	if res := <-delCh; res.err != nil || !res.found {
		t.Fatalf("delete widget failed: %+v", res)
	}
	if len(snapBeforeDelete) != 1 || snapBeforeDelete[0].ID != "sim_3d" {
		t.Fatalf("delete mutated previous slice backing array: %+v", snapBeforeDelete)
	}
	afterDel, _, err := newDiskStore(dir).loadSessionHotFused(sid, false)
	if err != nil {
		t.Fatalf("reload after delete failed: %v", err)
	}
	if len(afterDel.Widgets) != 0 {
		t.Fatalf("deleted widget survived reload: %+v", afterDel.Widgets)
	}
}
