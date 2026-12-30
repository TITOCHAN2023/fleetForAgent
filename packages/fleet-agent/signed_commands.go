package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/trust"
	"github.com/coder/websocket"
)

const (
	// One part of an answer. The hub holds parts in memory until the operator
	// collects them.
	signedPartSize = 96 << 10
	// signedSlots bounds how much work a hub can cause with junk.
	signedSlots = 8
	// signedResultWait is the longest one question for a result stays open.
	signedResultWait = 30 * time.Second

	needRevocations = "NEED_REVOCATIONS"
)

// signedTypes are the requests an operator can make. Direct connections, file
// transfer, and port forwarding still rest on the hub's signature, so a device
// with an owner does not offer them.
var signedTypes = map[string]bool{
	"run": true, "get_result": true, "type": true, "read_screen": true, "list_panes": true,
	"desktop_screenshot": true, "desktop_action": true, "desktop_batch": true,
	"plugin": true, "plugin_result": true,
}

// signedPlainTypes is everything a device with an owner says in the clear:
// presence, and the envelopes of sealed messages.
var signedPlainTypes = map[string]bool{
	"hello": true, "ping": true, "pong": true, "sleep": true,
	"sealed_part": true, "sealed_error": true,
}

var errUnsealed = errors.New("this machine sends results sealed only")

// hubSink sends envelopes over c. For a device with an owner it is the last
// check that no result leaves in the clear.
func (a *Agent) hubSink(c *websocket.Conn) EnvelopeSink {
	send := wsEnvelopeSink(c)
	return func(ctx context.Context, env Envelope) error {
		if !signedPlainTypes[env.Type] && a.signedOnly() {
			return errUnsealed
		}
		return send(ctx, env)
	}
}

// caps lists what an operator may ask this device for.
func (a *Agent) caps() []string {
	all := agentCaps()
	if !a.signedOnly() {
		return all
	}
	out := all[:0]
	for _, c := range all {
		if c != "rtc_v1" && c != "plugin_peer_session_v1" {
			out = append(out, c)
		}
	}
	return append(out, "signed_v2")
}

// handleSignedTransport is all that a hub can make a device with an owner do.
// Anything not listed is dropped, including every command of the old protocol.
func (a *Agent) handleSignedTransport(ctx context.Context, c *websocket.Conn, env Envelope) {
	switch env.Type {
	case "hello_ok", "pong":
		a.noteHubUpdate(env.Body)
	case "ask_heartbeat":
		go a.sendPresence(ctx, c)
	case "ping":
		go func() {
			_ = a.hubSink(c)(ctx, Envelope{V: 1, Type: "pong", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: env.ID, T: time.Now().UnixMilli(), Body: map[string]any{}})
		}()
	case "sealed", "revocations":
		slots := a.signedSlots()
		select {
		case slots <- struct{}{}:
			go func() {
				release := sync.OnceFunc(func() { <-slots })
				defer release()
				if env.Type == "revocations" {
					a.revocationsFromHub(env, c)
					return
				}
				a.handleSealed(ctx, env, release)
			}()
		default:
			go a.refuseSealed(ctx, env.Corr, errors.New("the machine is busy; try again"))
		}
	}
}

// revocationsFromHub needs no trust in the hub: the root key signed the list.
func (a *Agent) revocationsFromHub(env Envelope, c *websocket.Conn) {
	text, _ := env.Body["list"].(string)
	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(raw) == 0 {
		return
	}
	a.mu.Lock()
	s := a.signed
	a.mu.Unlock()
	if s == nil {
		return
	}
	if err := s.learnRevocations(raw); err != nil {
		a.mu.Lock()
		a.log("warn", "revocation list from the hub ignored: "+err.Error())
		a.mu.Unlock()
		return
	}
	if err := s.checkSelf(time.Now()); err != nil {
		_ = c.Close(websocket.StatusPolicyViolation, "revoked")
	}
}

func (a *Agent) signedSlots() chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.signedBusy == nil {
		a.signedBusy = make(chan struct{}, signedSlots)
	}
	return a.signedBusy
}

// refuseSealed answers a message that proved nothing about its sender, so the
// reason is a hint in the clear and never a result.
func (a *Agent) refuseSealed(ctx context.Context, corr string, reason error) {
	_ = a.sendToHub(ctx, Envelope{V: 1, Type: "sealed_error", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: map[string]any{"error": reason.Error()}})
}

