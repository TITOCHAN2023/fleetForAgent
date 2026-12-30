package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/TITOCHAN2023/fleetForAgent/internal/trust"
)

// A device that was given a flt_2m machine token has an owner: the root key
// whose fingerprint is in the token. From then on it runs only commands signed
// under that key (docs/rfcs/user-held-keys.zh.md). The owner is kept in
// trust.json and can be changed at this machine only; the hub has no say.

const (
	machineTokenPrefix = "flt_2m."
	signedAccountFile  = "trust.json"
	signedReplayFile   = "trust-seen"
	signedScheme       = "Fleet-2"
)

// signedAccount is who this device obeys, and its own key.
type signedAccount struct {
	path       string
	pin        trust.Fingerprint
	deviceSeed []byte
	device     *trust.Identity
	enrolCert  []byte
	deviceCert []byte
	enrol      trust.Fingerprint
	deviceID   string // the name in the certificate; it cannot change
	seen       *replayLog

	mu          sync.Mutex // guards what follows
	root        *trust.Root
	revocations []byte
}

type signedAccountJSON struct {
	V           int    `json:"v"`
	Root        string `json:"root"` // the pin
	RootKey     []byte `json:"root_key"`
	DeviceSeed  []byte `json:"device_seed"`
	EnrolCert   []byte `json:"enrol_cert"`
	DeviceCert  []byte `json:"device_cert"`
	Revocations []byte `json:"revocations,omitempty"`
}

func isMachineToken(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), machineTokenPrefix)
}

// writePrivateFile replaces path in one step, so a crash leaves the old or the
// new content.
func writePrivateFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".private-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// loadSignedAccount returns nil without an error only if there is no file. Any
// other trouble must keep the device offline, not send it back to a hub it used
// to trust.
func loadSignedAccount(path string) (*signedAccount, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var saved signedAccountJSON
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, err
	}
	if saved.V != 2 {
		return nil, fmt.Errorf("unknown version %d", saved.V)
	}
	key, err := trust.ParsePublicKey(saved.RootKey)
	if err != nil {
		return nil, err
	}
	if key.Fingerprint().String() != saved.Root {
		return nil, errors.New("the root key does not match its fingerprint")
	}
	s := &signedAccount{
		path: path, pin: key.Fingerprint(), deviceSeed: saved.DeviceSeed, enrolCert: saved.EnrolCert, deviceCert: saved.DeviceCert,
		revocations: saved.Revocations, seen: newReplayLog(path),
	}
	if s.root, err = trust.NewRoot(s.pin, saved.RootKey); err != nil {
		return nil, err
	}
	if s.device, err = trust.NewIdentity(saved.DeviceSeed); err != nil {
		return nil, err
	}
	// Before the revocations: a revoked device still has to know its owner.
	enrol, err := s.root.VerifyEnrol(s.enrolCert, time.Unix(0, 0))
	if err != nil {
		return nil, err
	}
	s.enrol = enrol.Key.Fingerprint()
	self, err := s.root.VerifyDevice(s.enrolCert, s.deviceCert, time.Unix(0, 0))
	if err != nil {
		return nil, err
	}
	s.deviceID = self.DeviceID
	if len(s.revocations) > 0 {
		if err := s.root.UpdateRevocations(s.revocations); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func newReplayLog(accountPath string) *replayLog {
	return &replayLog{path: filepath.Join(filepath.Dir(accountPath), signedReplayFile)}
}

// save is called with s.mu held, or before s is shared.
func (s *signedAccount) save() error {
	data, err := json.MarshalIndent(signedAccountJSON{
		V: 2, Root: s.pin.String(), RootKey: s.root.Key.Bytes(), DeviceSeed: s.deviceSeed,
		EnrolCert: s.enrolCert, DeviceCert: s.deviceCert, Revocations: s.revocations,
	}, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(s.path, data)
}

// learnRevocations takes a newer list from anywhere: the root key signed it.
func (s *signedAccount) learnRevocations(raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(raw) == 0 || bytes.Equal(raw, s.revocations) {
		return nil
	}
	// Work on a copy: a list that cannot be saved must not count, or it would
	// be forgotten at the next start.
	next := *s.root
	if err := next.UpdateRevocations(raw); err != nil {
		return err
	}
	old, oldRaw := s.root, s.revocations
	s.root, s.revocations = &next, raw
	if err := s.save(); err != nil {
		s.root, s.revocations = old, oldRaw
		return err
	}
	return nil
}

// owner returns the root key with the revocations known now.
func (s *signedAccount) owner() *trust.Root {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.root
}

func (s *signedAccount) revocationList() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revocations
}

// checkSelf fails once this device or its machine token was revoked.
func (s *signedAccount) checkSelf(now time.Time) error {
	_, err := s.owner().VerifyDevice(s.enrolCert, s.deviceCert, now)
	return err
}

// signedOnlyLocked is true as soon as a machine token names an owner, even if
// the device has not reached the hub yet. a.mu is held.
func (a *Agent) signedOnlyLocked() bool {
	return a.signed != nil || a.signedErr != nil || isMachineToken(a.hubToken)
}

func (a *Agent) signedOnly() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.signedOnlyLocked()
}

