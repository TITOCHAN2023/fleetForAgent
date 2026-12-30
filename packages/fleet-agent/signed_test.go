package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/pane"
	"github.com/TITOCHAN2023/fleetForAgent/internal/trust"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// evilHub is a hub that somebody took over: it sees everything the real one
// sees and can send whatever it likes.
type evilHub struct {
	t        *testing.T
	server   *httptest.Server
	root     *trust.Identity
	enrol    *trust.Identity
	operator *trust.Identity
	opCert   []byte
	enrolCrt []byte
	token    string

	mu          sync.Mutex
	revocations []byte
	rootKey     []byte
	ws          *websocket.Conn
	frames      []Envelope
	arrived     chan struct{}
	deviceCert  []byte
}

func newIdentity(t *testing.T) *trust.Identity {
	t.Helper()
	id, err := trust.NewIdentity(trust.NewSeed())
	must(t, err)
	return id
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newEvilHub(t *testing.T) *evilHub {
	h := &evilHub{t: t, root: newIdentity(t), operator: newIdentity(t), arrived: make(chan struct{}, 1024)}
	now := time.Now()
	var err error
	h.opCert, err = trust.IssueOperator(h.root, h.operator.Public(), now, now.Add(time.Hour))
	must(t, err)
	h.rootKey = h.root.Public().Bytes()
	h.newToken()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/trust/cert", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"root_key": h.rootKey, "cert": h.enrolCrt, "revocations": h.revocations})
	})
	mux.HandleFunc("POST /v1/trust/login", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			DeviceCert []byte `json:"device_cert"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.deviceCert = body.DeviceCert
		_ = json.NewEncoder(w).Encode(map[string]any{"ticket": "t", "revocations": h.revocations})
	})
	mux.HandleFunc("/v1/device", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Fleet-2 t" {
			http.Error(w, "no ticket", http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(1 << 20)
		h.mu.Lock()
		h.ws = c
		h.mu.Unlock()
		for {
			var env Envelope
			if wsjson.Read(r.Context(), c, &env) != nil {
				return
			}
			h.mu.Lock()
			h.frames = append(h.frames, env)
			h.mu.Unlock()
			h.arrived <- struct{}{}
		}
	})
	h.server = httptest.NewServer(mux)
	t.Cleanup(h.server.Close)
	return h
}

func (h *evilHub) newToken() {
	h.t.Helper()
	seed := trust.NewSeed()
	enrol, err := trust.NewIdentity(seed)
	must(h.t, err)
	cert, err := trust.IssueEnrol(h.root, enrol.Public(), time.Now(), time.Time{})
	must(h.t, err)
	token, err := trust.MachineToken(seed, h.root.Fingerprint())
	must(h.t, err)
	h.mu.Lock()
	h.enrol, h.enrolCrt, h.token = enrol, cert, token
	h.mu.Unlock()
}

func (h *evilHub) agent(home string) *Agent {
	h.t.Helper()
	h.t.Setenv("FLEET_HOME", home)
	h.t.Setenv("FLEET_PROXY", "direct")
	a := &Agent{cfgPath: filepath.Join(home, "config.json"), panes: pane.NewSupervisor()}
	a.load()
	a.enabled, a.permit = true, PermitAllow
	h.t.Cleanup(func() { a.stopForTest() })
	return a
}

func (a *Agent) stopForTest() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.enabled = false
	a.disconnectLocked("test")
}

func (h *evilHub) paired() *Agent {
	h.t.Helper()
	a := h.agent(h.t.TempDir())
	a.mu.Lock()
	must(h.t, a.acceptTokenLocked(h.token))
	a.mu.Unlock()
	must(h.t, a.connect(h.server.URL))
	h.await("hello")
	return a
}

func (h *evilHub) await(kind string) Envelope {
	h.t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		h.mu.Lock()
		for i, env := range h.frames {
			if env.Type == kind {
				h.frames = append(h.frames[:i:i], h.frames[i+1:]...)
				h.mu.Unlock()
				return env
			}
		}
		h.mu.Unlock()
		select {
		case <-h.arrived:
		case <-deadline:
			h.t.Fatalf("the device never sent %q", kind)
		}
	}
}

func (h *evilHub) send(kind, corr string, body map[string]any) {
	h.t.Helper()
	h.mu.Lock()
	c := h.ws
	h.mu.Unlock()
	must(h.t, wsjson.Write(context.Background(), c, Envelope{V: 1, Type: kind, ID: "x", Corr: corr, T: time.Now().UnixMilli(), Body: body}))
}

func (h *evilHub) target() *trust.Certificate {
	h.t.Helper()
	root, err := trust.NewRoot(h.root.Fingerprint(), h.root.Public().Bytes())
	must(h.t, err)
	h.mu.Lock()
	defer h.mu.Unlock()
	cert, err := root.VerifyDevice(h.enrolCrt, h.deviceCert, time.Now())
	must(h.t, err)
	return cert
}

func (h *evilHub) command(kind, corr string, body map[string]any) trust.Command {
	payload, err := json.Marshal(map[string]any{"corr": corr, "body": body})
	must(h.t, err)
	now := time.Now()
	return trust.Command{ID: trust.NewMessageID(), Type: kind, Payload: payload, IssuedAt: now, Expires: now.Add(2 * time.Minute)}
}

func (h *evilHub) seal(cmd trust.Command) (string, *trust.Reply) {
	h.t.Helper()
	sealed, reply, err := trust.SealCommand(h.operator, h.opCert, h.root.Fingerprint(), h.target(), cmd)
	must(h.t, err)
	return base64.StdEncoding.EncodeToString(sealed), reply
}

// answer opens the parts of one answer until an envelope of the given type.
func (h *evilHub) answer(reply *trust.Reply, kind string) Envelope {
	h.t.Helper()
	reader, err := reply.Reader(h.target().Key)
	must(h.t, err)
	var data []byte
	for {
		text, _ := h.await("sealed_part").Body["box"].(string)
		raw, err := base64.StdEncoding.DecodeString(text)
		must(h.t, err)
		part, err := reader.Open(raw)
		must(h.t, err)
		data = append(data, part.Payload[1:]...)
		if part.Payload[0] == 0 {
			continue
		}
		var env Envelope
		must(h.t, json.Unmarshal(data, &env))
		data = nil
		if env.Type == kind {
			return env
		}
		if part.Final {
			h.t.Fatalf("answer ended with %q %v, want %q", env.Type, env.Body, kind)
		}
	}
}

func (h *evilHub) refused(why string) {
	h.t.Helper()
	text, _ := h.await("sealed_error").Body["error"].(string)
	if !strings.Contains(text, why) {
		h.t.Fatalf("refused with %q, want %q", text, why)
	}
}

func TestSignedDeviceRunsOnlyWhatTheOwnerSigned(t *testing.T) {
	h := newEvilHub(t)
	a := h.paired()
	marker := filepath.Join(t.TempDir(), "ran")
	touch := map[string]any{"command": "echo x >> " + marker, "request_id": "r"}

	// Everything the old protocol could do, sent by the hub itself.
	h.send("run", "c1", touch)
	h.send("type", "c2", map[string]any{"keys": "echo x >> " + marker + "\n"})
	h.send("plugin", "c3", map[string]any{"operation": "list"})
	h.send("rtc_offer", "c4", map[string]any{})
	h.send("peer_session_open", "c5", map[string]any{})
	h.send("auth_revoked", "c6", map[string]any{})
	h.send("sealed", "c7", map[string]any{"box": "AAAA"})
	h.refused("")

	// Signed by a key the owner never approved.
	good, cert := h.operator, h.opCert
	other := newIdentity(t)
	h.operator = other
	box, _ := h.seal(h.command("run", "c8", touch))
	h.send("sealed", "m8", map[string]any{"box": box})
	h.refused("signature")
	forged, err := trust.IssueOperator(other, other.Public(), time.Now(), time.Now().Add(time.Hour))
	must(t, err)
	h.opCert = forged
	box, _ = h.seal(h.command("run", "c9", touch))
	h.send("sealed", "m9", map[string]any{"box": box})
	h.refused("signature")
	h.operator, h.opCert = good, cert

	// A signed command that the hub held back until it was too late.
	old := h.command("run", "c10", touch)
	old.IssuedAt, old.Expires = old.IssuedAt.Add(-5*time.Minute), old.Expires.Add(-5*time.Minute)
	box, _ = h.seal(old)
	h.send("sealed", "m10", map[string]any{"box": box})
	h.refused("expired")

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("an unauthorized command ran")
	}

	// The real thing runs once, however often the hub delivers it.
	box, reply := h.seal(h.command("run", "c11", touch))
	h.send("sealed", "m11", map[string]any{"box": box})
	if env := h.answer(reply, "result"); env.Body["ok"] != true {
		t.Fatalf("result = %v", env.Body)
	}
	h.send("sealed", "m12", map[string]any{"box": box})
	h.refused("already delivered")

	// Nor after a restart.
	a.stopForTest()
	b := h.agent(filepath.Dir(a.cfgPath))
	must(t, b.connect(h.server.URL))
	h.await("hello")
	h.send("sealed", "m13", map[string]any{"box": box})
	h.refused("already delivered")
	data, err := os.ReadFile(marker)
	must(t, err)
	if strings.Count(string(data), "x") != 1 {
		t.Fatalf("the command ran %d times", strings.Count(string(data), "x"))
	}

	// Nothing but presence and sealed messages ever left the device.
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, env := range h.frames {
		if !signedPlainTypes[env.Type] {
			t.Fatalf("the device sent %q in the clear", env.Type)
		}
	}
}

func TestSignedDeviceObeysTheLocalPermit(t *testing.T) {
	h := newEvilHub(t)
	a := h.paired()
	a.setPermit(PermitOff)
	box, reply := h.seal(h.command("run", "c", map[string]any{"command": "echo no", "request_id": "r"}))
	h.send("sealed", "m", map[string]any{"box": box})
	if env := h.answer(reply, "result"); env.Body["ok"] != false {
		t.Fatalf("a signature must not override the switch on the device: %v", env.Body)
	}
}

func TestSignedDeviceKeepsItsOwner(t *testing.T) {
	h := newEvilHub(t)
	a := h.paired()
	home := filepath.Dir(a.cfgPath)
	a.stopForTest()

	saved, err := os.ReadFile(a.cfgPath)
	must(t, err)
	if strings.Contains(string(saved), trust.MachineTokenPrefix) {
		t.Fatal("the machine token must not stay on disk")
	}

	// A token of the old kind, left in a service file or typed in, changes nothing.
	t.Setenv("FLEET_TOKEN", "flt_1.legacy")
	b := h.agent(home)
	if b.hubToken != "" || !b.signedOnly() {
		t.Fatalf("token %q took over", b.hubToken)
	}
	b.mu.Lock()
	err = b.acceptTokenLocked("flt_1.legacy")
	b.mu.Unlock()
	if err == nil {
		t.Fatal("an old token was accepted")
	}

	// A damaged owner file must not send the device back to trusting the hub.
	must(t, os.WriteFile(filepath.Join(home, signedAccountFile), []byte("{"), 0o600))
	c := h.agent(home)
	if err := c.connect(h.server.URL); err == nil || !c.signedOnly() {
		t.Fatalf("connected with a damaged owner file: %v", err)
	}
}

func TestSignedDeviceRejectsAnotherRootFromTheHub(t *testing.T) {
	h := newEvilHub(t)
	h.rootKey = newIdentity(t).Public().Bytes()
	a := h.agent(t.TempDir())
	a.mu.Lock()
	must(t, a.acceptTokenLocked(h.token))
	a.mu.Unlock()
	if err := a.connect(h.server.URL); err == nil {
		t.Fatal("the hub replaced the owner key")
	}
	if !a.signedOnly() {
		t.Fatal("a failed pairing must not fall back to the old protocol")
	}
}

func TestSignedDeviceLearnsRevocations(t *testing.T) {
	h := newEvilHub(t)
	a := h.paired()
	revoke := func(seq int64, keys ...trust.Fingerprint) []byte {
		list, err := trust.IssueRevocations(h.root, seq, keys)
		must(t, err)
		return list
	}

	// The operator knows a newer list than the device: it must catch up first.
	ahead := h.command("run", "c1", map[string]any{"command": "echo x", "request_id": "r"})
	ahead.RevocationSeq = 1
	box, reply := h.seal(ahead)
	h.send("sealed", "m1", map[string]any{"box": box})
	if env := h.answer(reply, "failure"); env.Body["code"] != needRevocations {
		t.Fatalf("answer = %v", env.Body)
	}
	update := h.command("revocations", "", nil)
	update.Payload = revoke(1, newIdentity(t).Fingerprint())
	box, reply = h.seal(update)
	h.send("sealed", "m2", map[string]any{"box": box})
	if env := h.answer(reply, "revocations"); env.Body["ok"] != true {
		t.Fatalf("answer = %v", env.Body)
	}

	// The list may come through the hub, and an older one changes nothing.
	h.send("revocations", "", map[string]any{"list": base64.StdEncoding.EncodeToString(revoke(3, h.operator.Fingerprint()))})
	h.send("revocations", "", map[string]any{"list": base64.StdEncoding.EncodeToString(revoke(2))})
	waitFor(t, func() bool { return a.signed.owner().RevocationSeq() == 3 })
	box, _ = h.seal(h.command("list_panes", "c3", nil))
	h.send("sealed", "m3", map[string]any{"box": box})
	h.refused("revoked")

	// It survives a restart, even if the hub keeps quiet about it.
	a.stopForTest()
	b := h.agent(filepath.Dir(a.cfgPath))
	if seq := b.signed.owner().RevocationSeq(); seq != 3 {
		t.Fatalf("revocation list %d after restart", seq)
	}

	// A revoked machine stays away until it gets a new token.
	must(t, b.signed.learnRevocations(revoke(4, h.enrol.Fingerprint())))
	if err := b.connect(h.server.URL); err == nil || !strings.Contains(err.Error(), "HIGH_SEC") {
		t.Fatalf("err = %v", err)
	}
	device := b.signed.device.Fingerprint()
	h.newToken()
	b.mu.Lock()
	must(t, b.acceptTokenLocked(h.token))
	b.conn = "offline"
	b.mu.Unlock()
	must(t, b.connect(h.server.URL))
	if b.signed.device.Fingerprint() != device {
		t.Fatal("a new token of the same owner should keep the device key")
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func TestSignedAnswerLargerThanOnePart(t *testing.T) {
	h := newEvilHub(t)
	a := h.paired()
	box, reply := h.seal(h.command("list_panes", "c", nil))
	sealed, err := base64.StdEncoding.DecodeString(box)
	must(t, err)
	_, deviceReply, err := trust.OpenCommand(a.signed.device, a.deviceID, a.signed.owner(), sealed, time.Now())
	must(t, err)
	answer, err := a.newSignedAnswer(a.signed, deviceReply, "m")
	must(t, err)
	text := strings.Repeat("0123456789", 30_000)
	must(t, answer.send(context.Background(), Envelope{V: 1, Type: "result", Body: map[string]any{"stdout": text}}))
	if got := h.answer(reply, "result").Body["stdout"]; got != text {
		t.Fatal("the answer changed on its way")
	}
}

func TestReplayLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seen")
	now := time.Now()
	id := trust.NewMessageID()
	// Two processes share the file during a restart.
	first, second := &replayLog{path: path}, &replayLog{path: path}
	must(t, first.Accept(trust.NewMessageID(), now.Add(time.Minute), now))
	must(t, second.Accept(id, now.Add(time.Minute), now))
	if err := first.Accept(id, now.Add(time.Minute), now); err != errReplay {
		t.Fatalf("err = %v", err)
	}

	// Forgetting expired records must not make them new when the clock jumps back.
	past := now.Add(-time.Hour)
	must(t, first.compact(now.Add(2*time.Minute)))
	for _, log := range []*replayLog{first, second, {path: path}} {
		if err := log.Accept(id, now.Add(time.Minute), past); err != errReplay {
			t.Fatalf("after compaction: %v", err)
		}
	}
	must(t, second.Accept(trust.NewMessageID(), now.Add(3*time.Minute), now))

	// A crash in the middle of a line loses only a command that never ran.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	must(t, err)
	_, err = file.WriteString("00ff")
	must(t, err)
	must(t, file.Close())
	must(t, (&replayLog{path: path}).Accept(trust.NewMessageID(), now.Add(3*time.Minute), now))

	must(t, os.WriteFile(path, []byte("nonsense\n"), 0o600))
	if err := (&replayLog{path: path}).Accept(trust.NewMessageID(), now.Add(3*time.Minute), now); err == nil {
		t.Fatal("a damaged log must refuse commands")
	}
}

func TestEmptyWakesBackOff(t *testing.T) {
	var w wakeCheck
	now := time.Now()
	wake := func() { w.wokenAt = now; now = now.Add(emptyWakeGrace); w.slept(now) }
	wake()
	wake()
	if w.muted(now) {
		t.Fatal("two empty wake-ups can be bad luck")
	}
	var last time.Duration
	for range 10 {
		wake()
		mute := w.mute.Sub(now)
		if mute < last || mute > maxWakeMute {
			t.Fatalf("mute %v after %v", mute, last)
		}
		last = mute
	}
	if last != maxWakeMute || !w.muted(now) {
		t.Fatalf("mute = %v", last)
	}
	w.reset()
	if w.muted(now) {
		t.Fatal("a signed command must end the pause")
	}
}

func TestSignedDeviceShutsOldChannels(t *testing.T) {
	h := newEvilHub(t)
	home := t.TempDir()
	a := h.agent(home)
	session := &rtcAgentSession{}
	a.mu.Lock()
	a.rtcSessions = map[string]*rtcAgentSession{"old": session}
	must(t, a.acceptTokenLocked(h.token))
	a.mu.Unlock()
	must(t, a.connect(h.server.URL))
	a.mu.Lock()
	left := len(a.rtcSessions)
	a.lastActivity = time.Time{}
	a.mu.Unlock()
	if left != 0 {
		t.Fatal("a direct connection from before the owner key is still open")
	}
	// A push while online proves nothing about the owner.
	a.wakeFromSleep()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.lastActivity.IsZero() {
		t.Fatal("the hub can keep the phone awake")
	}
}

func TestOldEnvironmentTokenCannotReplaceAnUnusedMachineToken(t *testing.T) {
	h := newEvilHub(t)
	home := t.TempDir()
	a := h.agent(home)
	a.mu.Lock()
	must(t, a.acceptTokenLocked(h.token))
	a.save()
	a.mu.Unlock()
	// The hub never let it pair; the service file still has the old token.
	t.Setenv("FLEET_TOKEN", "flt_1.old")
	b := h.agent(home)
	b.applyEnv(true)
	if !b.signedOnly() || b.hubToken != h.token {
		t.Fatal("the device went back to the hub token")
	}
}
