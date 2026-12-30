package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	pendingKindPlugin = "plugin"
	pluginMaxDownload = 100 << 20
	pluginMaxOutput   = 2 << 20
	pluginStreamLine  = 64 << 10
)

var (
	invokePluginTask                 = invokePlugin
	resolveInstalledPluginTaskAction = installedPluginForTaskAction
	errPluginIdentityChanged         = errors.New("plugin reply discarded: Hub identity changed or revoked")
)

const pluginOperationLockStripes = 64

var pluginOperationLocks [pluginOperationLockStripes]sync.RWMutex

func pluginOperationLock(id string) *sync.RWMutex {
	sum := sha256.Sum256([]byte(id))
	return &pluginOperationLocks[int(sum[0])%len(pluginOperationLocks)]
}

func withPluginReadLock(id string, fn func() (any, error)) (any, error) {
	lock := pluginOperationLock(id)
	lock.RLock()
	defer lock.RUnlock()
	return fn()
}

func withPluginWriteLock(id string, fn func() (any, error)) (any, error) {
	lock := pluginOperationLock(id)
	lock.Lock()
	defer lock.Unlock()
	return fn()
}

type pluginArtifact struct {
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	URL        string `json:"url"`
	MirrorURL  string `json:"mirror_url,omitempty"`
	SHA256     string `json:"sha256"`
	Entrypoint string `json:"entrypoint"`
}

const (
	pluginRuntimeTask = "task"
	pluginRuntimePeer = "peer"
	pluginPeerABI     = "fleet.plugin.peer.v1"
)

type pluginActionSpec struct {
	Runtime string `json:"runtime"`
	Role    string `json:"role,omitempty"`
}

type pluginPeerProtocol struct {
	ID        string            `json:"id"`
	ABI       string            `json:"abi"`
	Transport string            `json:"transport"`
	Approval  string            `json:"approval"`
	Roles     map[string]string `json:"roles"`
}

type pluginManifest struct {
	SchemaVersion   int                         `json:"schema_version"`
	ID              string                      `json:"id"`
	Name            string                      `json:"name"`
	Version         string                      `json:"version"`
	Publisher       string                      `json:"publisher"`
	License         string                      `json:"license"`
	Repository      string                      `json:"repository"`
	Actions         []string                    `json:"actions"`
	ApprovalActions []string                    `json:"approval_actions,omitempty"`
	Runtime         string                      `json:"runtime,omitempty"`
	ActionSpecs     map[string]pluginActionSpec `json:"action_specs,omitempty"`
	UI              *pluginUI                   `json:"ui,omitempty"`
	PeerProtocols   []pluginPeerProtocol        `json:"peer_protocols,omitempty"`
	Artifacts       []pluginArtifact            `json:"artifacts"`
}

