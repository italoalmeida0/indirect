package runner

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/processutil"
)

// flushBound is the output flush cadence (decided D4): the log is the
// buffer — memory is bounded by one chunk, never by output size.
// killGrace is the TERM → KILL escalation window (GNU timeout's
// --kill-after semantics).
var killGrace = 3 * time.Second

// EffectiveKillGrace resolves the TERM -> KILL escalation window: an explicit
// positive override wins, then ICD_KILL_GRACE (for test harnesses), then the
// 3-second production default.
func EffectiveKillGrace(override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	if raw := os.Getenv("ICD_KILL_GRACE"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return killGrace
}

const (
	flushMaxLen = 64 * 1024
	pingEvery   = 2 * time.Second
	// stateWriteEvery throttles heartbeatAt persistence (pid liveness is
	// the real liveness check; this is GC bookkeeping).
	stateWriteEvery = 10 * time.Second
)

// BinaryName is the self-copied runner binary name inside runners/
// (decided D3): one per version, GC key.
func BinaryName(version string) string {
	if os.PathSeparator == '\\' {
		return "indirect-code-runner-" + version + ".exe"
	}
	return "indirect-code-runner-" + version
}

// BinaryPath is <root>/runners/indirect-code-runner-<version>[.exe].
func BinaryPath(root, version string) string {
	return filepath.Join(RunnersDir(root), BinaryName(version))
}

// Run owns one command from start to terminal state. It NEVER waits for
// a parent (decided D1): the command starts immediately; the socket only
// accelerates delivery. Returns the process exit code.
func Run(spec Spec) int { return runWith(spec, runOptions{}) }

// Instance-scoped seams let tests fail publication without global races or
// production environment-variable fault switches.
type runOptions struct {
	writeState func(string, *State) error
	copyLog    func(Spec) error
	attempts   int
	retryDelay time.Duration
	barrier    func(string)
}

func runWith(spec Spec, opts runOptions) int {
	if opts.writeState == nil {
		opts.writeState = WriteState
	}
	if opts.copyLog == nil {
		opts.copyLog = copyAtTerminal
	}
	if opts.attempts == 0 {
		opts.attempts = 6
	}
	if opts.retryDelay == 0 {
		opts.retryDelay = 200 * time.Millisecond
	}
	publish := func(fn func() error) error {
		var err error
		for i := 0; i < opts.attempts; i++ {
			if err = fn(); err == nil {
				return nil
			}
			if i+1 < opts.attempts {
				time.Sleep(opts.retryDelay * time.Duration(i+1))
			}
		}
		return err
	}

	if err := spec.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	// Capture termination before starting a child. A stop can arrive while
	// its durable identity or IPC endpoint is still being published; the
	// default TERM action would kill the runner and strand that child.
	sigc := make(chan os.Signal, 2)
	signal.Notify(sigc, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigc)
	startedAt := NowMs()

	// 1. Live log first (D8): runners/out/<identity>.log, GC-exempt.
	if err := os.MkdirAll(filepath.Dir(spec.OutPath), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "runner: out dir:", err)
		return 2
	}
	// O_RDWR (not O_WRONLY): the broadcaster READS the same file handle to
	// fan output to connected parents (V2R-010) — a write-only handle made
	// every ReadAt fail, so no `out` frames ever flowed.
	out, err := os.OpenFile(spec.OutPath, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "runner: out file:", err)
		return 2
	}
	defer out.Close()

	identity, err := processutil.Identity(os.Getpid())
	if err != nil {
		return 75
	}

	// 2. State file IMMEDIATELY (durability never waits).
	st := &State{
		V: 1, Proto: ProtoVersion, RunnerVersion: spec.RunnerVersion,
		JobID: spec.JobID, SessionID: spec.SessionID, Kind: spec.Kind,
		Label: spec.Label, Command: spec.Command, Fingerprint: spec.Fingerprint, NoDedupe: spec.NoDedupe, PID: os.Getpid(), ProcessIdentity: identity, StartedAt: startedAt,
		LogPath: spec.OutPath, BrainPath: spec.BrainPath,
		Status: StatusRunning, HeartbeatAt: startedAt,
	}
	if err := opts.writeState(spec.Root, st); err != nil {
		fmt.Fprintln(os.Stderr, "runner: state:", err)
		return 2
	}

	// 3. Start only the trusted bootstrap, blocked on a private pipe.
	exe, err := os.Executable()
	if err != nil {
		return 75
	}
	gateRead, gateWrite, err := os.Pipe()
	if err != nil {
		return 75
	}
	defer gateRead.Close()
	defer gateWrite.Close()
	cmd := exec.Command(exe, "--runner-command")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = gateRead, out, out
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return 75
	}
	_ = gateRead.Close()
	killCommand, closeOwnership, err := ownCommand(cmd, EffectiveKillGrace(spec.KillGrace))
	if err != nil {
		_ = gateWrite.Close()
		_ = cmd.Wait()
		return 75
	}
	defer closeOwnership()
	abortLaunch := func() int {
		_ = gateWrite.Close()
		killCommand()
		_ = cmd.Wait()
		return 75
	}
	if opts.barrier != nil {
		opts.barrier("bootstrap-created")
	}
	st.CmdPID, st.CmdPgid = cmd.Process.Pid, processGroupOf(cmd.Process.Pid)
	st.CommandIdentity, err = processutil.Identity(st.CmdPID)
	if err != nil {
		return abortLaunch()
	}
	if err := opts.writeState(spec.Root, st); err != nil {
		return abortLaunch()
	}
	if opts.barrier != nil {
		opts.barrier("ownership-published")
	}

	// 4. Bind loopback IPC endpoint BEFORE releasing the launch gate so
	// --runner-command receives ControlAddr + ControlToken over its private pipe
	// (never in os.Environ) and blocks ControlPort inside its network policy.
	ln, token := listenLoopback()
	var lnPort int
	launchPayload := commandLaunch{Spec: spec}
	if ln != nil {
		_, portStr, _ := net.SplitHostPort(ln.Addr().String())
		lnPort, _ = strconv.Atoi(portStr)
		launchPayload.ControlAddr = ln.Addr().String()
		launchPayload.ControlToken = token
		if launchPayload.Spec.Jail != nil {
			clonedJail := *launchPayload.Spec.Jail
			clonedJail.ControlPort = lnPort
			launchPayload.Spec.Jail = &clonedJail
		}
	}

	// 5. Wiring: output broadcaster + connection manager + signals.
	// Tail through an independent read-only handle so Windows FD.Pread never
	// mutates the child's inherited stdout/stderr file offset, and join
	// bc.stop() before closing bcFile/out so ReadAt can never race with Close.
	bcFile := out
	if r, openErr := os.Open(spec.OutPath); openErr == nil {
		bcFile = r
		defer r.Close()
	}
	bc := newBroadcaster(bcFile)
	go bc.run()
	defer bc.stop()
	// Arm escalation independently of Wait: the command leader itself may
	// ignore TERM. Cancellation and normal completion share one reaper,
	// which is joined before the terminal record is published.
	var reapOnce sync.Once
	var reapErr error
	reaped := make(chan struct{})
	startReap := func() {
		reapOnce.Do(func() {
			go func() {
				defer close(reaped)
				reapErr = killCommand()
			}()
		})
	}
	serve := newServer(spec, token, bc, startReap)
	if ln != nil {
		defer ln.Close()
		go serve.serve(ln)
	}

	encoder := json.NewEncoder(gateWrite)
	if err := encoder.Encode(launchPayload); err != nil {
		return abortLaunch()
	}
	if err := encoder.Encode(true); err != nil {
		return abortLaunch()
	}
	_ = gateWrite.Close()
	if opts.barrier != nil {
		opts.barrier("payload-released")
	}

	if ln != nil {
		host, _, _ := net.SplitHostPort(ln.Addr().String())
		st.Transport = Transport{Type: "tcp", Host: host, Port: lnPort, Token: token}
		if err := opts.writeState(spec.Root, st); err != nil {
			_ = ln.Close()
			ln = nil
			st.Transport = Transport{}
			serve.markTransportPublished(false)
		} else {
			serve.markTransportPublished(true)
		}
	} else {
		serve.markTransportPublished(false)
	}

	// Terminal signals become graceful kills (state + copy survive).
	signalsDone := make(chan struct{})
	defer close(signalsDone)
	go func() {
		select {
		case <-sigc:
			serve.markKilled("signal")
			startReap()
		case <-signalsDone:
		}
	}()

	// Heartbeat bookkeeping (V2R-004): ONE owner for state mutation +
	// serialization (stMu), and the heartbeat is STOPPED + JOINED before
	// the terminal write so a running-state write can never race or
	// regress the final record.
	stMu := &sync.Mutex{}
	hbStop := make(chan struct{})
	hbDone := make(chan struct{})
	hbEvery := spec.StateWriteEvery
	if hbEvery <= 0 {
		hbEvery = stateWriteEvery
	}
	hb := time.NewTicker(hbEvery)
	go func() {
		defer close(hbDone)
		for {
			select {
			case <-hbStop:
				return
			case <-hb.C:
				stMu.Lock()
				st.Touch()
				_ = opts.writeState(spec.Root, st)
				stMu.Unlock()
			}
		}
	}()
	stopHeartbeat := func() {
		hb.Stop()
		close(hbStop)
		<-hbDone
	}

	// 6. Wait for the command — the one true terminal.
	waitErr := cmd.Wait()
	// Canonical codes (Tier 4): 128+signal on POSIX signal deaths.
	code := exitCodeOf(waitErr)
	// OWN the whole tree before finishing (V2R-002): a TERM-resistant
	// descendant must not outlive the runner that claimed the task ended.
	// Escalation (TERM → grace → KILL + ppid sweep) is synchronous here.
	startReap()
	<-reaped
	if reapErr != nil {
		stopHeartbeat()
		// The tree did not drain: the outcome is unknown — but the state
		// MUST say so (audit bug 67). Returning without a terminal record
		// left state.json "running" forever and boot's F6 later reported
		// the completed command as OutcomeUnknown with no run record.
		end := NowMs()
		code := 75
		stMu.Lock()
		st.Status = StatusDone
		st.OutcomeUnknown = true
		st.ExitCode, st.EndedAt = &code, &end
		stMu.Unlock()
		_ = opts.writeState(spec.Root, st)
		return 75
	}
	// Let the tail catch the last bytes before the copy.
	bc.drain()

	// 7. Flush the source before committing any terminal outcome.
	if err := publish(out.Sync); err != nil {
		stopHeartbeat()
		return 75
	}

	// Terminal transition (any outcome): state FIRST, then COPY.
	// Quiesce the heartbeat before publishing the terminal record.
	stopHeartbeat()
	end := NowMs()
	if serve.wasKilled() && code == 0 {
		code = 137 // killed: report it honestly even if the shell said 0
	}
	stMu.Lock()
	if serve.wasKilled() {
		st.Status = StatusKilled
	} else {
		st.Status = StatusDone
	}
	st.ExitCode, st.EndedAt = &code, &end
	stMu.Unlock()
	if opts.barrier != nil {
		opts.barrier("before-terminal-publication")
	}
	if err := publish(func() error { return opts.writeState(spec.Root, st) }); err != nil {
		fmt.Fprintln(os.Stderr, "runner: completion persistence failed; outcome requires recovery")
		return 75
	}
	if err := publish(func() error { return opts.copyLog(spec) }); err != nil {
		fmt.Fprintln(os.Stderr, "runner: output publication failed; source log retained")
		return 75
	}
	st.OutputReady = true
	if err := publish(func() error { return opts.writeState(spec.Root, st) }); err != nil {
		return 75
	}
	if opts.barrier != nil {
		opts.barrier("after-terminal-publication")
	}
	serve.sendDone(code, end)

	// 8. Self-clean (D3): last of my generation + newer binary present.
	maybeSelfClean(spec)
	return code
}

