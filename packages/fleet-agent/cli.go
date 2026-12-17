package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/TITOCHAN2023/fleetForAgent/internal/pane"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func apiRoot() string {
	return settingsURL()
}

func isCLICommand(name string) bool {
	switch name {
	case "help", "-h", "--help", "version", "--version",
		"status", "start", "stop", "quit", "restart",
		"enable", "disable", "permit", "connect",
		"session", "approve", "deny", "plugins", "activity", "storage", "settings", "install", "update", "rollback", "autoupdate":
		return true
	default:
		return false
	}
}

func runCLI(args []string) int {
	initCLIStdio()
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "help", "-h", "--help":
		printHelp()
		return 0
	case "version", "--version":
		fmt.Println("fleet", agentVersion)
		return 0
	case "session":
		err = pane.SessionCLI(rest)
	case "status":
		err = cliStatus(rest)
	case "start":
		err = cliStart(rest)
	case "stop":
		err = cliStop()
	case "quit":
		err = cliQuit()
	case "restart":
		err = cliRestart()
	case "update":
		err = cliUpdate(rest)
	case "rollback":
		err = cliRollback()
	case "autoupdate":
		err = cliAutoUpdate(rest)
	case "enable":
		err = cliEnabled(true)
	case "disable":
		err = cliEnabled(false)
	case "permit":
		err = cliPermit(rest)
	case "connect":
		err = cliConnect(rest)
	case "approve":
		err = cliPost("/api/approve", nil)
	case "deny":
		err = cliPost("/api/deny", nil)
	case "plugins":
		err = cliPlugins(rest)
	case "storage":
		err = cliStorage(rest)
	case "activity":
		err = cliGetJSON("/api/activity")
	case "settings":
		fmt.Println(settingsURL())
		return 0
	case "install":
		err = cliInstall()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		printHelp()
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func helpText() string {
	return fmt.Sprintf(`Fleet Agent %s — same process as the tray / settings UI.

Commands talk to the local agent at 127.0.0.1:17890 (FLEET_SETTINGS_ADDR
overrides; FLEET_HOME overrides ~/.fleet-agent). If the agent is running,
CLI and UI share one state. Do not edit config.json while it runs.

  fleet start [--hub URL] [--token TOKEN] [--permit off|ask|allow]
  fleet stop                 disable (daemon stays in the tray)
  fleet quit                 exit the daemon
  fleet restart              this process respawns on its own listen addr
  fleet update [--check] [--force] [--url URL] [--sha256 HEX]
  fleet autoupdate on|off    persist the idle auto-update toggle (default off)
  fleet rollback             swap in the previous binary and restart
  fleet session [close] NAME  open/reconnect a mux shell; Ctrl+] detaches
  fleet status [--json]
  fleet enable | disable
  fleet permit off|ask|allow
  fleet connect [hub] [--token TOKEN]
  fleet approve | deny
  fleet install              put "fleet" on PATH
  fleet help

fleet storage [setup|unlock] [--password-stdin]
fleet plugins [install-local /absolute/package/directory]
  fleet activity             recent persistent device activity (JSON)
  fleet settings             print the local settings URL

Linux also serves the local page; it never opens a browser automatically.
Start the daemon with:  fleet start   or   fleet --daemon
`, agentVersion)
}

func printHelp() {
	fmt.Print(helpText())
}

func cliStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := liveState()
	if err != nil {
		fmt.Println("running: no")
		fmt.Println("hint: fleet start")
		return nil
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	fmt.Println("running: yes")
	fmt.Println("version:", emptyDash(st.AgentVer))
	fmt.Println("enabled:", st.Enabled)
	fmt.Println("conn:   ", st.Conn)
	if st.Route != "" {
		fmt.Println("route:  ", st.Route)
	}
	fmt.Println("permit: ", st.Permit)
	fmt.Println("device: ", st.DeviceID)
	fmt.Println("hub:    ", emptyDash(st.HubInput))
	fmt.Println("token:  ", tokenMark(st.HubToken))
	if st.Error != "" {
		fmt.Println("error:  ", st.Error)
	}
	if st.Pending != nil {
		fmt.Println("pending:", st.Pending.Command)
	}
	return nil
}

func cliStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	hub := fs.String("hub", "", "hub URL")
	token := fs.String("token", "", "hub token")
	permit := fs.String("permit", "", "off|ask|allow")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *hub == "" {
		*hub = firstNonEmpty(os.Getenv("FLEET_URL"), os.Getenv("FLEET_HUB"))
	}
	if *token == "" {
		*token = firstNonEmpty(os.Getenv("FLEET_TOKEN"), os.Getenv("FLEET_HUB_TOKEN"))
	}
	if !agentRunning() {
		if err := writeOfflineStart(*hub, *token, *permit); err != nil {
			return err
		}
		if err := spawnDaemon(); err != nil {
			return err
		}
		if err := waitReady(12 * time.Second); err != nil {
			return err
		}
	}
	if *permit != "" {
		if err := postJSON("/api/permit", map[string]string{"permit": *permit}); err != nil {
			return err
		}
	}
	if err := postJSON("/api/enabled", map[string]bool{"enabled": true}); err != nil {
		return err
	}
	body := map[string]string{}
	if *hub != "" {
		body["hub"] = *hub
	}
	if *token != "" {
		body["token"] = *token
	}
	if err := postJSON("/api/connect", body); err != nil {
		return err
	}
	waitConn(5 * time.Second)
	return cliStatus(nil)
}