// sendToHub uses whichever connection is up now. Sealed answers may switch
// connections, because only the operator who asked can open them.
func (a *Agent) sendToHub(ctx context.Context, env Envelope) error {
	sink := a.relayEnvelopeSink()
	if sink == nil {
		return errors.New("not connected to the hub")
	}
	// The request may have come over a connection that has closed since.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wsWriteTimeout)
	defer cancel()
	return sink(sendCtx, env)
}

// handleSealed runs one command if, and only if, the owner's operator signed it
// for this device, it is current, and it never arrived before. The local permit
// and policy still apply afterwards. opened is called once checking is over.
func (a *Agent) handleSealed(ctx context.Context, env Envelope, opened func()) {
	a.mu.Lock()
	s, deviceID, restarting := a.signed, a.deviceID, a.restarting
	a.mu.Unlock()
	if s == nil || restarting {
		a.refuseSealed(ctx, env.Corr, errors.New("the machine is restarting"))
		return
	}
	text, _ := env.Body["box"].(string)
	sealed, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		a.refuseSealed(ctx, env.Corr, errors.New("malformed message"))
		return
	}
	now := time.Now()
	owner := s.owner()
	cmd, reply, err := trust.OpenCommand(s.device, deviceID, owner, sealed, now)
	if err == nil {
		err = s.checkSelf(now)
	}
	if err == nil {
		err = s.seen.Accept(cmd.ID, cmd.Expires, now)
	}
	if err != nil {
		a.mu.Lock()
		a.log("warn", "refused a message from the hub: "+err.Error())
		a.mu.Unlock()
		a.refuseSealed(ctx, env.Corr, err)
		return
	}
	a.noteSignedCommand()
	answer, err := a.newSignedAnswer(s, reply, env.Corr)
	if err != nil {
		a.refuseSealed(ctx, env.Corr, err)
		return
	}

	if cmd.Type == "revocations" {
		result := map[string]any{"ok": true}
		if err := s.learnRevocations(cmd.Payload); err != nil {
			// An owner who lost newer lists gets this one back.
			result = map[string]any{"ok": false, "error": err.Error(), "list": s.revocationList()}
		}
		_ = answer.send(ctx, Envelope{V: 1, Type: "revocations", T: now.UnixMilli(), Body: result})
		return
	}
	// The operator may know about a revocation this device has not heard of.
	if cmd.RevocationSeq > owner.RevocationSeq() {
		_ = answer.send(ctx, signedFailure(needRevocations, "this machine needs the newest revocation list first"))
		return
	}
	var request struct {
		Corr string         `json:"corr"`
		Body map[string]any `json:"body"`
	}
	if !signedTypes[cmd.Type] || json.Unmarshal(cmd.Payload, &request) != nil || request.Corr == "" || len(request.Corr) > 256 {
		_ = answer.send(ctx, signedFailure("BAD_REQUEST", "this machine does not know the request; update the Agent"))
		return
	}
	if request.Body == nil {
		request.Body = map[string]any{}
	}
	operator := "operator:" + shortKey(cmd.Operator.Key.Fingerprint())
	// Terminals and receipts belong to the operator key, not to a name that
	// another operator could also choose.
	request.Body["fingerprint"] = operator + "/" + envelopeFingerprint(request.Body)
	ctx = context.WithValue(ctx, pluginPrincipalKey{}, operator)
	inner := Envelope{V: 1, Type: cmd.Type, ID: env.ID, Corr: request.Corr, T: cmd.IssuedAt.UnixMilli(), Body: request.Body}
	answer.screen = cmd.Type == "read_screen"
	answer.single = cmd.Type != "run" && cmd.Type != "plugin"
	opened()

	switch cmd.Type {
	case "get_result":
		a.awaitResult(ctx, inner)
	case "plugin_result":
		_ = answer.send(ctx, a.pluginResultNow(ctx, request.Corr, inner.Body))
		return
	}
	a.dispatchEnvelope(ctx, answer.send, inner)
}

func signedFailure(code, message string) Envelope {
	return Envelope{V: 1, Type: "failure", T: time.Now().UnixMilli(), Body: map[string]any{"ok": false, "code": code, "error": message}}
}