// copyAtTerminal COPIES the live out log to the brain location (D8:
// copy, never move — the out original stays, GC-exempt).
func copyAtTerminal(spec Spec) error {
	return durable.Copy(spec.OutPath, spec.BrainPath)
}

// maybeSelfClean removes this generation's runner binary when it is the
// last one alive AND a newer binary exists (decided D3).
func maybeSelfClean(spec Spec) {
	if spec.RunnerVersion == "" {
		return
	}
	states, invalid := ScanStates(spec.Root)
	if len(invalid) != 0 {
		return
	} // preserve binaries while ownership is uncertain
	for _, other := range states {
		if other.JobID == spec.JobID || other.RunnerVersion != spec.RunnerVersion || other.Terminal() {
			continue
		}
		if processutil.Matches(other.PID, other.ProcessIdentity) || (other.ProcessIdentity == "" && processAlive(other.PID)) {
			return // a sibling of my generation still runs
		}
	}
	// Newer binary present? (any other indirect-code-runner-* file)
	entries, err := os.ReadDir(RunnersDir(spec.Root))
	if err != nil {
		return
	}
	newer := false
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, "indirect-code-runner-") && name != BinaryName(spec.RunnerVersion) {
			newer = true
			break
		}
	}
	if newer {
		_ = os.Remove(BinaryPath(spec.Root, spec.RunnerVersion))
	}
}