func cliStop() error {
	if !agentRunning() {
		return fmt.Errorf("agent not running")
	}
	return postJSON("/api/enabled", map[string]bool{"enabled": false})
}

func cliQuit() error {
	if !agentRunning() {
		fmt.Println("agent not running")
		return nil
	}
	_ = postJSON("/api/quit", map[string]string{})
	return nil
}

func cliRestart() error {
	if !agentRunning() {
		return fmt.Errorf("agent not running; fleet start")
	}
	if err := postJSON("/api/restart", map[string]string{}); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond)
	if err := waitReady(20 * time.Second); err != nil {
		return err
	}
	return cliStatus(nil)
}

func cliUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	check := fs.Bool("check", false, "")
	force := fs.Bool("force", false, "")
	rawURL := fs.String("url", "", "")
	sum := fs.String("sha256", "", "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !agentRunning() {
		if *check {
			info, err := checkUpdate()
			printUpdateInfo(info)
			return err
		}
		return fmt.Errorf("agent not running; fleet start, then fleet update")
	}
	if *check {
		info, err := getUpdate("/api/update?refresh=1")
		printUpdateInfo(info)
		return err
	}
	body := updateRequest{URL: *rawURL, SHA256: *sum, Force: *force}
	if err := postJSON("/api/update", body); err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		info, err := getUpdate("/api/update")
		if err != nil {
			if waitErr := waitReady(20 * time.Second); waitErr == nil {
				return cliStatus(nil)
			}
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if info.Phase == "error" && info.Error != "" {
			return fmt.Errorf("%s", info.Error)
		}
		if info.Phase == "idle" {
			printUpdateInfo(info)
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err := waitReady(8 * time.Second); err != nil {
		return err
	}
	return cliStatus(nil)
}

func cliAutoUpdate(args []string) error {
	if len(args) < 1 || (args[0] != "on" && args[0] != "off") {
		return fmt.Errorf("usage: fleet autoupdate on|off")
	}
	if !agentRunning() {
		return fmt.Errorf("agent not running; fleet start")
	}
	if err := postJSON("/api/autoupdate", map[string]bool{"autoUpdate": args[0] == "on"}); err != nil {
		return err
	}
	return cliStatus(nil)
}

func cliRollback() error {
	if !agentRunning() {
		return fmt.Errorf("agent not running; fleet start")
	}
	if err := postJSON("/api/rollback", map[string]string{}); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond)
	if err := waitReady(20 * time.Second); err != nil {
		return err
	}
	return cliStatus(nil)
}

func printUpdateInfo(info updateInfo) {
	fmt.Println("current:", info.Current)
	if info.Latest != "" {
		fmt.Println("latest: ", info.Latest)
	}
	if info.Asset != "" {
		fmt.Println("asset:  ", info.Asset)
	}
	fmt.Println("available:", info.Available)
	if info.Error != "" {
		fmt.Println("error:  ", info.Error)
	}
}

func getUpdate(path string) (updateInfo, error) {
	client := settingsClient(30 * time.Second)
	res, err := client.Get(apiRoot() + path)
	if err != nil {
		return updateInfo{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return updateInfo{}, fmt.Errorf("agent http %s", res.Status)
	}
	var info updateInfo
	if err := json.NewDecoder(res.Body).Decode(&info); err != nil {
		return updateInfo{}, err
	}
	return info, nil
}

func cliEnabled(on bool) error {
	if !agentRunning() {
		return fmt.Errorf("agent not running; fleet start")
	}
	return postJSON("/api/enabled", map[string]bool{"enabled": on})
}

func cliPermit(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: fleet permit off|ask|allow")
	}
	p := args[0]
	if p != "off" && p != "ask" && p != "allow" {
		return fmt.Errorf("permit must be off, ask, or allow")
	}
	if !agentRunning() {
		return fmt.Errorf("agent not running; fleet start")
	}
	return postJSON("/api/permit", map[string]string{"permit": p})
}