type pluginRequest struct {
	UIRead    bool            `json:"-"`
	Principal string          `json:"-"`
	Local     bool            `json:"-"`
	Operation string          `json:"operation"`
	PluginID  string          `json:"plugin_id,omitempty"`
	Manifest  *pluginManifest `json:"manifest,omitempty"`
	Action    string          `json:"action,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	TimeoutS  int             `json:"timeout_seconds,omitempty"`
}

type installedPlugin struct {
	InstallSource   string                      `json:"install_source,omitempty"`
	ID              string                      `json:"id"`
	Name            string                      `json:"name"`
	Version         string                      `json:"version"`
	Publisher       string                      `json:"publisher"`
	License         string                      `json:"license"`
	Repository      string                      `json:"repository"`
	ArtifactURL     string                      `json:"artifact_url,omitempty"`
	SHA256          string                      `json:"sha256"`
	Entrypoint      string                      `json:"entrypoint"`
	Actions         []string                    `json:"actions,omitempty"`
	ApprovalActions []string                    `json:"approval_actions,omitempty"`
	Runtime         string                      `json:"runtime,omitempty"`
	ActionSpecs     map[string]pluginActionSpec `json:"action_specs,omitempty"`
	UI              *pluginUI                   `json:"ui,omitempty"`
	PeerProtocols   []pluginPeerProtocol        `json:"peer_protocols,omitempty"`
	InstalledAt     int64                       `json:"installed_at"`
}

type capBuffer struct {
	b   bytes.Buffer
	max int
}

func (b *capBuffer) Write(p []byte) (int, error) {
	want := len(p)
	if b.b.Len() < b.max {
		left := b.max - b.b.Len()
		if len(p) > left {
			p = p[:left]
		}
		_, _ = b.b.Write(p)
	}
	return want, nil
}

func (b *capBuffer) String() string { return b.b.String() }

func decodePluginRequest(body map[string]any) (pluginRequest, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return pluginRequest{}, err
	}
	var req pluginRequest
	if err := json.Unmarshal(b, &req); err != nil {
		return req, err
	}
	req.Operation = strings.TrimSpace(req.Operation)
	req.PluginID = strings.TrimSpace(req.PluginID)
	req.Action = strings.TrimSpace(req.Action)
	return req, nil
}

func pluginConsentText(req pluginRequest) string {
	switch req.Operation {
	case "install":
		if req.Manifest != nil {
			return fmt.Sprintf("install plugin %s %s", req.Manifest.Name, req.Manifest.Version)
		}
		return "install plugin " + req.PluginID
	case "uninstall":
		return "uninstall plugin " + req.PluginID
	case "invoke":
		if text, ok := legacyPluginConsent(req); ok {
			return text
		}
		return fmt.Sprintf("plugin %s: %s", req.PluginID, req.Action)
	default:
		return "plugin " + req.Operation
	}
}

func pluginAcceptedEnv(corr, status string) Envelope {
	return Envelope{V: 1, Type: "plugin_accepted", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: map[string]any{"status": status}}
}

func pluginResultEnv(corr string, result any, err error) Envelope {
	body := map[string]any{"ok": err == nil, "status": "done"}
	if result != nil {
		body["result"] = result
	}
	if err != nil {
		body["error"] = err.Error()
	}
	return Envelope{V: 1, Type: "plugin_result", ID: fmt.Sprintf("%d", time.Now().UnixNano()), Corr: corr, T: time.Now().UnixMilli(), Body: body}
}

func (a *Agent) handlePlugin(ctx context.Context, sink EnvelopeSink, env Envelope) {
	sink = a.pluginReplySink(sink)
	req, err := decodePluginRequest(env.Body)
	req.Local, _ = ctx.Value(localPluginCallKey{}).(bool)
	req.Principal, _ = ctx.Value(pluginPrincipalKey{}).(string)
	if req.Local {
		req.Principal = "local"
	} else if req.Principal == "" {
		a.mu.Lock()
		req.Principal = a.authKid
		a.mu.Unlock()
	}
	if err != nil {
		_ = sink(ctx, pluginResultEnv(env.Corr, nil, fmt.Errorf("invalid plugin request: %w", err)))
		return
	}
	if req.Operation == "list" {
		_ = sink(ctx, pluginAcceptedEnv(env.Corr, "running"))
		a.goWork(func() { a.executePlugin(context.Background(), sink, env.Corr, req) })
		return
	}
	if req.Operation == "invoke" {
		// Refuse disabled devices before hashing a potentially large plugin.
		// The second verdict below closes the race with a permit change while
		// validation is running.
		a.mu.Lock()
		v, msg := a.inputVerdict()
		a.mu.Unlock()
		if v == permitRefuse {
			_ = sink(ctx, pluginResultEnv(env.Corr, nil, errors.New(msg)))
			return
		}
		_, err = withPluginReadLock(req.PluginID, func() (any, error) {
			_, _, validateErr := resolveInstalledPluginTaskAction(req.PluginID, req.Action)
			return nil, validateErr
		})
		if err != nil {
			_ = sink(ctx, pluginResultEnv(env.Corr, nil, err))
			return
		}
	}
	a.mu.Lock()
	v, msg := a.inputVerdict()
	if v == permitRefuse {
		a.mu.Unlock()
		_ = sink(ctx, pluginResultEnv(env.Corr, nil, errors.New(msg)))
		return
	}
	if v == permitAsk {
		label := pluginConsentText(req)
		a.pending = &Pending{Kind: pendingKindPlugin, Corr: env.Corr, Command: label, Requested: time.Now().UnixMilli(), Plugin: &req, Sink: sink}
		a.log("warn", "waiting consent: "+label)
		a.mu.Unlock()
		_ = sink(ctx, pluginAcceptedEnv(env.Corr, "waiting_approval"))
		notifyConsent(label)
		a.pushUI()
		return
	}
	a.mu.Unlock()
	_ = sink(ctx, pluginAcceptedEnv(env.Corr, "running"))
	a.goWork(func() { a.executePlugin(context.Background(), sink, env.Corr, req) })
}

func (a *Agent) executePlugin(ctx context.Context, sink EnvelopeSink, corr string, req pluginRequest) {
	if req.Local {
		req.Principal = "local"
	}
	receipt, leader, claimErr := a.claimPluginInvocation(corr, req)
	if claimErr != nil {
		_ = sink(ctx, pluginResultEnv(corr, nil, claimErr))
		return
	}
	if !leader {
		select {
		case <-receipt.Done:
			_ = sink(ctx, receipt.Envelope)
		case <-ctx.Done():
		}
		return
	}
	a.mu.Lock()
	disabled := a.restarting || req.Operation != "list" && !req.UIRead && (!a.enabled || a.permit == PermitOff || a.authRevoked || a.storageLocked.Load())
	if disabled {
		a.mu.Unlock()
		failed := pluginResultEnv(corr, nil, errors.New("device disabled before plugin start"))
		failed = a.completePluginInvocation(corr, failed)
		_ = sink(ctx, failed)
		return
	}
	ctx, finish, startErr := a.beginPluginTask(ctx, corr)
	a.mu.Unlock()
	if startErr != nil {
		failed := pluginResultEnv(corr, nil, startErr)
		failed = a.completePluginInvocation(corr, failed)
		_ = sink(ctx, failed)
		return
	}
	defer finish()
	origin := "remote"
	if req.Local {
		origin = "local"
	}
	a.mu.Lock()
	deviceID := a.deviceID
	a.mu.Unlock()
	ctx = context.WithValue(ctx, pluginInvocationKey{}, pluginInvocation{V: 1, Corr: corr, Origin: origin, DeviceID: deviceID, Actor: req.Principal, agent: a})
	a.recordPluginStarted(ctx, req.PluginID, corr, req.Action)
	var result any
	var err error
	switch req.Operation {
	case "list":
		result, err = listInstalledPlugins()
	case "install":
		if req.Manifest == nil {
			err = errors.New("manifest required")
		} else {
			a.mu.Lock()
			hubInput, hubToken := a.hubInput, a.hubToken
			a.mu.Unlock()
			result, err = withPluginWriteLock(req.Manifest.ID, func() (any, error) {
				return installPluginFromHub(ctx, *req.Manifest, hubInput, hubToken)
			})
		}
	case "uninstall":
		result, err = withPluginWriteLock(req.PluginID, func() (any, error) {
			return uninstallPlugin(req.PluginID)
		})
	case "invoke":
		result, err = withPluginReadLock(req.PluginID, func() (any, error) {
			return invokePluginTask(ctx, req)
		})
	default:
		err = fmt.Errorf("unknown plugin operation %q", req.Operation)
	}
	completed := pluginResultEnv(corr, result, err)
	completed.Body["plugin_id"] = req.PluginID
	completed = a.completePluginInvocation(corr, completed)
	deliveryErr := deliverPluginResult(ctx, sink, completed)
	a.mu.Lock()
	if deliveryErr != nil {
		a.log("error", "plugin result delivery: "+deliveryErr.Error())
	}
	if err != nil {
		a.log("error", "plugin "+req.Operation+": "+err.Error())
	} else {
		a.log("info", "plugin "+req.Operation+" completed")
	}
	a.mu.Unlock()
	if req.Operation == "install" || req.Operation == "uninstall" {
		if relay := a.relayEnvelopeSink(); relay != nil {
			_ = relay(context.Background(), Envelope{
				V: 1, Type: "ping", ID: fmt.Sprintf("%d", time.Now().UnixNano()), T: time.Now().UnixMilli(),
				Body: map[string]any{"agent_ver": agentVersion, "caps": a.caps()},
			})
		}
	}
	a.pushUI()
}

// A task outlives its request socket, but never its authorization identity.
// Snapshot the fallback socket under the same lock as the identity check so a
// token/origin change cannot redirect an old result into another Hub account.
func (a *Agent) pluginReplySink(original EnvelopeSink) EnvelopeSink {
	a.mu.Lock()
	token, origin, socket := a.hubToken, a.hubInput, a.ws
	signed := a.signedOnlyLocked()
	a.mu.Unlock()
	if signed {
		// Sealed for one operator, it can travel over any connection.
		return original
	}
	return func(ctx context.Context, env Envelope) error {
		a.mu.Lock()
		if a.authRevoked || a.hubToken != token || a.hubInput != origin {
			a.mu.Unlock()
			return errPluginIdentityChanged
		}
		relay := a.relaySink
		if relay == nil && a.ws != nil {
			relay = a.hubSink(a.ws)
		}
		reconnected := a.ws != socket
		a.mu.Unlock()
		// A replaced socket can still accept a local write without delivering
		// anything. Its generation, not Write's return value, is authoritative.
		if reconnected {
			if relay == nil {
				return errors.New("plugin reply waiting for Hub reconnect")
			}
			return relay(ctx, env)
		}
		err := original(ctx, env)
		if err == nil || relay == nil {
			return err
		}
		return relay(ctx, env)
	}
}

// Retry only a completion envelope, never plugin execution. Retention is
// volatile and bounded: a two-minute outage is recoverable; process death is not.
func deliverPluginResult(ctx context.Context, sink EnvelopeSink, env Envelope) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		err := sink(ctx, env)
		if err == nil || errors.Is(err, errPluginIdentityChanged) {
			return err
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func pluginsDir() string { return filepath.Join(fleetHome(), "plugins") }

func cleanPluginID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 80 || !(id[0] >= 'a' && id[0] <= 'z' || id[0] >= '0' && id[0] <= '9') {
		return "", errors.New("invalid plugin id")
	}
	for _, r := range id {
		if !(r == '.' || r == '-' || r == '_' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return "", errors.New("invalid plugin id")
		}
	}
	return id, nil
}

func cleanPluginAction(action string) (string, error) {
	action = strings.TrimSpace(action)
	if action == "" || action == "__proto__" || len(action) > 80 {
		return "", errors.New("invalid plugin action")
	}
	for _, r := range action {
		if !(r == '.' || r == '-' || r == '_' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return "", errors.New("invalid plugin action")
		}
	}
	return action, nil
}

func cleanPluginVersion(version string) (string, error) {
	version = strings.TrimSpace(version)
	if version == "" || len(version) > 80 {
		return "", errors.New("invalid plugin version")
	}
	for _, r := range version {
		if !(r == '.' || r == '-' || r == '_' || r == '+' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return "", errors.New("invalid plugin version")
		}
	}
	return version, nil
}

func cleanPluginEntrypoint(entrypoint string) (string, error) {
	if entrypoint == "" || entrypoint == "." || entrypoint == ".." || strings.ContainsAny(entrypoint, `/\\`) {
		return "", errors.New("invalid plugin entrypoint")
	}
	return entrypoint, nil
}

func officialRepositoryPath(raw string) (string, error) {
	repo, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || repo.Scheme != "https" || repo.Host != "github.com" || repo.User != nil || repo.RawQuery != "" || repo.Fragment != "" {
		return "", errors.New("untrusted plugin repository")
	}
	path := strings.TrimSuffix(repo.Path, "/")
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) != 2 || parts[0] != "TITOCHAN2023" {
		return "", errors.New("untrusted plugin repository")
	}
	if _, err := cleanPluginID(strings.ToLower(parts[1])); err != nil {
		return "", errors.New("untrusted plugin repository")
	}
	return path, nil
}

func validateArtifactURL(raw, repository, version string) error {
	repoPath, err := officialRepositoryPath(repository)
	if err != nil {
		return err
	}
	version, err = cleanPluginVersion(version)
	if err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("untrusted plugin artifact URL")
	}
	prefix := repoPath + "/releases/download/v" + version + "/"
	name := strings.TrimPrefix(u.Path, prefix)
	if name == u.Path || name == "" || strings.Contains(name, "/") {
		return errors.New("plugin artifact does not match repository and version")
	}
	return nil
}

func validatePluginMirrorURL(raw, pluginID, version, osName, arch, hubInput string) error {
	pluginID, err := cleanPluginID(pluginID)
	if err != nil {
		return err
	}
	version, err = cleanPluginVersion(version)
	if err != nil {
		return err
	}
	expectedOrigin := hubOrigin(hubInput)
	if expectedOrigin == "" {
		return errors.New("plugin mirror requires the configured hub origin")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" ||
		hubOrigin(u.Scheme+"://"+u.Host) != expectedOrigin {
		return errors.New("plugin mirror must use the configured hub origin")
	}
	expectedPath := "/v1/plugin-artifact/" + pluginID + "/" + version + "/" + osName + "/" + arch
	if u.Path != expectedPath {
		return errors.New("invalid plugin mirror path")
	}
	return nil
}

func cleanStringSet(values []string, required bool) ([]string, error) {
	if required && len(values) == 0 {
		return nil, errors.New("plugin actions required")
	}
	if len(values) > 64 {
		return nil, errors.New("too many plugin actions")
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value, err := cleanPluginAction(value)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[value]; ok {
			return nil, fmt.Errorf("duplicate plugin action %q", value)
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out, nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func pluginActions(id string, actions, approvalActions []string) ([]string, []string, error) {
	if len(actions) == 0 {
		actions = legacyPluginActions(id)
	}
	actions, err := cleanStringSet(actions, true)
	if err != nil {
		return nil, nil, err
	}
	approvalActions, err = cleanStringSet(approvalActions, false)
	if err != nil {
		return nil, nil, err
	}
	for _, action := range approvalActions {
		if !containsString(actions, action) {
			return nil, nil, fmt.Errorf("approval action %q is not declared", action)
		}
	}
	return actions, approvalActions, nil
}

func normalizePluginRuntime(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return pluginRuntimeTask, nil
	}
	if value != pluginRuntimeTask && value != pluginRuntimePeer {
		return "", fmt.Errorf("invalid plugin runtime %q", value)
	}
	return value, nil
}

func normalizePluginPeerDeclarations(runtimeName string, actions []string, specs map[string]pluginActionSpec, protocols []pluginPeerProtocol) (string, map[string]pluginActionSpec, []pluginPeerProtocol, error) {
	runtimeName, err := normalizePluginRuntime(runtimeName)
	if err != nil {
		return "", nil, nil, err
	}
	actionSet := make(map[string]struct{}, len(actions))
	for _, action := range actions {
		actionSet[action] = struct{}{}
	}
	if len(specs) != 0 && len(specs) != len(actions) {
		return "", nil, nil, errors.New("action_specs must describe every declared action or be omitted")
	}
	normalizedSpecs := make(map[string]pluginActionSpec, len(specs))
	for rawAction, spec := range specs {
		action, err := cleanPluginAction(rawAction)
		if err != nil || action != rawAction {
			return "", nil, nil, errors.New("invalid plugin action_specs key")
		}
		if _, ok := actionSet[action]; !ok {
			return "", nil, nil, fmt.Errorf("action_specs references undeclared action %q", action)
		}
		spec.Runtime = strings.TrimSpace(spec.Runtime)
		if spec.Runtime == "" {
			return "", nil, nil, fmt.Errorf("action_spec %q requires a runtime", action)
		}
		spec.Runtime, err = normalizePluginRuntime(spec.Runtime)
		if err != nil {
			return "", nil, nil, err
		}
		spec.Role = strings.TrimSpace(spec.Role)
		if spec.Runtime == pluginRuntimeTask && spec.Role != "" {
			return "", nil, nil, fmt.Errorf("task action %q cannot declare a peer role", action)
		}
		if spec.Runtime == pluginRuntimePeer && spec.Role != "source" && spec.Role != "target" {
			return "", nil, nil, fmt.Errorf("peer action %q requires role source or target", action)
		}
		normalizedSpecs[action] = spec
	}
	normalizedProtocols := make([]pluginPeerProtocol, 0, len(protocols))
	seenProtocols := make(map[string]struct{}, len(protocols))
	referencedPeerActions := make(map[string]struct{}, len(actions))
	for _, protocol := range protocols {
		protocol.ID = strings.TrimSpace(protocol.ID)
		protocol.ABI = strings.TrimSpace(protocol.ABI)
		protocol.Transport = strings.TrimSpace(protocol.Transport)
		protocol.Approval = strings.TrimSpace(protocol.Approval)
		if cleanID, cleanErr := cleanPluginID(protocol.ID); cleanErr != nil || cleanID != protocol.ID ||
			protocol.ABI != pluginPeerABI || protocol.Transport != "direct_ordered" || protocol.Approval != "both_once" {
			return "", nil, nil, fmt.Errorf("invalid peer protocol declaration %q", protocol.ID)
		}
		if _, duplicate := seenProtocols[protocol.ID]; duplicate {
			return "", nil, nil, fmt.Errorf("duplicate peer protocol %q", protocol.ID)
		}
		seenProtocols[protocol.ID] = struct{}{}
		if len(protocol.Roles) != 2 || protocol.Roles["source"] == "" || protocol.Roles["target"] == "" {
			return "", nil, nil, fmt.Errorf("peer protocol %q must declare source and target roles", protocol.ID)
		}
		roles := make(map[string]string, 2)
		for role, action := range protocol.Roles {
			if role != "source" && role != "target" {
				return "", nil, nil, fmt.Errorf("peer protocol %q has invalid role %q", protocol.ID, role)
			}
			action = strings.TrimSpace(action)
			if _, ok := actionSet[action]; !ok {
				return "", nil, nil, fmt.Errorf("peer protocol %q references undeclared action %q", protocol.ID, action)
			}
			spec, ok := normalizedSpecs[action]
			if !ok || spec.Runtime != pluginRuntimePeer || spec.Role != role {
				return "", nil, nil, fmt.Errorf("peer action %q does not declare role %q", action, role)
			}
			if _, duplicate := referencedPeerActions[action]; duplicate {
				return "", nil, nil, fmt.Errorf("peer action %q is referenced more than once", action)
			}
			referencedPeerActions[action] = struct{}{}
			roles[role] = action
		}
		protocol.Roles = roles
		normalizedProtocols = append(normalizedProtocols, protocol)
	}
	for action, spec := range normalizedSpecs {
		if spec.Runtime != pluginRuntimePeer {
			continue
		}
		if _, found := referencedPeerActions[action]; !found {
			return "", nil, nil, fmt.Errorf("peer action %q is not referenced by peer_protocols", action)
		}
	}
	if runtimeName == pluginRuntimeTask && (len(normalizedProtocols) != 0 || len(referencedPeerActions) != 0) {
		return "", nil, nil, errors.New("task runtime cannot declare peer actions or peer_protocols")
	}
	if runtimeName == pluginRuntimePeer && len(normalizedProtocols) == 0 {
		return "", nil, nil, errors.New("peer runtime requires peer_protocols")
	}
	if len(normalizedSpecs) == 0 {
		normalizedSpecs = nil
	}
	return runtimeName, normalizedSpecs, normalizedProtocols, nil
}

func pluginPeerAction(meta installedPlugin, protocolID, role, action string) (pluginPeerProtocol, error) {
	spec, ok := meta.ActionSpecs[action]
	if !ok {
		spec = pluginActionSpec{Runtime: meta.Runtime}
	}
	if spec.Runtime != pluginRuntimePeer || spec.Role != role {
		return pluginPeerProtocol{}, fmt.Errorf("plugin action %q is not a %s peer action", action, role)
	}
	for _, protocol := range meta.PeerProtocols {
		if protocol.ID == protocolID && protocol.Roles[role] == action {
			return protocol, nil
		}
	}
	return pluginPeerProtocol{}, fmt.Errorf("plugin does not declare peer protocol %q for %s", protocolID, role)
}

func pluginDir(id string) (string, error) {
	id, err := cleanPluginID(id)
	if err != nil {
		return "", err
	}
	return containedPluginDir(pluginsDir(), id)
}

// containedPluginDir is a second boundary behind cleanPluginID. Filesystem
// containment must not depend on the validator remaining correct forever.
func containedPluginDir(root, id string) (string, error) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return "", errors.New("plugin directory escapes plugin root")
	}
	root = filepath.Clean(root)
	dir := filepath.Join(root, id)
	rel, err := filepath.Rel(root, dir)
	if err != nil || filepath.IsAbs(rel) || rel != id {
		return "", errors.New("plugin directory escapes plugin root")
	}
	return dir, nil
}

func validateOfficialManifest(m pluginManifest) (pluginArtifact, error) {
	if err := validatePluginUI(m.UI, m.Actions, m.ActionSpecs, m.Runtime); err != nil {
		return pluginArtifact{}, err
	}
	if m.SchemaVersion != 1 || m.Publisher != "Fleet Official" || m.License == "" {
		return pluginArtifact{}, errors.New("untrusted plugin manifest")
	}
	if id, err := cleanPluginID(m.ID); err != nil || id != m.ID {
		if err == nil {
			err = errors.New("plugin id must be canonical")
		}
		return pluginArtifact{}, err
	}
	if _, err := cleanPluginVersion(m.Version); err != nil {
		return pluginArtifact{}, err
	}
	if _, err := officialRepositoryPath(m.Repository); err != nil {
		return pluginArtifact{}, err
	}
	actions, _, err := pluginActions(m.ID, m.Actions, m.ApprovalActions)
	if err != nil {
		return pluginArtifact{}, err
	}
	if _, _, _, err := normalizePluginPeerDeclarations(m.Runtime, actions, m.ActionSpecs, m.PeerProtocols); err != nil {
		return pluginArtifact{}, err
	}
	for _, artifact := range m.Artifacts {
		if artifact.OS != runtime.GOOS || artifact.Arch != runtime.GOARCH {
			continue
		}
		if err := validateArtifactURL(artifact.URL, m.Repository, m.Version); err != nil {
			return pluginArtifact{}, err
		}
		if len(artifact.SHA256) != 64 {
			return pluginArtifact{}, errors.New("invalid plugin SHA-256")
		}
		if _, err := hex.DecodeString(artifact.SHA256); err != nil {
			return pluginArtifact{}, errors.New("invalid plugin SHA-256")
		}
		if _, err := cleanPluginEntrypoint(artifact.Entrypoint); err != nil {
			return pluginArtifact{}, err
		}
		return artifact, nil
	}
	return pluginArtifact{}, fmt.Errorf("plugin has no artifact for %s/%s", runtime.GOOS, runtime.GOARCH)
}

func installPlugin(ctx context.Context, m pluginManifest) (installedPlugin, error) {
	return installPluginFromHub(ctx, m, "", "")
}

func installPluginFromHub(ctx context.Context, m pluginManifest, hubInput, hubToken string) (installedPlugin, error) {
	artifact, err := validateOfficialManifest(m)
	if err != nil {
		return installedPlugin{}, err
	}
	actions, approvalActions, err := pluginActions(m.ID, m.Actions, m.ApprovalActions)
	if err != nil {
		return installedPlugin{}, err
	}
	runtimeName, actionSpecs, peerProtocols, err := normalizePluginPeerDeclarations(m.Runtime, actions, m.ActionSpecs, m.PeerProtocols)
	if err != nil {
		return installedPlugin{}, err
	}
	dir, err := pluginDir(m.ID)
	if err != nil {
		return installedPlugin{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return installedPlugin{}, err
	}
	downloadURL := artifact.URL
	authorization := ""
	if strings.TrimSpace(artifact.MirrorURL) != "" {
		if err := validatePluginMirrorURL(artifact.MirrorURL, m.ID, m.Version, artifact.OS, artifact.Arch, hubInput); err != nil {
			return installedPlugin{}, err
		}
		downloadURL = artifact.MirrorURL
		authorization, err = highSecAuthorization(ctx, hubInput, hubToken)
		if err != nil {
			return installedPlugin{}, err
		}
		if authorization == "" {
			return installedPlugin{}, errors.New("plugin mirror requires Hub authentication")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return installedPlugin{}, err
	}
	req.Header.Set("User-Agent", "Fleet-Agent/"+agentVersion)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	var checkRedirect func(*http.Request, []*http.Request) error
	if strings.TrimSpace(artifact.MirrorURL) != "" {
		checkRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	res, err := doHTTPWithHubRoutes(ctx, req, 3*time.Minute, checkRedirect)
	if err != nil {
		return installedPlugin{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return installedPlugin{}, fmt.Errorf("download plugin: HTTP %d", res.StatusCode)
	}
	if res.ContentLength > pluginMaxDownload {
		return installedPlugin{}, errors.New("plugin artifact exceeds 100 MiB")
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return installedPlugin{}, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(res.Body, pluginMaxDownload+1))
	closeErr := tmp.Close()
	if copyErr != nil {
		return installedPlugin{}, copyErr
	}
	if closeErr != nil {
		return installedPlugin{}, closeErr
	}
	if n > pluginMaxDownload {
		return installedPlugin{}, errors.New("plugin artifact exceeds 100 MiB")
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, artifact.SHA256) {
		return installedPlugin{}, fmt.Errorf("plugin SHA-256 mismatch: got %s", got)
	}
	if err := os.Chmod(tmpName, 0o700); err != nil {
		return installedPlugin{}, err
	}
	target := filepath.Join(dir, artifact.Entrypoint)
	backup := target + ".previous"
	_ = os.Remove(backup)
	if _, err := os.Stat(target); err == nil {
		if err := os.Rename(target, backup); err != nil {
			return installedPlugin{}, err
		}
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Rename(backup, target)
		return installedPlugin{}, err
	}
	meta := installedPlugin{
		ID:              m.ID,
		Name:            m.Name,
		Version:         m.Version,
		Publisher:       m.Publisher,
		License:         m.License,
		Repository:      m.Repository,
		ArtifactURL:     artifact.URL,
		SHA256:          strings.ToLower(artifact.SHA256),
		Entrypoint:      artifact.Entrypoint,
		Actions:         actions,
		ApprovalActions: approvalActions,
		Runtime:         runtimeName,
		ActionSpecs:     actionSpecs,
		PeerProtocols:   peerProtocols,
		UI:              m.UI,
		InstalledAt:     time.Now().UnixMilli(),
	}
	if meta.UI == nil {
		meta.UI = pluginUIFromExecutable(target, actions, actionSpecs, runtimeName)
	}
	if err := writePluginMeta(dir, meta); err != nil {
		_ = os.Remove(target)
		_ = os.Rename(backup, target)
		return installedPlugin{}, err
	}
	_ = os.Remove(backup)
	return meta, nil
}

// The registry names actions and artifacts. The page declaration stays in the
// hash-pinned plugin. A manifest that names an action outside that list is ignored.
func pluginUIFromExecutable(path string, actions []string, specs map[string]pluginActionSpec, runtimeName string) *pluginUI {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "manifest")
	cmd.Stdin = nil
	env := make([]string, 0, len(os.Environ()))
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "FLEET_") {
			continue
		}
		env = append(env, item)
	}
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil || len(out) == 0 || len(out) > 64<<10 {
		return nil
	}
	var wrapped struct {
		Result json.RawMessage `json:"result"`
	}
	raw := out
	if json.Unmarshal(out, &wrapped) == nil && len(wrapped.Result) > 0 {
		raw = wrapped.Result
	}
	var body struct {
		UI *pluginUI `json:"ui"`
	}
	if json.Unmarshal(raw, &body) != nil || body.UI == nil {
		return nil
	}
	if err := validatePluginUI(body.UI, actions, specs, runtimeName); err != nil {
		return nil
	}
	return body.UI
}

func writePluginMeta(dir string, meta installedPlugin) error {
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".metadata.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	target := filepath.Join(dir, "metadata.json")
	if runtime.GOOS == "windows" {
		_ = os.Remove(target)
	}
	return os.Rename(tmp, target)
}

func readPluginMeta(id string) (installedPlugin, string, error) {
	dir, err := pluginDir(id)
	if err != nil {
		return installedPlugin{}, "", err
	}
	b, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if err != nil {
		return installedPlugin{}, "", err
	}
	var meta installedPlugin
	if err := json.Unmarshal(b, &meta); err != nil {
		return meta, "", err
	}
	if meta.ID != id {
		return meta, "", errors.New("plugin metadata id mismatch")
	}
	actions, approvalActions, err := pluginActions(meta.ID, meta.Actions, meta.ApprovalActions)
	if err != nil {
		return meta, "", err
	}
	meta.Actions = actions
	meta.ApprovalActions = approvalActions
	meta.Runtime, meta.ActionSpecs, meta.PeerProtocols, err = normalizePluginPeerDeclarations(meta.Runtime, meta.Actions, meta.ActionSpecs, meta.PeerProtocols)
	if err != nil {
		return meta, "", err
	}
	return meta, dir, nil
}

// installedPluginMetadata returns a detached, read-only view for core handlers.
// In particular, callers can decide consent policy without parsing metadata.json.
func installedPluginMetadata(id string) (installedPlugin, error) {
	meta, _, err := readPluginMeta(id)
	if err != nil {
		return installedPlugin{}, err
	}
	meta.Actions = append([]string(nil), meta.Actions...)
	meta.ApprovalActions = append([]string(nil), meta.ApprovalActions...)
	return meta, nil
}

func validateInstalledPlugin(meta installedPlugin) error {
	if err := validatePluginUI(meta.UI, meta.Actions, meta.ActionSpecs, meta.Runtime); err != nil {
		return err
	}
	if _, err := cleanPluginID(meta.ID); err != nil {
		return err
	}
	if meta.Publisher != "Fleet Official" || strings.TrimSpace(meta.License) == "" {
		return errors.New("untrusted installed plugin")
	}
	if _, err := cleanPluginVersion(meta.Version); err != nil {
		return err
	}
	if _, err := officialRepositoryPath(meta.Repository); err != nil {
		return err
	}
	if meta.ArtifactURL == "" {
		if !legacyPluginAllowsMissingArtifact(meta.ID) {
			return errors.New("installed plugin is missing artifact provenance; reinstall it")
		}
	} else if err := validateArtifactURL(meta.ArtifactURL, meta.Repository, meta.Version); err != nil {
		return err
	}
	if len(meta.SHA256) != 64 {
		return errors.New("invalid installed plugin SHA-256")
	}
	if _, err := hex.DecodeString(meta.SHA256); err != nil {
		return errors.New("invalid installed plugin SHA-256")
	}
	if _, err := cleanPluginEntrypoint(meta.Entrypoint); err != nil {
		return err
	}
	actions, _, err := pluginActions(meta.ID, meta.Actions, meta.ApprovalActions)
	if err != nil {
		return err
	}
	_, _, _, err = normalizePluginPeerDeclarations(meta.Runtime, actions, meta.ActionSpecs, meta.PeerProtocols)
	return err
}

func verifyPluginBinary(dir string, meta installedPlugin) (string, error) {
	path := filepath.Join(dir, meta.Entrypoint)
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("plugin entrypoint is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, meta.SHA256) {
		return "", fmt.Errorf("installed plugin SHA-256 mismatch: got %s", got)
	}
	return path, nil
}

func trustedInstalledPlugin(id string) (installedPlugin, string, string, error) {
	meta, dir, err := readPluginMeta(id)
	if err != nil {
		return installedPlugin{}, "", "", err
	}
	if err := validateInstalledPlugin(meta); err != nil {
		return installedPlugin{}, "", "", err
	}
	path, err := verifyPluginBinary(dir, meta)
	if err != nil {
		return installedPlugin{}, "", "", err
	}
	return meta, dir, path, nil
}

func installedPluginForAction(id, action string) (installedPlugin, string, error) {
	action, err := cleanPluginAction(action)
	if err != nil {
		return installedPlugin{}, "", err
	}
	meta, _, path, err := trustedInstalledPlugin(id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return installedPlugin{}, "", fmt.Errorf("plugin %s is not installed", id)
		}
		return installedPlugin{}, "", err
	}
	if !containsString(meta.Actions, action) {
		return installedPlugin{}, "", fmt.Errorf("plugin %s does not declare action %q", id, action)
	}
	return meta, path, nil
}

func installedPluginForTaskAction(id, action string) (installedPlugin, string, error) {
	meta, path, err := installedPluginForAction(id, action)
	if err != nil {
		return installedPlugin{}, "", err
	}
	spec, ok := meta.ActionSpecs[action]
	if !ok {
		spec.Runtime = meta.Runtime
	}
	if spec.Runtime != pluginRuntimeTask {
		return installedPlugin{}, "", fmt.Errorf("plugin action %q requires the peer runtime", action)
	}
	return meta, path, nil
}

func installedPluginForPeerAction(id, protocol, role, action string) (installedPlugin, string, error) {
	meta, path, err := installedPluginForAction(id, action)
	if err != nil {
		return installedPlugin{}, "", err
	}
	if _, err := pluginPeerAction(meta, protocol, role, action); err != nil {
		return installedPlugin{}, "", err
	}
	return meta, path, nil
}

func listInstalledPlugins() ([]installedPlugin, error) {
	entries, err := os.ReadDir(pluginsDir())
	if errors.Is(err, os.ErrNotExist) {
		return []installedPlugin{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]installedPlugin, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		meta, _, err := readPluginMeta(entry.Name())
		if err == nil {
			out = append(out, meta)
		}
	}
	return out, nil
}

func uninstallPlugin(id string) (map[string]any, error) {
	dir, err := pluginDir(id)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, "metadata.json")); err != nil {
		return nil, fmt.Errorf("plugin %s is not installed", id)
	}
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "removed": true}, nil
}

func runPluginCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tree, err := startPluginProcess(cmd)
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		tree.close()
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		tree.terminate(false)
		select {
		case <-done:
			return ctx.Err()
		case <-time.After(time.Second):
		}
		tree.terminate(true)
		<-done
		return ctx.Err()
	}
}

func invokePlugin(ctx context.Context, req pluginRequest) (any, error) {
	_, path, err := installedPluginForTaskAction(req.PluginID, req.Action)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	timeout := req.TimeoutS
	if timeout <= 0 {
		timeout = 900
	}
	if timeout > 3600 {
		timeout = 3600
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	input := req.Input
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	inv, hasInvocation := ctx.Value(pluginInvocationKey{}).(pluginInvocation)
	payloadObject := map[string]any{"action": req.Action, "input": input}
	if hasInvocation {
		payloadObject["context"] = inv
	}
	payload, err := json.Marshal(payloadObject)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path)
	cmd.Env = append(os.Environ(), "FLEET_PLUGIN_DATA_DIR="+filepath.Join(dir, "data"))
	if hasInvocation && inv.agent != nil {
		token, finish := inv.agent.registerPluginScope(req.PluginID, inv.Corr, inv.Actor)
		defer finish()
		if token != "" {
			cmd.Env = append(cmd.Env, "FLEET_PLUGIN_ACTIVITY_URL="+settingsURL()+"/api/plugin-activity", "FLEET_PLUGIN_ACTIVITY_TOKEN="+token, "FLEET_PLUGIN_STORAGE_URL="+settingsURL()+"/api/plugin-storage-key")
		}
	}
	cmd.Stdin = bytes.NewReader(payload)
	out := &capBuffer{max: pluginMaxOutput}
	errOut := &capBuffer{max: 256 << 10}
	cmd.Stdout, cmd.Stderr = out, errOut
	if err := runPluginCommand(callCtx, cmd); err != nil {
		if callCtx.Err() != nil {
			return nil, fmt.Errorf("plugin timed out: %w", callCtx.Err())
		}
		return nil, fmt.Errorf("plugin failed: %w: %s", err, strings.TrimSpace(errOut.String()))
	}
	var reply struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal([]byte(out.String()), &reply); err != nil {
		return nil, fmt.Errorf("invalid plugin response: %w", err)
	}
	if !reply.OK {
		return nil, errors.New(reply.Error)
	}
	var result any
	if len(reply.Result) > 0 {
		if err := json.Unmarshal(reply.Result, &result); err != nil {
			return nil, err
		}
	}
	return result, nil
}