// ---- IPC server side ----

type server struct {
	spec                 Spec
	token                string
	bc                   *broadcast
	killFn               func()
	startedAt            time.Time
	mu                   sync.Mutex
	killed               bool
	apprMu               sync.Mutex
	cmdConn              *Conn
	daemonConn           *Conn
	daemonAttachCh       chan struct{}
	daemonAttached       bool
	daemonDetached       bool
	transportReadyCh     chan struct{}
	transportPublished   bool
	transportPublishedOK bool
	transportPublishedAt time.Time
	pendingReqs          map[string]struct{}
}

func newServer(spec Spec, token string, bc *broadcast, killFn func()) *server {
	return &server{
		spec:             spec,
		token:            token,
		bc:               bc,
		killFn:           killFn,
		startedAt:        time.Now(),
		daemonAttachCh:   make(chan struct{}),
		transportReadyCh: make(chan struct{}),
		pendingReqs:      make(map[string]struct{}),
	}
}

func (s *server) markTransportPublished(ok bool) {
	s.apprMu.Lock()
	if !s.transportPublished {
		s.transportPublished = true
		s.transportPublishedOK = ok
		s.transportPublishedAt = time.Now()
		close(s.transportReadyCh)
	}
	s.apprMu.Unlock()
}

func (s *server) markKilled(reason string) {
	s.mu.Lock()
	already := s.killed
	s.killed = true
	s.mu.Unlock()
	if !already {
		_ = reason
	}
}