func cliConnect(args []string) error {
	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	token := fs.String("token", "", "hub token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	hub := fs.Arg(0)
	if !agentRunning() {
		return fmt.Errorf("agent not running; fleet start")
	}
	body := map[string]string{}
	if hub != "" {
		body["hub"] = hub
	}
	if *token != "" {
		body["token"] = *token
	}
	if err := postJSON("/api/connect", body); err != nil {
		return err
	}
	waitConn(5 * time.Second)
	return cliStatus(nil)
}

func cliPost(path string, body any) error {
	if !agentRunning() {
		return fmt.Errorf("agent not running; fleet start")
	}
	return postJSON(path, body)
}

func cliInstall() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		dir := filepath.Join(os.Getenv("LOCALAPPDATA"), "Fleet")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		dest := filepath.Join(dir, "fleet.exe")
		in, err := os.ReadFile(exe)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dest, in, 0o755); err != nil {
			return err
		}
		fmt.Println("installed", dest)
		fmt.Println("add that folder to PATH, then: fleet status")
		return nil
	}
	dest := "/usr/local/bin/fleet"
	if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
		// keep going; symlink may replace
	}
	if err := os.Symlink(exe, dest); err != nil {
		fmt.Fprintf(os.Stderr, "need write access to %s\n", dest)
		fmt.Fprintf(os.Stderr, "run: sudo ln -sf %q %s\n", exe, dest)
		return err
	}
	fmt.Println("installed", dest, "->", exe)
	return nil
}

func liveState() (State, error) {
	client := settingsClient(time.Second)
	res, err := client.Get(apiRoot() + "/api/state")
	if err != nil {
		return State{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return State{}, fmt.Errorf("agent http %s", res.Status)
	}
	var st State
	if err := json.NewDecoder(res.Body).Decode(&st); err != nil {
		return State{}, err
	}
	return st, nil
}

func agentRunning() bool {
	_, err := liveState()
	return err == nil
}

func waitReady(d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		_, err := liveState()
		if err == nil {
			return nil
		}
		if errors.Is(err, errForeignSettingsOwner) {
			return fmt.Errorf("%s: %w", settingsAddr(), err)
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("agent did not come up on %s", settingsAddr())
}

func waitConn(d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		st, err := liveState()
		if err == nil && (st.Conn == "online" || st.Conn == "error") {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func postJSON(path string, body any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	client := settingsClient(5 * time.Second)
	res, err := client.Post(apiRoot()+path, "application/json", rdr)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		slurp, _ := io.ReadAll(res.Body)
		return fmt.Errorf("%s: %s %s", path, res.Status, bytes.TrimSpace(slurp))
	}
	return nil
}

func writeOfflineStart(hub, token, permit string) error {
	dir := fleetHome()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, "config.json")
	cfg := map[string]any{
		"enabled":  true,
		"permit":   "ask",
		"hubInput": "",
		"hubToken": "",
		"deviceId": "",
	}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &cfg)
	}
	cfg["enabled"] = true
	if hub != "" {
		cfg["hubInput"] = hub
	}
	if token != "" {
		cfg["hubToken"] = token
	}
	if permit == "off" || permit == "ask" || permit == "allow" {
		cfg["permit"] = permit
	}
	if s, _ := cfg["deviceId"].(string); s == "" {
		cfg["deviceId"] = newDeviceID()
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func spawnDaemon() error {
	cmd, err := selfCommand("--daemon")
	if err != nil {
		return err
	}
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = detachAttr()
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func tokenMark(s string) string {
	if strings.TrimSpace(s) == "" {
		return "missing"
	}
	return "set"
}

func cliGetJSON(path string) error {
	r, err := settingsClient(30 * time.Second).Get(apiRoot() + path)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return fmt.Errorf("local API: %s", r.Status)
	}
	_, err = io.Copy(os.Stdout, r.Body)
	return err
}
func cliPlugins(args []string) error {
	if len(args) == 0 {
		return cliGetJSON("/api/plugins")
	}
	if len(args) == 2 && args[0] == "install-local" {
		return cliPost("/api/plugins/install-local", map[string]any{"directory": args[1]})
	}
	return fmt.Errorf("usage: fleet plugins [install-local /absolute/package/directory]")
}

func cliStorage(args []string) error {
	if len(args) == 0 {
		return cliGetJSON("/api/storage")
	}
	if args[0] != "setup" && args[0] != "unlock" {
		return fmt.Errorf("usage: fleet storage [setup|unlock] [--password-stdin]")
	}
	password := []byte{}
	if len(args) > 1 {
		if len(args) != 2 || args[1] != "--password-stdin" {
			return fmt.Errorf("usage: fleet storage [setup|unlock] [--password-stdin]")
		}
		info, err := os.Stdin.Stat()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeCharDevice != 0 {
			return fmt.Errorf("passphrase must be supplied through stdin, not typed into an echoing terminal")
		}
		password, err = io.ReadAll(io.LimitReader(os.Stdin, 4097))
		if err != nil {
			return err
		}
		if len(password) > 4096 {
			return fmt.Errorf("passphrase input too large")
		}
		password = bytes.TrimSuffix(bytes.TrimSuffix(password, []byte("\n")), []byte("\r"))
	}
	defer clear(password)
	return cliPost("/api/storage/"+args[0], map[string]any{"password": string(password)})
}
