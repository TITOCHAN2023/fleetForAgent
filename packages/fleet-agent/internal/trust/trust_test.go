package trust

import (
	"bytes"
	"crypto/hpke"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// The same people and times as in packages/fleet-tool/trust.test.mjs.
var (
	now      = time.UnixMilli(1798761600000) // 2027-01-01
	root     = identity(1)
	operator = identity(2)
	enrol    = identity(3)
	device   = identity(4)
	mallory  = identity(66)

	operatorCert = must(IssueOperator(root, operator.Public(), now, now.Add(30*24*time.Hour)))
	enrolCert    = must(IssueEnrol(root, enrol.Public(), now, time.Time{}))
	deviceCert   = must(IssueDevice(enrol, device, "device-1", now))
	target       = must(pinned().VerifyDevice(enrolCert, deviceCert, now))
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func seed(n byte) []byte { return bytes.Repeat([]byte{n}, SeedSize) }

func identity(n byte) *Identity { return must(NewIdentity(seed(n))) }

func pinned() *Root { return must(NewRoot(root.Fingerprint(), root.Public().Bytes())) }

func command() Command {
	return Command{
		ID: NewMessageID(), Type: "run", Payload: []byte(`{"command":"uptime"}`),
		IssuedAt: now, Expires: now.Add(2 * time.Minute),
	}
}

func seal(by *Identity, cert []byte, cmd Command) ([]byte, *Reply) {
	sealed, reply, err := SealCommand(by, cert, root.Fingerprint(), target, cmd)
	if err != nil {
		panic(err)
	}
	return sealed, reply
}

func open(sealed []byte, at time.Time) error {
	_, _, err := OpenCommand(device, "device-1", pinned(), sealed, at)
	return err
}

func flip(b []byte, at int) []byte {
	out := bytes.Clone(b)
	if at < 0 {
		at += len(out)
	}
	out[at] ^= 1
	return out
}

func refuse(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: accepted", what)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: got %q, want %q", what, err, want)
	}
}