func (s *server) wasKilled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.killed
}

func (s *server) killf() {
	s.markKilled("kill")
	if s.killFn != nil {
		s.killFn()
	}
}

func (s *server) sendDone(code int, end int64) {
	doneMsg := Done{Type: VerbDone, ExitCode: code, EndedAt: end}
	s.bc.broadcast(func(c *Conn) {
		_ = c.Send(doneMsg)
	})
	s.apprMu.Lock()
	dc := s.daemonConn
	s.apprMu.Unlock()
	if dc != nil {
		_ = dc.Send(doneMsg)
	}
}

// serve accepts sequential parent connections (a restarted parent simply
// dials again). The socket is an optimization: errors are always fine.
func (s *server) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *server) handle(raw net.Conn) {
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
	c := NewConn(raw)

	// Handshake: the peer greets first (hello{token, role, logCursor}).
	msg, err := c.Recv()
	if err != nil {
		return
	}
	hello, ok := msg.(*Hello)
	if !ok || hello.Token != s.token || hello.Proto != ProtoVersion {
		return // proto mismatch or bad token: silent file-only fallback
	}
	_ = raw.SetDeadline(time.Time{})

	switch hello.Role {
	case "command":
		s.handleCommandConn(raw, c)
		return
	case "daemon":
		s.handleDaemonConn(raw, c)
		return
	}

	cursor := hello.LogCursor
	s.bc.register(c, &cursor)
	defer s.bc.unregister(c)

	// Announce identity + current log size.
	_ = c.Send(Hello{Type: VerbHello, Proto: ProtoVersion, JobID: s.spec.JobID, PID: os.Getpid(), LogSize: s.bc.size()})

	for {
		_ = raw.SetReadDeadline(time.Now().Add(2 * pingEvery))
		m, err := c.Recv()
		if err != nil {
			return
		}
		switch v := m.(type) {
		case *Kill:
			s.killf()
			s.bc.kill()
			return
		case *Ping:
			_ = c.Send(Ping{Type: VerbPing})
		case *Out:
			// Parents never send output; ignore (rule 1).
			_ = v
		case *Hello:
			// Re-greeting: refresh cursor if it moved.
			if v.LogCursor > 0 {
				s.bc.setcursor(c, v.LogCursor)
			}
		}
	}
}

