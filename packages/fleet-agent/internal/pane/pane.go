package pane

import (
	"bufio"
	"context"
	"fmt"
	"github.com/TITOCHAN2023/fleetForAgent/internal/hostaudit"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	ScreenInterval     = 250 * time.Millisecond
	ringLines          = 200
	headLines          = 200
	screenLines        = 80
	completedPaneLimit = 256
	lineMaxBytes       = rawOutMaxBytes // preserve the existing 64 KiB oneshot output window
	streamPartMaxBytes = 128 * 1024     // independently bound the first and last lines
	displayMaxBytes    = 128 * 1024
	byteOmission       = "[... bytes omitted ...]"
)

type streamBuf struct {
	head      []string
	tail      []string
	current   string
	headDone  bool
	dropped   int
	headBytes int
	tailBytes int
}

func newStreamBuf() *streamBuf {
	return &streamBuf{}
}

func (s *streamBuf) append(chunk string) {
	chunk = strings.ReplaceAll(chunk, "\r", "")
	if !utf8.ValidString(chunk) {
		chunk = strings.ToValidUTF8(chunk, "\uFFFD")
	}
	for {
		part, rest, newline := strings.Cut(chunk, "\n")
		s.current = appendBoundedLine(s.current, part)
		if !newline {
			return
		}
		s.pushCompleted(s.current)
		s.current = ""
		chunk = rest
	}
}

func (s *streamBuf) pushCompleted(line string) {
	if !s.headDone && s.headBytes+len(line) <= streamPartMaxBytes {
		s.head = append(s.head, line)
		s.headBytes += len(line)
		if len(s.head) >= headLines {
			s.headDone = true
		}
		return
	}
	s.headDone = true
	s.tail = append(s.tail, line)
	s.tailBytes += len(line)
	for len(s.tail) > ringLines || s.tailBytes > streamPartMaxBytes {
		s.dropped++
		s.tailBytes -= len(s.tail[0])
		s.tail[0] = ""
		s.tail = s.tail[1:]
	}
}

// All callers supply valid UTF-8. The retained line is bounded even before a
// newline arrives. Each append copies at most lineMaxBytes, not all prior output.
// Clone short slices so a retained line cannot pin a large input chunk.
func appendBoundedLine(previous, chunk string) string {
	if len(previous)+len(chunk) <= lineMaxBytes {
		if previous == "" {
			return strings.Clone(chunk)
		}
		return previous + chunk
	}
	headBudget := (lineMaxBytes - len(byteOmission)) / 2
	tailBudget := lineMaxBytes - len(byteOmission) - headBudget
	head := utf8Prefix(previous, headBudget)
	if len(previous) < headBudget {
		head = previous + utf8Prefix(chunk, headBudget-len(previous))
	}
	tail := utf8Suffix(chunk, tailBudget)
	if len(chunk) < tailBudget {
		tail = utf8Suffix(previous, tailBudget-len(chunk)) + chunk
	}
	// Keep the marker at a stable byte offset even when a multibyte rune does
	// not fit the prefix budget; later appends must not retain part of a marker.
	return head + strings.Repeat(" ", headBudget-len(head)) + byteOmission + tail
}

func utf8Prefix(text string, budget int) string {
	if len(text) <= budget {
		return text
	}
	for budget > 0 && !utf8.RuneStart(text[budget]) {
		budget--
	}
	return text[:budget]
}

func utf8Suffix(text string, budget int) string {
	if len(text) <= budget {
		return text
	}
	start := len(text) - budget
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[start:]
}

func (s *streamBuf) render() string {
	parts := append([]string{}, s.head...)
	if s.headDone {
		if s.dropped > 0 {
			parts = append(parts, "", fmt.Sprintf("[... %d lines omitted ...]", s.dropped), "")
		}
		parts = append(parts, s.tail...)
	}
	if s.current != "" {
		parts = append(parts, s.current)
	}
	return strings.Join(parts, "\n")
}