func TestCommandAndResult(t *testing.T) {
	sealed, mine := seal(operator, operatorCert, command())
	cmd, reply, err := OpenCommand(device, "device-1", pinned(), sealed, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Type != "run" || string(cmd.Payload) != `{"command":"uptime"}` ||
		cmd.Operator.Key.Fingerprint() != operator.Fingerprint() {
		t.Fatalf("got %+v", cmd)
	}
	w1, w2 := must(reply.Writer(device)), must(reply.Writer(device))
	first := must(w1.Seal(Result{Payload: []byte("a")}))
	last := must(w1.Seal(Result{Final: true, Payload: []byte("b")}))
	must(w2.Seal(Result{Payload: []byte("c")}))
	otherLast := must(w2.Seal(Result{Final: true, Payload: []byte("d")}))
	_, err = w1.Seal(Result{})
	refuse(t, "writing after the end", err, "has ended")

	in := must(mine.Reader(target.Key))
	_, err = in.Open(last)
	refuse(t, "a skipped part", err, "out of order")
	if res := must(in.Open(first)); res.Final || string(res.Payload) != "a" || in.Done() {
		t.Fatalf("got %+v", res)
	}
	_, err = in.Open(first)
	refuse(t, "a repeated part", err, "out of order")
	_, err = in.Open(otherLast)
	refuse(t, "a part of another answer", err, "another answer")
	if res := must(in.Open(last)); !res.Final || string(res.Payload) != "b" || !in.Done() {
		t.Fatalf("got %+v", res)
	}

	_, otherReply := seal(operator, operatorCert, command())
	_, err = must(otherReply.Reader(target.Key)).Open(first)
	refuse(t, "a result for another command", err, "authentication failed")
	_, err = must(mine.Reader(target.Key)).Open(flip(first, -1))
	refuse(t, "a changed result", err, "authentication failed")
	_, err = mine.Reader(mallory.Public())
	refuse(t, "another device's key", err, "another device")
	_, err = reply.Writer(mallory)
	refuse(t, "a result by another device", err, "another device")
}

func TestHostileHub(t *testing.T) {
	_, err := NewRoot(root.Fingerprint(), mallory.Public().Bytes())
	refuse(t, "a swapped root key", err, "pinned fingerprint")

	sealBy := func(by *Identity, cert []byte) []byte { s, _ := seal(by, cert, command()); return s }
	forged := must(IssueOperator(mallory, mallory.Public(), now, now.Add(time.Hour)))
	promoted := must(IssueOperator(enrol, enrol.Public(), now, now.Add(time.Hour)))
	refuse(t, "a forged operator", open(sealBy(mallory, forged), now), "bad signature")
	refuse(t, "a borrowed certificate", open(sealBy(mallory, operatorCert), now), "bad signature")
	refuse(t, "a machine token as operator", open(sealBy(enrol, enrolCert), now), "role enrol, not operator")
	refuse(t, "a machine token promoting itself", open(sealBy(enrol, promoted), now), "bad signature")
	refuse(t, "a device as operator", open(sealBy(device, deviceCert), now), "bad signature")

	_, err = pinned().VerifyDevice(enrolCert, must(IssueDevice(mallory, mallory, "device-1", now)), now)
	refuse(t, "a swapped device key", err, "bad signature")
	// A leaked machine token lets the hub certify a device's real signing key
	// with an encryption key of its own. That must be a different device.
	mixed := must(ParsePublicKey(append(bytes.Clone(device.pub.raw[:signKeySize]), mallory.pub.raw[signKeySize:]...)))
	if mixed.Fingerprint() == device.Fingerprint() {
		t.Fatal("the fingerprint does not cover the encryption key")
	}
	mixedCert := must(issue(enrol, Certificate{Role: RoleDevice, Key: mixed, DeviceID: "device-1", IssuedAt: now}))
	spied, _, err := SealCommand(operator, operatorCert, root.Fingerprint(), must(pinned().VerifyDevice(enrolCert, mixedCert, now)), command())
	if err != nil {
		t.Fatal(err)
	}
	refuse(t, "a command relayed to the real device", open(relay(t, spied, mixed.fp), now), "someone else")

	for _, at := range []int{-SignatureSize, -1} {
		_, err = pinned().VerifyOperator(flip(operatorCert, at), now)
		refuse(t, "half a hybrid signature", err, "bad signature")
	}

	good := sealBy(operator, operatorCert)
	for _, at := range []int{0, 1, 1100, 1200, -1} {
		if open(flip(good, at), now) == nil {
			t.Fatalf("accepted a command with byte %d changed", at)
		}
	}
	for n := range 64 {
		if open(good[:len(good)*n/64], now) == nil {
			t.Fatal("accepted a cut command")
		}
	}
	_, _, err = OpenCommand(device, "device-2", pinned(), good, now)
	refuse(t, "another device id", err, "someone else")
	refuse(t, "an old command", open(good, now.Add(2*time.Minute)), "expired")
	refuse(t, "a future command", open(good, now.Add(-ClockSkew-time.Second)), "future")
	long := command()
	long.Expires = now.Add(MaxCommandLife + time.Millisecond)
	s, _ := seal(operator, operatorCert, long)
	refuse(t, "a long-lived command", open(s, now), "lifetime")
}

// relay opens a command with mallory's encryption key and seals the signed
// contents again for the real device.
func relay(t *testing.T, sealed []byte, readAs Fingerprint) []byte {
	t.Helper()
	enc, ct := sealed[1:1+encapsulatedSize], sealed[1+encapsulatedSize:]
	plain, err := must(hpke.NewRecipient(enc, mallory.box, hpke.HKDFSHA256(), hpke.AES256GCM(), commandInfo(readAs))).Open(nil, ct)
	if err != nil {
		t.Fatal(err)
	}
	enc, to, err := hpke.NewSender(device.pub.box, hpke.HKDFSHA256(), hpke.AES256GCM(), commandInfo(device.pub.fp))
	if err != nil {
		t.Fatal(err)
	}
	return append(append([]byte{Version}, enc...), must(to.Seal(nil, plain))...)
}

func TestRevocation(t *testing.T) {
	_, err := IssueOperator(root, operator.Public(), now, time.Time{})
	refuse(t, "an endless operator", err, "needs an end")
	_, err = IssueOperator(root, operator.Public(), now, now.Add(MaxOperatorLife+time.Second))
	refuse(t, "a long-lived operator", err, "too long")
	_, err = IssueEnrol(root, enrol.Public(), now, time.UnixMilli(0))
	refuse(t, "an end that would read as none", err, "before it starts")
	for _, id := range []string{"", "a b", "caf\xc3\xa9", "\xff"} {
		_, err = IssueDevice(enrol, device, id, now)
		refuse(t, "device id "+id, err, "device id")
	}
	_, err = pinned().VerifyOperator(operatorCert, now.Add(30*24*time.Hour))
	refuse(t, "an expired operator", err, "expired")

	r := pinned()
	if err := r.UpdateRevocations(must(IssueRevocations(root, 5, []Fingerprint{operator.Fingerprint(), enrol.Fingerprint()}))); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []int64{4, 5} {
		refuse(t, "a rollback", r.UpdateRevocations(must(IssueRevocations(root, seq, nil))), "not newer")
	}
	refuse(t, "a forged list", r.UpdateRevocations(must(IssueRevocations(mallory, 6, nil))), "bad signature")
	sealed, _ := seal(operator, operatorCert, command())
	_, _, err = OpenCommand(device, "device-1", r, sealed, now)
	refuse(t, "a revoked operator", err, "operator key was revoked")
	_, err = r.VerifyDevice(enrolCert, deviceCert, now)
	refuse(t, "a revoked machine token", err, "enrol key was revoked")
}

func TestMachineToken(t *testing.T) {
	token := must(MachineToken(seed(3), root.Fingerprint()))
	got, fp, err := ParseMachineToken(" " + token + "\n")
	if err != nil || !bytes.Equal(got, seed(3)) || fp != root.Fingerprint() {
		t.Fatalf("got %v %v %v", got, fp, err)
	}
	for _, bad := range []string{"", "flt_1.a.b", token[:len(token)-1], token + ".x", strings.Replace(token, "flt_2m.", "flt_2m.A", 1)} {
		if _, _, err := ParseMachineToken(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func FuzzOpenRecord(f *testing.F) {
	f.Add(operatorCert)
	f.Add([]byte{0, 0, 0, 1})
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, _, _ = splitRecord(raw)
		r := reader{rest: raw}
		_, _, _, _ = r.text(), r.int(), r.bytes(), r.end()
	})
}

const vectorsPath = "../../../fleet-tool/trust-vectors.json"

type vector struct {
	OperatorCert []byte `json:"operatorCert"`
	EnrolCert    []byte `json:"enrolCert"`
	DeviceCert   []byte `json:"deviceCert"`
	Revocations  []byte `json:"revocations"`
	Command      []byte `json:"command"`
	Result       []byte `json:"result"`
}

// TestSharedVectors reads what each implementation wrote. To write this side
// again: UPDATE_TRUST_VECTORS=1 go test ./internal/trust -run SharedVectors
func TestSharedVectors(t *testing.T) {
	var file struct {
		Root         string `json:"root"`
		MachineToken string `json:"machineToken"`
		Go           vector `json:"go"`
		JS           vector `json:"js"`
	}
	raw, err := os.ReadFile(vectorsPath)
	if err == nil {
		err = json.Unmarshal(raw, &file)
	}
	update := os.Getenv("UPDATE_TRUST_VECTORS") != ""
	if err != nil && !update {
		t.Fatal(err)
	}
	token := must(MachineToken(seed(3), root.Fingerprint()))
	if update {
		cmd := command()
		cmd.ID = MessageID(bytes.Repeat([]byte{9}, 16))
		cmd.RevocationSeq = 7
		sealed, _ := seal(operator, operatorCert, cmd)
		_, reply, err := OpenCommand(device, "device-1", pinned(), sealed, now)
		if err != nil {
			t.Fatal(err)
		}
		file.Root, file.MachineToken = root.Fingerprint().String(), token
		file.Go = vector{operatorCert, enrolCert, deviceCert,
			must(IssueRevocations(root, 7, []Fingerprint{mallory.Fingerprint()})), sealed,
			must(must(reply.Writer(device)).Seal(Result{Final: true, Payload: []byte("done")}))}
		out := must(json.MarshalIndent(file, "", "  "))
		if err := os.WriteFile(vectorsPath, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if file.Root != root.Fingerprint().String() || file.MachineToken != token {
		t.Fatal("keys are derived differently")
	}
	for name, v := range map[string]vector{"go": file.Go, "js": file.JS} {
		if update && v.Command == nil {
			continue
		}
		r := pinned()
		if err := r.UpdateRevocations(v.Revocations); err != nil {
			t.Fatal(name, err)
		}
		if c, err := r.VerifyDevice(v.EnrolCert, v.DeviceCert, now); err != nil || c.DeviceID != "device-1" {
			t.Fatal(name, c, err)
		}
		if _, err := r.VerifyOperator(v.OperatorCert, now); err != nil {
			t.Fatal(name, err)
		}
		cmd, reply, err := OpenCommand(device, "device-1", r, v.Command, now)
		if err != nil {
			t.Fatal(name, err)
		}
		if cmd.RevocationSeq != 7 || string(cmd.Payload) != `{"command":"uptime"}` {
			t.Fatalf("%s: got %+v", name, cmd)
		}
		res, err := must(reply.Reader(device.Public())).Open(v.Result)
		if err != nil || !res.Final || string(res.Payload) != "done" {
			t.Fatal(name, res, err)
		}
	}
}