func (s *server) handleCommandConn(raw net.Conn, c *Conn) {
	// Never apply a short read deadline to the command connection: mid-execution
	// approval waits for human review (minutes) without polling traffic.
	_ = raw.SetReadDeadline(time.Time{})
	s.apprMu.Lock()
	s.cmdConn = c
	s.apprMu.Unlock()
	defer func() {
		s.apprMu.Lock()
		if s.cmdConn == c {
			s.cmdConn = nil
			for k := range s.pendingReqs {
				delete(s.pendingReqs, k)
			}
		}
		s.apprMu.Unlock()
	}()

	_ = c.Send(Hello{Type: VerbHello, Proto: ProtoVersion, Role: "command", JobID: s.spec.JobID, PID: os.Getpid()})

	for {
		m, err := c.Recv()
		if err != nil {
			return
		}
		switch v := m.(type) {
		case *AskApproval:
			if v.ReqID == "" {
				continue
			}
			s.apprMu.Lock()
			dc := s.daemonConn
			attachCh := s.daemonAttachCh
			detached := s.daemonDetached
			s.apprMu.Unlock()
			if dc == nil && !detached && ReadDisposition(s.spec.Root, s.spec.JobID) != DispBackground {
				if s.spec.ExpectDaemon {
					select {
					case <-s.transportReadyCh:
					case <-attachCh:
					case <-time.After(10 * time.Second):
					}
					s.apprMu.Lock()
					dc = s.daemonConn
					pubOK := s.transportPublished && s.transportPublishedOK
					origin := s.transportPublishedAt
					s.apprMu.Unlock()
					if dc == nil && pubOK {
						if rem := 2*time.Second - time.Since(origin); rem > 0 {
							select {
							case <-attachCh:
							case <-time.After(rem):
							}
							s.apprMu.Lock()
							dc = s.daemonConn
							s.apprMu.Unlock()
						}
					}
				} else {
					if rem := 150*time.Millisecond - time.Since(s.startedAt); rem > 0 {
						select {
						case <-attachCh:
						case <-time.After(rem):
						}
						s.apprMu.Lock()
						dc = s.daemonConn
						s.apprMu.Unlock()
					}
				}
			}
			s.apprMu.Lock()
			if dc != nil {
				s.pendingReqs[v.ReqID] = struct{}{}
				if err := dc.Send(*v); err != nil {
					delete(s.pendingReqs, v.ReqID)
					s.daemonConn = nil
					s.daemonDetached = true
					dc = nil
				}
			}
			s.apprMu.Unlock()
			if dc == nil {
				// Fail-closed immediately when no foreground daemon is attached
				// (e.g. backgrounded task or disconnected parent).
				_ = c.Send(ApprovalReply{
					Type:  VerbApprovalReply,
					ReqID: v.ReqID,
					Resp:  tools.MidExecApprovalResp{Decision: "deny"},
				})
			}
		case *Ping:
			_ = c.Send(Ping{Type: VerbPing})
		}
	}
}

func (s *server) handleDaemonConn(raw net.Conn, c *Conn) {
	s.apprMu.Lock()
	s.daemonConn = c
	s.daemonDetached = false
	if !s.daemonAttached {
		s.daemonAttached = true
		close(s.daemonAttachCh)
	}
	s.apprMu.Unlock()
	defer func() {
		// Fail-closed: if the foreground daemon detaches or disconnects while any
		// mid-execution request is in flight, immediately unblock the command with "deny".
		s.apprMu.Lock()
		var cmd *Conn
		var pending []string
		if s.daemonConn == c {
			s.daemonConn = nil
			s.daemonDetached = true
			cmd = s.cmdConn
			for reqID := range s.pendingReqs {
				pending = append(pending, reqID)
				delete(s.pendingReqs, reqID)
			}
		}
		s.apprMu.Unlock()
		if cmd != nil {
			for _, reqID := range pending {
				_ = cmd.Send(ApprovalReply{
					Type:  VerbApprovalReply,
					ReqID: reqID,
					Resp:  tools.MidExecApprovalResp{Decision: "deny"},
				})
			}
		}
	}()

	_ = c.Send(Hello{Type: VerbHello, Proto: ProtoVersion, Role: "daemon", JobID: s.spec.JobID, PID: os.Getpid()})

	for {
		_ = raw.SetReadDeadline(time.Now().Add(3 * pingEvery))
		m, err := c.Recv()
		if err != nil {
			return
		}
		switch v := m.(type) {
		case *ApprovalReply:
			s.apprMu.Lock()
			delete(s.pendingReqs, v.ReqID)
			cmd := s.cmdConn
			s.apprMu.Unlock()
			if cmd != nil {
				_ = cmd.Send(*v)
			}
		case *Ping:
			_ = c.Send(Ping{Type: VerbPing})
		case *Kill:
			s.killf()
			s.bc.kill()
			return
		}
	}
}