type Pane struct {
	supervisor        *Supervisor
	retained          bool // guarded by supervisor.mu, not the pane mutex
	id, corr, command string
	fingerprint       string
	mu                sync.Mutex
	ioMu              sync.Mutex
	lines             []string
	stdout            *streamBuf
	stderr            *streamBuf
	running           bool
	typed             bool
	exitCode          int
	seq               int
	stdin             io.WriteCloser
	cmd               *exec.Cmd
	killTree          func()
	handle            sessionHandle
	audit             hostaudit.Session
	screen            *vtScreen
	rawOut            string
	dirty             bool
}

// sessionHandle is the multiplexer viewer (pty / tmux / zellij).
type sessionHandle interface {
	Destroy()
}

type liveSlot struct {
	live    *liveShell
	pending *liveJob
	queue   []*liveJob
	pumping bool
}

type Supervisor struct {
	mu        sync.Mutex
	panes     map[string]*Pane
	order     []string
	completed []*Pane // completion order; running/queued panes never enter this queue
	nextDirty int     // round-robin cursor, guarded by mu
	// live is the anonymous (empty fingerprint) slot. Tests and 0.2.7 hubs.
	live  *liveShell
	slots map[string]*liveSlot
}

func NewSupervisor() *Supervisor {
	return &Supervisor{panes: map[string]*Pane{}}
}

// registerLocked gives every backend the same retention lifecycle.
func (s *Supervisor) registerLocked(p *Pane) {
	p.supervisor = s
	s.panes[p.id] = p
	if p.corr != "" {
		s.panes[p.corr] = p
	}
	s.order = append(s.order, p.id)
}

// Retire only the supervisor's references. In-flight result delivery may still
// hold p and must retain its output. Execution receipts live outside this cache.
func (p *Pane) retainCompletion() {
	s := p.supervisor
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.retained || s.panes[p.id] != p || p.StillRunning() {
		return
	}
	p.retained = true
	s.completed = append(s.completed, p)
	if len(s.completed) <= completedPaneLimit {
		return
	}
	old := s.completed[0]
	copy(s.completed, s.completed[1:])
	s.completed[len(s.completed)-1] = nil
	s.completed = s.completed[:len(s.completed)-1]
	if s.panes[old.id] != old {
		return // never remove a newer registration with the same identifier
	}
	delete(s.panes, old.id)
	if s.panes[old.corr] == old {
		delete(s.panes, old.corr)
	}
	order := s.order[:0]
	for i, id := range s.order {
		if id != old.id {
			order = append(order, id)
		} else if i < s.nextDirty {
			s.nextDirty--
		}
	}
	clear(s.order[len(order):])
	s.order = order
}

func (p *Pane) ID() string   { return p.id }
func (p *Pane) Corr() string { return p.corr }

func (p *Pane) ProcessPID() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}

func (p *Pane) Typable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running && p.stdin != nil
}

func (p *Pane) Finished() (done bool, code int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.running, p.exitCode
}

func (s *Supervisor) spawn(corr, command string) (*Pane, error) {
	return s.SpawnFor("", corr, command)
}

func (s *Supervisor) SpawnFor(fingerprint, corr, command string) (*Pane, error) {
	// Each run is its own process (shell -c / cmd /C). Completion is the
	// child exit code, not PS1 on a shared interactive login PTY.
	if runtime.GOOS != "windows" {
		return s.spawnOneshotPTY(fingerprint, corr, command)
	}
	return s.spawnOneshotFor(fingerprint, corr, command)
}