func (a *Agent) loadSigned() {
	path := filepath.Join(filepath.Dir(a.cfgPath), signedAccountFile)
	a.signed, a.signedErr = loadSignedAccount(path)
	if a.signedErr != nil {
		a.signedErr = fmt.Errorf("%s is unusable, so this machine stays offline: %w", path, a.signedErr)
		a.log("error", a.signedErr.Error())
	}
}

// acceptTokenLocked stores a token somebody entered at this machine. A device
// with an owner never goes back to a token that lets the hub command it.
func (a *Agent) acceptTokenLocked(token string) error {
	token = strings.TrimSpace(token)
	if isMachineToken(token) {
		if _, _, err := trust.ParseMachineToken(token); err != nil {
			return err
		}
	} else if a.signedOnlyLocked() {
		return errors.New("this machine only accepts signed commands; it needs a flt_2m machine token from your own fleet-tool")
	}
	a.hubToken = token
	return nil
}

// envTokenAllowed keeps a token left behind in a service file from replacing
// the owner, also before the device has reached the hub with its machine token.
// In the Android app the environment is how the user's input arrives.
func (a *Agent) envTokenAllowed(token string) bool {
	if !a.signedOnlyLocked() {
		return true
	}
	_, pin, err := trust.ParseMachineToken(token)
	if err != nil {
		return false
	}
	if embeddedMode() || (a.signed == nil && a.signedErr == nil) {
		return true
	}
	return a.signed != nil && a.signed.pin == pin
}

// signedAuthorization logs this device in to the hub, pairing it first if the
// token is new. The result is a short-lived ticket, not a secret of the device.
func (a *Agent) signedAuthorization(ctx context.Context, wss string, client *http.Client) (string, error) {
	origin, err := httpOriginFromWSS(wss)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	s, broken, token, deviceID := a.signed, a.signedErr, a.hubToken, a.deviceID
	path := filepath.Join(filepath.Dir(a.cfgPath), signedAccountFile)
	a.mu.Unlock()

	if isMachineToken(token) {
		seed, pin, err := trust.ParseMachineToken(token)
		if err != nil {
			return "", err
		}
		enrol, err := trust.NewIdentity(seed)
		if err != nil {
			return "", err
		}
		fresh := s == nil || s.pin != pin || s.enrol != enrol.Fingerprint()
		if fresh {
			if s, err = pairDevice(ctx, client, origin, path, deviceID, enrol, pin, s); err != nil {
				return "", err
			}
		}
		a.mu.Lock()
		if a.hubToken != token {
			a.mu.Unlock()
			return "", errors.New("the machine token changed while connecting")
		}
		// Saved here and not while pairing: of two attempts at once only one
		// may leave its key, on disk and in memory.
		if fresh {
			if err := s.save(); err != nil {
				a.mu.Unlock()
				return "", err
			}
		}
		// The token is spent. Without it on disk, somebody who copies this
		// machine's files cannot add machines of their own.
		a.signed, a.signedErr, a.hubToken = s, nil, ""
		a.log("info", "owner key "+shortKey(pin)+"; only signed commands run here")
		a.save()
		a.mu.Unlock()
	} else if broken != nil {
		return "", broken
	}
	if s == nil {
		return "", errors.New("no machine token")
	}

	now := time.Now()
	if err := s.checkSelf(now); err != nil {
		return "", fmt.Errorf("HIGH_SEC: this machine needs a new machine token: %w", err)
	}
	pin := s.pin
	sig, err := trust.SignLogin(s.device, pin, origin, now)
	if err != nil {
		return "", err
	}
	var reply struct {
		Ticket      string `json:"ticket"`
		Revocations []byte `json:"revocations"`
	}
	err = trustRequest(ctx, client, http.MethodPost, origin+"/v1/trust/login", map[string]any{
		"role": "device", "root": pin.String(), "enrol_cert": s.enrolCert, "device_cert": s.deviceCert,
		"at": now.UnixMilli(), "sig": sig,
	}, &reply)
	if err != nil {
		return "", err
	}
	if err := s.learnRevocations(reply.Revocations); err != nil {
		// Old news is normal after another route delivered a newer list.
		a.mu.Lock()
		a.log("warn", "revocation list from the hub ignored: "+err.Error())
		a.mu.Unlock()
	}
	if err := s.checkSelf(now); err != nil {
		return "", fmt.Errorf("HIGH_SEC: this machine needs a new machine token: %w", err)
	}
	if reply.Ticket == "" {
		return "", errors.New("the hub gave no ticket")
	}
	return signedScheme + " " + reply.Ticket, nil
}