// awaitResult lets one signed question wait for a command to finish, instead of
// many questions of 11 KB each.
func (a *Agent) awaitResult(ctx context.Context, env Envelope) {
	wait, _ := env.Body["wait_ms"].(float64)
	limit := min(time.Duration(wait)*time.Millisecond, signedResultWait)
	fp := envelopeFingerprint(env.Body)
	for deadline := time.Now().Add(limit); time.Now().Before(deadline) && ctx.Err() == nil; time.Sleep(100 * time.Millisecond) {
		a.mu.Lock()
		sup := a.panes
		asking := a.pending != nil && a.pending.Corr == env.Corr
		a.mu.Unlock()
		if asking {
			continue
		}
		if sup == nil {
			return
		}
		p := sup.GetFor(fp, env.Corr)
		if p == nil {
			return
		}
		if done, _ := p.Finished(); done {
			return
		}
	}
}

// pluginResultNow reports a plugin task without starting anything.
func (a *Agent) pluginResultNow(ctx context.Context, corr string, body map[string]any) Envelope {
	wait, _ := body["wait_ms"].(float64)
	limit := time.After(min(time.Duration(wait)*time.Millisecond, signedResultWait))
	a.taskMu.Lock()
	receipt := a.pluginInvocations[corr]
	a.taskMu.Unlock()
	if receipt != nil {
		select {
		case <-receipt.Done:
			if receipt.Evicted {
				break
			}
			return receipt.Envelope
		case <-limit:
			return pluginAcceptedEnv(corr, "running")
		case <-ctx.Done():
			return pluginAcceptedEnv(corr, "running")
		}
	}
	a.mu.Lock()
	asking := a.pending != nil && a.pending.Corr == corr
	a.mu.Unlock()
	if asking {
		return pluginAcceptedEnv(corr, "waiting_approval")
	}
	if a.invocationReceipts != nil {
		claim, err := a.invocationReceipts.Lookup(corr)
		var env Envelope
		if err == nil && len(claim.Reply) > 0 && json.Unmarshal(claim.Reply, &env) == nil {
			return env
		}
		if err != nil && !os.IsNotExist(err) {
			return pluginResultEnv(corr, nil, err)
		}
	}
	return pluginResultEnv(corr, nil, errors.New("this machine knows no such task, or its result is gone"))
}

// signedAnswer seals the replies to one command. Each envelope is cut into
// parts; the first byte of a part says whether the envelope ends there.
type signedAnswer struct {
	agent  *Agent
	reply  *trust.Reply
	device *trust.Identity
	corr   string
	screen bool // the operator asked for a screen
	single bool // one envelope is the whole answer

	mu   sync.Mutex
	out  *trust.AnswerWriter
	done bool
}

func (a *Agent) newSignedAnswer(s *signedAccount, reply *trust.Reply, corr string) (*signedAnswer, error) {
	out, err := reply.Writer(s.device)
	if err != nil {
		return nil, err
	}
	return &signedAnswer{agent: a, reply: reply, device: s.device, corr: corr, out: out}, nil
}

func (w *signedAnswer) send(ctx context.Context, env Envelope) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// While a command runs, its screen is pushed again and again. Operators ask
	// for a screen when they want one.
	if w.done || (env.Type == "screen" && !w.screen) {
		return nil
	}
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	// "Accepted" says that the request is still going on.
	final := w.single || (env.Type != "accepted" && env.Type != "plugin_accepted")
	for {
		n := min(len(data), signedPartSize)
		last := n == len(data)
		part := make([]byte, 1, 1+n)
		if last {
			part[0] = 1
		}
		sealed, err := w.out.Seal(trust.Result{Final: final && last, Payload: append(part, data[:n]...)})
		if err == nil {
			err = w.agent.sendToHub(ctx, Envelope{V: 1, Type: "sealed_part", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: w.corr, T: time.Now().UnixMilli(), Body: map[string]any{"box": base64.StdEncoding.EncodeToString(sealed)}})
		}
		if err != nil {
			// A gap ends this answer. A later try starts a new one.
			if fresh, freshErr := w.reply.Writer(w.device); freshErr == nil {
				w.out = fresh
			}
			return err
		}
		if data = data[n:]; last {
			break
		}
	}
	w.done = final
	return nil
}