// SpawnForObserved keeps the historical path when observation is disabled.
func (s *Supervisor) SpawnForObserved(fingerprint, corr, command string, opts hostaudit.Options, sink hostaudit.Sink) (*Pane, error) {
	if runtime.GOOS != "windows" {
		return s.spawnOneshotPTYObserved(fingerprint, corr, command, func(cmd *exec.Cmd) (*exec.Cmd, hostaudit.Session, error) {
			return hostaudit.Prepare(cmd, corr, "pane-"+corr, opts, sink)
		})
	}
	p, err := s.spawnOneshotFor(fingerprint, corr, command)
	if err == nil {
		_, session, _ := hostaudit.Prepare(p.cmd, corr, p.ID(), opts, sink)
		p.audit = session
		session.Bind(p.ProcessPID())
		go func() {
			for {
				done, code := p.Finished()
				if done {
					session.RootCompleted(code)
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
	}
	return p, err
}
func (p *Pane) AuditSession() hostaudit.Session { return p.audit }

func (s *Supervisor) spawnOneshot(corr, command string) (*Pane, error) {
	return s.spawnOneshotFor("", corr, command)
}

func (s *Supervisor) slotLocked(fp string) *liveSlot {
	if s.slots == nil {
		s.slots = map[string]*liveSlot{}
	}
	sl := s.slots[fp]
	if sl == nil {
		sl = &liveSlot{}
		s.slots[fp] = sl
		if fp == "" {
			sl.live = s.live
		}
	}
	return sl
}

func (s *Supervisor) LiveFor(fp string) *liveShell {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slotLocked(fp).live
}

func (s *Supervisor) KillAllLive() {
	s.mu.Lock()
	if s.live != nil {
		s.live.kill()
	}
	for _, sl := range s.slots {
		if sl.live != nil {
			sl.live.kill()
		}
	}
	var procs []*exec.Cmd
	var killFns []func()
	var handles []sessionHandle
	for _, p := range s.panes {
		if p == nil {
			continue
		}
		p.mu.Lock()
		if p.handle != nil {
			handles = append(handles, p.handle)
			p.handle = nil
		} else if p.killTree != nil {
			killFns = append(killFns, p.killTree)
		} else if p.cmd != nil && p.cmd.Process != nil {
			procs = append(procs, p.cmd)
		}
		p.mu.Unlock()
	}
	s.mu.Unlock()
	for _, h := range handles {
		h.Destroy()
	}
	for _, fn := range killFns {
		fn()
	}
	for _, cmd := range procs {
		killLiveProcess(cmd.Process)
	}
}

func (s *Supervisor) Busy() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.panes {
		if p != nil && p.StillRunning() {
			return true
		}
	}
	if s.live != nil && s.live.alive() && !s.live.idleExpired() {
		return true
	}
	for _, sl := range s.slots {
		if sl == nil {
			continue
		}
		if sl.pending != nil {
			return true
		}
		if sl.live != nil && sl.live.alive() && !sl.live.idleExpired() {
			return true
		}
	}
	return false
}

func (s *Supervisor) spawnOneshotFor(fingerprint, corr, command string) (*Pane, error) {
	ctx := context.Background()
	cmd := newOneshotCmd(ctx, command)
	cmd.Env = runCommandEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	killFn, cleanupFn := attachOneshotTree(cmd)
	p := &Pane{
		id:          "pane-" + corr,
		corr:        corr,
		command:     command,
		fingerprint: fingerprint,
		running:     true,
		stdin:       stdin,
		cmd:         cmd,
		killTree:    killFn,
		lines:       []string{""},
		stdout:      newStreamBuf(),
		stderr:      newStreamBuf(),
	}
	s.mu.Lock()
	s.registerLocked(p)
	s.mu.Unlock()
	var drainWG sync.WaitGroup
	drainWG.Add(2)
	go func() {
		defer drainWG.Done()
		drain(p, stdout, "stdout")
	}()
	go func() {
		defer drainWG.Done()
		drain(p, stderr, "stderr")
	}()
	go func() {
		// os/exec requires all reads from StdoutPipe/StderrPipe to complete
		// before Wait() closes the pipes, otherwise trailing output can be lost.
		drainWG.Wait()
		err := cmd.Wait()
		if cleanupFn != nil {
			cleanupFn()
		}
		code := 0
		if err != nil {
			code = 1
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
		}
		p.mu.Lock()
		p.running = false
		p.exitCode = code
		p.dirty = true
		p.mu.Unlock()
		p.closeStdin(stdin)
		p.retainCompletion()
	}()
	return p, nil
}

func drain(p *Pane, r io.Reader, which string) {
	br := bufio.NewReader(r)
	buf := make([]byte, 4096)
	pending := 0
	for {
		n, err := br.Read(buf[pending:])
		n += pending
		end := n
		if err == nil {
			// A pipe read can end inside a rune. Retain at most three bytes
			// in this reader, never in the shared stdout/stderr display.
			for start := max(0, n-utf8.UTFMax+1); start < n; start++ {
				if !utf8.FullRune(buf[start:n]) {
					end = start
					break
				}
			}
		}
		if end > 0 {
			p.append(which, string(buf[:end]))
		}
		pending = copy(buf, buf[end:n])
		if err != nil {
			// Flush any incomplete suffix through the existing invalid UTF-8
			// replacement policy rather than silently losing final bytes.
			return
		}
	}
}

func (p *Pane) append(which, chunk string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.appendDisplayLocked(chunk)
	if p.stdout == nil {
		p.stdout = newStreamBuf()
	}
	if p.stderr == nil {
		p.stderr = newStreamBuf()
	}
	if which == "stderr" {
		p.stderr.append(chunk)
	} else {
		p.stdout.append(chunk)
	}
	p.dirty = true
}

func (p *Pane) appendDisplayLocked(chunk string) {
	chunk = strings.ReplaceAll(chunk, "\r", "")
	chunk = strings.ToValidUTF8(chunk, "\uFFFD")
	if len(p.lines) == 0 {
		p.lines = []string{""}
	}
	bytes := 0
	for _, line := range p.lines {
		bytes += len(line)
	}
	for {
		part, rest, newline := strings.Cut(chunk, "\n")
		last := len(p.lines) - 1
		bytes -= len(p.lines[last])
		p.lines[last] = appendBoundedLine(p.lines[last], part)
		bytes += len(p.lines[last])
		for len(p.lines) > ringLines || bytes > displayMaxBytes {
			bytes -= len(p.lines[0])
			p.lines[0] = ""
			p.lines = p.lines[1:]
		}
		if !newline {
			return
		}
		p.lines = append(p.lines, "")
		chunk = rest
	}
}

func (p *Pane) snapshot() (text string, running bool, code int, seq int) {
	text, running, code, seq, _, _ = p.SnapshotFrame()
	return
}

func (p *Pane) SnapshotFrame() (text string, running bool, code, seq, row, col int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	start := 0
	if len(p.lines) > screenLines {
		start = len(p.lines) - screenLines
	}
	text = strings.Join(p.lines[start:], "\n")
	p.dirty = false
	return text, p.running, p.exitCode, p.seq, 0, 0
}

func (s *Supervisor) PaneSnapshot(p *Pane) (text string, running bool, code, seq, row, col int) {
	if p == nil {
		return "", false, 0, 0, 0, 0
	}
	if p.screen != nil {
		text, row, col = p.screen.grid()
		p.mu.Lock()
		p.seq++
		running, code, seq = p.running, p.exitCode, p.seq
		p.dirty = false
		p.mu.Unlock()
		return
	}
	s.mu.Lock()
	sl := s.slots[p.fingerprint]
	// A shared shell belongs only to its current job, not every retained or
	// queued pane of that operator. Keep the owner check and grid read under
	// mu so a handoff cannot substitute the next job's screen for this corr.
	if sl != nil && sl.pending != nil && sl.pending.pane == p && sl.live != nil && sl.live.screen != nil {
		p.mu.Lock()
		if p.running {
			text, row, col = sl.live.screen.grid()
			p.seq++
			running, code, seq = p.running, p.exitCode, p.seq
			p.dirty = false
			p.mu.Unlock()
			s.mu.Unlock()
			return
		}
		p.mu.Unlock()
	}
	s.mu.Unlock()
	return p.SnapshotFrame()
}

func (p *Pane) ResultText() (stdout, stderr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stdout == nil {
		p.stdout = newStreamBuf()
	}
	if p.stderr == nil {
		p.stderr = newStreamBuf()
	}
	return p.stdout.render(), p.stderr.render()
}

func (p *Pane) TypeKeys(keys string) error {
	return p.TypeInput(keys, "")
}

func (p *Pane) TypeInput(keys, named string) error {
	p.mu.Lock()
	w := p.stdin
	pipeOneshot := p.cmd != nil && p.screen == nil
	alive := p.running
	if !pipeOneshot && alive {
		p.typed = true
	}
	p.mu.Unlock()
	if w == nil || !alive {
		return io.ErrClosedPipe
	}
	p.ioMu.Lock()
	defer p.ioMu.Unlock()
	p.mu.Lock()
	alive = p.running && p.stdin == w
	p.mu.Unlock()
	if !alive {
		return io.ErrClosedPipe
	}
	if pipeOneshot {
		if strings.TrimSpace(named) != "" {
			stroke, err := encodeType("", named)
			if err != nil {
				return err
			}
			if runtime.GOOS == "windows" && (stroke.sigint || stroke.sigquit) {
				p.mu.Lock()
				killFn := p.killTree
				p.mu.Unlock()
				if killFn != nil {
					killFn()
					return nil
				}
			}
			_, err = w.Write(stroke.payload)
			return err
		}
		_, err := io.WriteString(w, keys)
		return err
	}
	stroke, err := encodeType(keys, named)
	if err != nil {
		return err
	}
	if len(stroke.payload) > 0 {
		if err := writeTypedKeys(w, stroke.payload); err != nil {
			return err
		}
	}
	signalForeground(w, stroke.sigint, stroke.sigquit)
	return nil
}

func (p *Pane) closeStdin(w io.WriteCloser) {
	if p == nil || w == nil {
		return
	}
	p.ioMu.Lock()
	defer p.ioMu.Unlock()
	p.mu.Lock()
	if p.stdin == w {
		p.stdin = nil
	}
	p.mu.Unlock()
	_ = w.Close()
}

func (s *Supervisor) get(id string) *Pane {
	return s.GetFor("", id)
}

func (s *Supervisor) GetFor(fingerprint, id string) *Pane {
	s.mu.Lock()
	defer s.mu.Unlock()
	var p *Pane
	if id == "" {
		for i := len(s.order) - 1; i >= 0; i-- {
			cand := s.panes[s.order[i]]
			if cand == nil {
				continue
			}
			if fingerprint == "" || cand.fingerprint == fingerprint {
				p = cand
				break
			}
		}
	} else {
		p = s.panes[id]
		if p != nil && fingerprint != "" && p.fingerprint != fingerprint {
			return nil
		}
	}
	if p != nil && p.cmd == nil {
		live := s.slotLocked(p.fingerprint).live
		if live != nil && live.stdin != nil {
			p.mu.Lock()
			p.stdin = live.stdin
			p.mu.Unlock()
		}
	}
	return p
}

func (s *Supervisor) List() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	seen := map[string]bool{}
	for _, id := range s.order {
		p := s.panes[id]
		if p == nil || seen[p.id] {
			continue
		}
		seen[p.id] = true
		p.mu.Lock()
		out = append(out, map[string]any{
			"id": p.id, "corr": p.corr, "command": p.command, "running": p.running,
		})
		p.mu.Unlock()
	}
	return out
}

func (s *Supervisor) TakeDirty() *Pane {
	s.mu.Lock()
	defer s.mu.Unlock()
	for scanned := 0; scanned < len(s.order); scanned++ {
		s.nextDirty %= len(s.order)
		p := s.panes[s.order[s.nextDirty]]
		s.nextDirty++
		if p == nil {
			continue
		}
		p.mu.Lock()
		dirty := p.dirty
		p.mu.Unlock()
		if dirty {
			return p
		}
	}
	return nil
}