// pairDevice pins the owner named by a machine token. The caller saves the
// result. The hub delivers the root
// key and certificates, and cannot replace them: the token has the fingerprint.
func pairDevice(ctx context.Context, client *http.Client, origin, path, deviceID string, enrol *trust.Identity, pin trust.Fingerprint, old *signedAccount) (*signedAccount, error) {
	var reply struct {
		RootKey     []byte `json:"root_key"`
		Cert        []byte `json:"cert"`
		Revocations []byte `json:"revocations"`
	}
	query := url.Values{"root": {pin.String()}, "key": {enrol.Fingerprint().String()}}
	if err := trustRequest(ctx, client, http.MethodGet, origin+"/v1/trust/cert?"+query.Encode(), nil, &reply); err != nil {
		return nil, err
	}
	s := &signedAccount{path: path, pin: pin, enrolCert: reply.Cert, enrol: enrol.Fingerprint(), deviceID: deviceID, seen: newReplayLog(path)}
	var err error
	if s.root, err = trust.NewRoot(pin, reply.RootKey); err != nil {
		return nil, err
	}
	if old != nil && old.pin == pin {
		// Same owner: keep what is known to be revoked, the replay log, and
		// the key that operators already know.
		old.mu.Lock()
		s.root, s.revocations, s.deviceSeed = old.root, old.revocations, old.deviceSeed
		old.mu.Unlock()
		s.seen = old.seen
		if s.root.Revoked.Has(old.device.Fingerprint()) {
			s.deviceSeed = nil
		}
	}
	if len(reply.Revocations) > 0 && !bytes.Equal(reply.Revocations, s.revocations) {
		next := *s.root
		if err := next.UpdateRevocations(reply.Revocations); err == nil {
			s.root, s.revocations = &next, reply.Revocations
		} else if s.revocations == nil {
			return nil, err
		}
	}
	now := time.Now()
	cert, err := s.root.VerifyEnrol(s.enrolCert, now)
	if err != nil {
		return nil, err
	}
	if cert.Key.Fingerprint() != enrol.Fingerprint() {
		return nil, errors.New("the hub sent the certificate of another machine token")
	}
	if s.deviceSeed == nil {
		s.deviceSeed = trust.NewSeed()
	}
	if s.device, err = trust.NewIdentity(s.deviceSeed); err != nil {
		return nil, err
	}
	if s.deviceCert, err = trust.IssueDevice(enrol, s.device, deviceID, now); err != nil {
		return nil, err
	}
	return s, nil
}

// trustRequest exchanges JSON with the hub. Byte slices travel as base64.
func trustRequest(ctx context.Context, client *http.Client, method, target string, body, out any) error {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Hub request failed: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		var refusal struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &refusal) == nil && refusal.Error != "" {
			return fmt.Errorf("Hub refused this machine: %s", refusal.Error)
		}
		return fmt.Errorf("Hub request failed (HTTP %d)", res.StatusCode)
	}
	return json.Unmarshal(data, out)
}

func shortKey(fp trust.Fingerprint) string { return fp.String()[:12] }

// publicTokenLocked is what the settings page shows in place of a token.
func (a *Agent) publicTokenLocked() string {
	switch {
	case a.signed != nil:
		return machineTokenPrefix + shortKey(a.signed.pin)
	case a.signedOnlyLocked():
		return machineTokenPrefix + "…"
	}
	return hubTokenPublic(a.hubToken)
}