// ---- output broadcasting (non-blocking: a slow parent never blocks) ----

type bconn struct {
	c      *Conn
	// cursor is atomic: the run loop advances it while sending and a re-hello
	// on the connection goroutine can move it forward, and neither may block on
	// the other (a slow parent must never stall the broadcast).
	cursor atomic.Int64
}

type broadcast struct {
	mu      sync.Mutex
	conns   map[*bconn]struct{}
	out     *os.File
	off     int64
	killedC chan struct{}
	done    chan struct{}
	once    sync.Once
}

func newBroadcaster(out *os.File) *broadcast {
	return &broadcast{
		conns:   map[*bconn]struct{}{},
		out:     out,
		killedC: make(chan struct{}),
		done:    make(chan struct{}),
	}
}

func (b *broadcast) kill() {
	b.once.Do(func() { close(b.killedC) })
}

// stop signals the broadcaster loop to exit and waits until run() finishes so
// callers can safely close the tailed file with no concurrent ReadAt in flight.
func (b *broadcast) stop() {
	b.kill()
	<-b.done
}

func (b *broadcast) register(c *Conn, cursor *int64) {
	bc := &bconn{c: c}
	bc.cursor.Store(*cursor)
	b.mu.Lock()
	b.conns[bc] = struct{}{}
	b.mu.Unlock()
}

func (b *broadcast) unregister(c *Conn) {
	b.mu.Lock()
	for bc := range b.conns {
		if bc.c == c {
			delete(b.conns, bc)
		}
	}
	b.mu.Unlock()
}

// setcursor advances a connection's replay cursor (re-hello after a
// parent caught up from the log).
func (b *broadcast) setcursor(c *Conn, cursor int64) {
	b.mu.Lock()
	for bc := range b.conns {
		if bc.c == c && cursor > bc.cursor.Load() {
			bc.cursor.Store(cursor)
		}
	}
	b.mu.Unlock()
}

func (b *broadcast) size() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.off
}

func (b *broadcast) broadcast(send func(*Conn)) {
	b.mu.Lock()
	conns := make([]*bconn, 0, len(b.conns))
	for bc := range b.conns {
		conns = append(conns, bc)
	}
	b.mu.Unlock()
	for _, bc := range conns {
		send(bc.c)
	}
}

// run tails the out file and fans chunks out to connected parents with
// byte offsets (the dedup key). Sends are best-effort (rule: the socket
// NEVER blocks the runner) — gaps repair from the log.
func (b *broadcast) run() {
	defer close(b.done)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	buf := make([]byte, flushMaxLen)
	finalPass := func() {
		// one last pass for trailing bytes
		if n, _ := b.out.ReadAt(buf, b.off); n > 0 {
			b.mu.Lock()
			b.off += int64(n)
			b.mu.Unlock()
		}
	}
	for {
		select {
		case <-b.killedC:
			finalPass()
			return
		default:
		}
		n, err := b.out.ReadAt(buf, b.off)
		if n > 0 {
			chunk := string(EncodeChunk(buf[:n]))
			off := b.off
			b.mu.Lock()
			b.off += int64(n)
			conns := make([]*bconn, 0, len(b.conns))
			for bc := range b.conns {
				conns = append(conns, bc)
			}
			b.mu.Unlock()
			for _, bc := range conns {
				cur := bc.cursor.Load()
				if cur > off {
					continue // already has it
				}
				if cur == off {
					_ = bc.c.Send(Out{Type: VerbOut, Off: off, Chunk: chunk})
					bc.cursor.Store(off + int64(n))
				}
				// cursor < off: gap — the parent repairs from the log
				// (file is the contract); skip to keep memory bounded.
			}
			continue
		}
		if err != nil && err != io.EOF {
			return
		}
		select {
		case <-b.killedC:
			finalPass()
			return
		case <-tick.C:
		}
	}
}

// drain gives the tail a moment to observe the final bytes.
func (b *broadcast) drain() {
	time.Sleep(120 * time.Millisecond)
}

// ---- loopback listener + token ----

func listenLoopback() (net.Listener, string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, ""
	}
	return ln, newToken()
}

func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// ---- process group + pid liveness helpers live in proc_unix.go /
// proc_windows.go ----
