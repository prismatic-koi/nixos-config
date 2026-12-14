// Package tmux provides helpers for querying and controlling a running tmux server.
package tmux

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prismatic-koi/prism/internal/sessionname"
)

// TmuxBin is the path to the tmux binary. Injected at build time via ldflags
// so that prism can find tmux regardless of the invoking shell's PATH
// (e.g. when launched from a tmux display-popup on macOS with a stripped PATH).
// Falls back to "tmux" for local dev builds.
var TmuxBin = "tmux"

// Session represents a tmux session with its agent state.
type Session struct {
	Name        string
	AgentState  string // active | waiting | finished | compacting | error | ""
	AgentPath   string // pane_current_path of the agent window
	AgentTitle  string // @agent_title window option, set by the tmux-status plugin
	ClientCount int    // number of tmux clients currently attached
}

// run executes a tmux command and returns trimmed stdout. On failure, the
// returned error wraps the original *exec.ExitError (or other exec error) and
// includes the full tmux argv plus the trimmed contents of tmux's stderr.
// tmux writes its actual diagnostic ("can't find session", "duplicate session",
// "index in use", etc.) on stderr, so capturing it is essential — without it
// every failure surfaces as a context-free "exit status 1".
//
// Edge case: if tmux exits non-zero with no stderr output, the error still
// carries the argv and the wrapped exec error; the trailing ": " is followed
// by an empty string rather than a nil deref.
func run(args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(TmuxBin, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("tmux %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// clientsPerSession returns a map of session name → number of attached clients.
func clientsPerSession() map[string]int {
	counts := map[string]int{}
	out, err := run("list-clients", "-F", "#{session_name}")
	if err != nil {
		return counts
	}
	for _, name := range strings.Split(out, "\n") {
		name = strings.TrimSpace(name)
		if name != "" {
			counts[name]++
		}
	}
	return counts
}

// Sessions returns all current tmux sessions.
// It uses two bulk tmux calls (list-sessions + list-windows -a + list-clients)
// regardless of the number of sessions, so the subprocess cost does not grow
// per session.
func Sessions() ([]Session, error) {
	// Single call: all sessions.
	sessOut, err := run("list-sessions", "-F", "#{session_name}")
	if err != nil {
		return nil, err
	}

	// Single call: all windows across all sessions.
	winOut, _ := run(
		"list-windows", "-a",
		"-F", "#{session_name}|#{window_name}|#{@agent_state}|#{pane_current_path}|#{@agent_title}",
	)

	// Build a lookup: session → (state, path, title) from the agent window.
	type agentInfo struct{ state, path, title string }
	agentBySession := make(map[string]agentInfo)
	for _, line := range strings.Split(winOut, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 5)
		if len(parts) != 5 {
			continue
		}
		if parts[1] == "agent" {
			agentBySession[parts[0]] = agentInfo{
				state: parts[2],
				path:  parts[3],
				title: parts[4],
			}
		}
	}

	clients := clientsPerSession()

	var sessions []Session
	for _, name := range strings.Split(sessOut, "\n") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		info := agentBySession[name]
		sessions = append(sessions, Session{
			Name:        name,
			AgentState:  info.state,
			AgentPath:   info.path,
			AgentTitle:  info.title,
			ClientCount: clients[name],
		})
	}
	return sessions, nil
}

// SwitchClient switches the named client to the named session.
func SwitchClient(client, session string) error {
	_, err := run("switch-client", "-c", client, "-t", session)
	return err
}

// SwitchClientCurrent switches the current tmux client to the named session.
func SwitchClientCurrent(session string) (string, error) {
	return run("switch-client", "-t", session)
}

// SwitchClientLast switches the named client back to its previously-viewed
// session (equivalent to `tmux switch-client -c <client> -l`). This is used
// by the persistent dashboard on q/esc to return the viewer to where they came
// from without needing any stored caller state.
func SwitchClientLast(client string) error {
	_, err := run("switch-client", "-c", client, "-l")
	return err
}

// CurrentSession returns the session name for the current tmux client.
func CurrentSession() (string, error) {
	return run("display-message", "-p", "#{session_name}")
}

// ClientSession returns the session name that the named client is currently
// viewing. Unlike CurrentSession, this works correctly from inside a
// persistent session (e.g. prism-dashboard) where the process session differs
// from the client's actual session.
func ClientSession(client string) (string, error) {
	if client == "" {
		return CurrentSession()
	}
	return run("display-message", "-t", client, "-p", "#{session_name}")
}

// CallerSession returns the value of the @prism_caller global tmux option,
// which is stamped by the C-w / prefix+D bindings before attaching to
// prism-dashboard. This reliably identifies which session the viewer came from.
func CallerSession() string {
	val, _ := run("show-option", "-gv", "@prism_caller")
	return val
}

// CallerClient returns the @prism_caller_client global — the client name
// that opened the dashboard. Used to switch-client the right terminal on Enter.
func CallerClient() string {
	val, _ := run("show-option", "-gv", "@prism_caller_client")
	return val
}

// CurrentClient returns the client name for the current tmux client.
func CurrentClient() (string, error) {
	return run("display-message", "-p", "#{client_name}")
}

// ClientForSession returns the name of the tmux client attached to the named
// session, resolved deterministically via list-clients.
//
// A pane-resident process (such as the persistent prism-dashboard) has no
// invoking client, so display-message -p '#{client_name}' is unsound from it:
// tmux resolves the "current client" indirectly and can return a client that
// is attached to a different session, or an empty string. list-clients -t <session>
// lists only the clients that actually view that session, which is the correct
// switch-client target.
//
// When several clients view the session (mirrored viewing), the client with
// the most recent activity is returned - that is the client that most likely
// sent the key that triggered the query. When no client is attached, it
// returns "" with a nil error.
func ClientForSession(session string) (string, error) {
	out, err := run("list-clients", "-t", session, "-F", "#{client_activity}|#{client_name}")
	if err != nil {
		return "", err
	}
	return mostRecentClient(out), nil
}

// mostRecentClient parses the output of
// `list-clients -F '#{client_activity}|#{client_name}'` and returns the client
// name with the greatest activity timestamp. It returns "" when the input has
// no usable line. It is split out from ClientForSession so the selection logic
// is unit-testable without a live tmux server.
func mostRecentClient(out string) string {
	best := ""
	var bestAct int64 = -1
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 2)
		if len(parts) != 2 {
			continue
		}
		name := strings.TrimSpace(parts[1])
		if name == "" {
			continue
		}
		var act int64
		fmt.Sscan(strings.TrimSpace(parts[0]), &act)
		if act >= bestAct {
			bestAct = act
			best = name
		}
	}
	return best
}

// CurrentPanePath returns the pane_current_path of the current pane.
func CurrentPanePath() (string, error) {
	return run("display-message", "-p", "#{pane_current_path}")
}

// HasSession returns true if a session with the given name exists.
func HasSession(name string) bool {
	err := exec.Command(TmuxBin, "has-session", "-t", name).Run()
	return err == nil
}

// AgentStateOf returns the @agent_state of the agent window in the named
// session. Returns an empty string if the session does not exist or has no
// agent window.
func AgentStateOf(name string) string {
	state, err := GetWindowOption(name+":agent", "@agent_state")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(state)
}

// NewSession creates a new detached session. It refuses a name outside
// sessionname.SessionNameSafeSet, because tmux.nix puts the session name
// into shell commands.
func NewSession(name, dir string) error {
	if err := sessionname.ValidateName(name); err != nil {
		return err
	}
	_, err := run("new-session", "-ds", name, "-c", dir)
	return err
}

// DetachClient detaches the named client from its current session.
// If client is empty, detaches the current client.
func DetachClient(client string) error {
	if client == "" {
		_, err := run("detach-client")
		return err
	}
	_, err := run("detach-client", "-c", client)
	return err
}

// RenameWindow renames a window in a session.
func RenameWindow(target, name string) error {
	_, err := run("rename-window", "-t", target, name)
	return err
}

// NewWindow creates a new window in a session. name may be empty.
// When cmd is non-empty, the window starts executing that command immediately
// via "sh -c <cmd>", bypassing tmux's command parser entirely. This avoids
// semicolons in the command being treated as tmux command separators (which
// would happen with SendKeys). Note: when a command is given, the pane exits
// when the command exits — the user's default shell is NOT started.
//
// envVars is an optional map of environment variables to set in the new pane
// via tmux's -e KEY=VALUE flag. Each entry produces one -e flag. Pass nil or
// an empty map for no additional env vars. The map is iterated in sorted key
// order so the resulting argument list is deterministic.
func NewWindow(session string, idx int, name, dir string, cmd string, envVars map[string]string) error {
	_, err := run(newWindowArgs(session, idx, name, dir, cmd, envVars, nil)...)
	return err
}

// NewWindowPane creates a window like NewWindow and returns the ID of its
// pane, for example "%12".
func NewWindowPane(session string, idx int, name, dir string, cmd string, envVars map[string]string) (string, error) {
	return run(newWindowArgs(session, idx, name, dir, cmd, envVars, []string{"-P", "-F", "#{pane_id}"})...)
}

// AgentPaneOption is the pane option that marks the pane of the agent
// process. The pane-died hook in tmux.nix passes its value, and
// `prism event pane-died` acts only for a pane with the value "1". A pane
// that a user splits off in the agent window does not get the option, so
// its exit does not change the session state (#3306).
const AgentPaneOption = "@prism_agent_pane"

// MarkAgentPane sets AgentPaneOption to "1" on the pane paneID. The option
// belongs to the pane, so it stays on the agent pane when the pane moves to
// another window.
func MarkAgentPane(paneID string) error {
	if !strings.HasPrefix(paneID, "%") {
		return fmt.Errorf("mark agent pane: %q is not a pane ID", paneID)
	}
	_, err := run("set-option", "-p", "-t", paneID, AgentPaneOption, "1")
	return err
}

// newWindowArgs returns the new-window argv of NewWindow. extra goes before
// the command.
func newWindowArgs(session string, idx int, name, dir string, cmd string, envVars map[string]string, extra []string) []string {
	args := []string{"new-window", "-t", fmt.Sprintf("%s:%d", session, idx), "-n", name}
	if dir != "" {
		args = append(args, "-c", dir)
	}
	// Emit -e KEY=VALUE flags in sorted key order for determinism.
	if len(envVars) > 0 {
		keys := make([]string, 0, len(envVars))
		for k := range envVars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "-e", k+"="+envVars[k])
		}
	}
	args = append(args, extra...)
	if cmd != "" {
		args = append(args, "sh", "-c", cmd)
	}
	return args
}

// SendKeys sends key strokes to a target pane/window.
func SendKeys(target, keys string) error {
	_, err := run("send-keys", "-t", target, keys, "C-m")
	return err
}

// shellEscape wraps s in single quotes, escaping any single quotes within.
// Used for building shell one-liners passed to sh -c.
func shellEscape(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// SelectWindow selects a window by index in a session.
func SelectWindow(session string, idx int) error {
	_, err := run("select-window", "-t", fmt.Sprintf("%s:%d", session, idx))
	return err
}

// NewSessionDetached creates a new detached session with a working directory.
// Returns immediately; caller can then configure windows. It refuses a name
// outside sessionname.SessionNameSafeSet, as NewSession does.
func NewSessionDetached(name, dir string) error {
	if err := sessionname.ValidateName(name); err != nil {
		return err
	}
	args := []string{"new-session", "-ds", name}
	if dir != "" {
		args = append(args, "-c", dir)
	}
	_, err := run(args...)
	return err
}

// AttachSession attaches the current terminal to the named tmux session.
// Used when running outside of tmux. Inherits stdin/stdout/stderr so tmux
// can take over the terminal directly.
func AttachSession(name string) error {
	cmd := exec.Command(TmuxBin, "attach-session", "-t", name)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// ClosingSessionPrefix starts the name that KillSession gives a session
// before it kills the session. A random suffix follows it, so no
// agent_status row has that name.
const ClosingSessionPrefix = "prism-closing-"

// KillSession kills the tmux session with exactly the name name.
//
// It renames the session to a ClosingSessionPrefix name first. The global
// session-closed hook (`prism event tmux-session-end`) thus gets a name
// that has no agent_status row, and writes nothing. Each prism path that kills a session ends the rows of that session
// itself, or starts a new session with the same name. If the hook acted on
// the real name, it could end the row of the new session, purge a bus
// message that the path writes after the kill, or clear an instance ID that
// a later read needs (#3297). The hook acts only for a session that closes
// outside prism.
//
// Then it sets remain-on-exit off, sends SIGHUP to each pane process, and
// waits for these processes to exit, at most PaneStopTimeout (hangUpPanes,
// #3585). The session closes by itself when its last pane process exits.
// Then it kills the session, if the session still exists. tmux runs no
// pane-died hook for the panes.
//
// If the rename fails, it kills the session under its own name, with no
// SIGHUP first: the session can close by itself, and the session-closed
// hook would then get the real name. If the kill fails after the rename
// and the session still exists, it gives the session its own name again.
func KillSession(name string) error {
	closing := ClosingSessionPrefix + rand.Text()
	if _, err := run("rename-session", "-t", "="+name, closing); err != nil {
		_, killErr := run("kill-session", "-t", "="+name)
		return killErr
	}
	hangUpPanes(paneStopTimeout, closing)
	if _, err := run("kill-session", "-t", "="+closing); err != nil {
		if _, hasErr := run("has-session", "-t", "="+closing); hasErr != nil {
			return nil
		}
		_, _ = run("rename-session", "-t", "="+closing, name)
		return err
	}
	return nil
}

// KillServer kills the tmux server. Before the kill, it gives each session a
// ClosingSessionPrefix name, and stops the pane processes of each session
// that it renamed, as KillSession does. The waits of all the panes run at
// the same time, so the kill waits PaneStopTimeout at most. When the last
// session closes by itself, the server exits by itself, and KillServer
// reports success.
//
// A session that it cannot rename, or that starts after its list, gets no
// SIGHUP, and stops at kill-server. It must not close by itself under its
// real name while the server still answers: the session-closed hook would
// then end its rows, and `prism restart` would not restore it (#3297).
func KillServer() error {
	out, err := run("list-sessions", "-F", "#{session_name}")
	if err != nil {
		_, killErr := run("kill-server")
		return killErr
	}
	var renamed []string
	for _, name := range strings.Split(out, "\n") {
		if name = strings.TrimSpace(name); name != "" {
			closing := ClosingSessionPrefix + rand.Text()
			if _, err := run("rename-session", "-t", "="+name, closing); err == nil {
				renamed = append(renamed, closing)
			}
		}
	}
	hangUpPanes(paneStopTimeout, renamed...)
	if _, err := run("kill-server"); err != nil {
		if _, infoErr := run("info"); infoErr != nil {
			return nil
		}
		return err
	}
	return nil
}

// PanePIDs returns the PID of the process of each pane of the session name.
func PanePIDs(name string) ([]int, error) {
	out, err := run("list-panes", "-s", "-t", "="+name, "-F", "#{pane_pid}")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, f := range strings.Fields(out) {
		if pid, err := strconv.Atoi(f); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// Run executes an arbitrary tmux command and returns trimmed stdout.
// Use this for commands not covered by the typed helpers.
func Run(args ...string) (string, error) {
	return run(args...)
}

// CaptureWidth is the fixed column width used when expanding a window for
// screen capture. 220 columns is wider than most physical terminals, so the
// full agent layout is always visible.
const CaptureWidth = 220

// DefaultCaptureHeight is the number of rows the window is expanded to for a
// normal checkin. pi renders a fixed TUI (alternate screen mode — no
// scrollback), so a taller window = more conversation visible. This only takes
// full effect when no client is attached.
const DefaultCaptureHeight = 100

// CaptureResult holds the output of CapturePaneScreen.
type CaptureResult struct {
	Screen string
}

// CapturePaneScreen captures the visible screen of the agent window in the
// named session. pi uses alternate screen mode (no scrollback), so the
// only way to get more content is to make the window taller before capturing.
//
// The window is temporarily resized to CaptureWidth × height. pi reflows
// its TUI to fill the new dimensions, giving a richer capture. Use a larger
// height value to see more conversation history. Original dimensions are
// restored after capture.
func CapturePaneScreen(session string, height int) (CaptureResult, error) {
	target := session + ":agent"

	// Read current dimensions so we can restore them.
	wStr, err := run("display-message", "-t", target, "-p", "#{window_width}")
	if err != nil {
		return CaptureResult{}, fmt.Errorf("read window width: %w", err)
	}
	hStr, err := run("display-message", "-t", target, "-p", "#{window_height}")
	if err != nil {
		return CaptureResult{}, fmt.Errorf("read window height: %w", err)
	}
	var origW, origH int
	fmt.Sscan(wStr, &origW)
	fmt.Sscan(hStr, &origH)

	// Expand to capture dimensions.
	expanded := origW < CaptureWidth || origH < height
	if expanded {
		_, _ = run("resize-window", "-t", target, "-x", fmt.Sprintf("%d", CaptureWidth), "-y", fmt.Sprintf("%d", height))
		// Give the agent time to reflow its TUI to fill the new dimensions.
		time.Sleep(500 * time.Millisecond)
	}

	raw, captureErr := run("capture-pane", "-t", target, "-p")

	// Restore original dimensions regardless of capture outcome.
	// resize-window implicitly sets window-size to "manual", so we unset it
	// afterwards to restore automatic sizing (inheriting the global default).
	if expanded && origW > 0 && origH > 0 {
		_, _ = run("resize-window", "-t", target, "-x", fmt.Sprintf("%d", origW), "-y", fmt.Sprintf("%d", origH))
		_, _ = run("set-window-option", "-t", target, "-u", "window-size")
		_, _ = run("set-option", "-t", session, "-u", "window-size")
	}

	if captureErr != nil {
		return CaptureResult{}, fmt.Errorf("capture-pane: %w", captureErr)
	}
	return CaptureResult{
		Screen: cleanCaptureOutput(raw),
	}, nil
}

// cleanCaptureOutput strips tmux TUI chrome from a raw capture-pane output,
// producing clean plain text suitable for agent consumption.
func cleanCaptureOutput(raw string) string {
	lines := strings.Split(raw, "\n")
	var out []string
	for _, line := range lines {
		// Strip trailing whitespace first.
		line = strings.TrimRight(line, " \t")
		// Drop lines that are nothing but scrollbar (█) and/or whitespace.
		stripped := strings.TrimLeft(line, " \t")
		if stripped == "" || strings.Trim(stripped, "█") == "" {
			continue
		}
		// Strip leading ┃ border (pi conversation pane left edge).
		// ┃ is a 3-byte UTF-8 sequence; handle optional leading spaces.
		if idx := strings.Index(line, "┃"); idx >= 0 && strings.TrimSpace(line[:idx]) == "" {
			line = line[idx+len("┃"):]
			// Remove one optional leading space after the border.
			line = strings.TrimPrefix(line, " ")
		}
		// Truncate at the scrollbar column — everything to the right of █ is
		// sidebar content that wraps badly; the sidebar summary in the header
		// is sufficient.
		if i := strings.Index(line, "█"); i >= 0 {
			line = strings.TrimRight(line[:i], " \t")
		}
		// Skip if now empty.
		if strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// ListClients returns the names of all attached tmux clients.
func ListClients() ([]string, error) {
	out, err := run("list-clients", "-F", "#{client_name}")
	if err != nil {
		return nil, err
	}
	var clients []string
	for _, c := range strings.Split(out, "\n") {
		c = strings.TrimSpace(c)
		if c != "" {
			clients = append(clients, c)
		}
	}
	return clients, nil
}

// clientWidth returns the terminal width of the named client in columns.
func clientWidth(client string) int {
	out, err := run("display-message", "-t", client, "-p", "#{client_width}")
	if err != nil {
		return 80
	}
	w := 0
	fmt.Sscan(out, &w)
	if w <= 0 {
		return 80
	}
	return w
}

// DisplayMessage sends a styled, full-width message to the named client's
// status bar for the given duration (milliseconds).
// style is a tmux format string like "#[fg=colour,bg=colour]" that will be
// prepended to the visible text. The message is padded to fill the client
// width so the background colour spans the whole bar.
func DisplayMessage(client, style, text string, durationMs int) error {
	width := clientWidth(client)
	// style bytes are invisible — pad total string length by len(style) extra
	// so that the visible portion fills the bar.
	total := width + len(style)
	padded := fmt.Sprintf("%-*s", total, style+text)
	_, err := run("display-message", "-c", client, "-d", fmt.Sprintf("%d", durationMs), padded)
	return err
}

// SetWindowOption sets a window option on the given window target.
func SetWindowOption(target, option, value string) error {
	_, err := run("set-window-option", "-t", target, option, value)
	return err
}

// UnsetWindowOption unsets a window option on the given window target,
// reverting it to the global default.
func UnsetWindowOption(target, option string) error {
	_, err := run("set-window-option", "-t", target, "-u", option)
	return err
}

// GetWindowOption returns the value of a window option on the given target.
func GetWindowOption(target, option string) (string, error) {
	return run("show-window-options", "-t", target, "-v", option)
}

// SetGlobalOption sets a global tmux server option.
func SetGlobalOption(option, value string) error {
	_, err := run("set-option", "-g", option, value)
	return err
}

// UnsetGlobalOption unsets a global tmux server option.
func UnsetGlobalOption(option string) error {
	_, err := run("set-option", "-gu", option)
	return err
}

// GetGlobalOption returns the value of a global tmux server option.
func GetGlobalOption(option string) (string, error) {
	return run("show-option", "-gv", option)
}

// WindowID returns the window ID for the given pane.
func WindowID(pane string) (string, error) {
	return run("display-message", "-t", pane, "-p", "#{window_id}")
}

// SessionNameOf returns the session name for the given window target.
func SessionNameOf(target string) (string, error) {
	return run("display-message", "-t", target, "-p", "#{session_name}")
}

// ListWindows returns raw "name|path" lines for all windows in a session.
func ListWindows(session string) (string, error) {
	return run("list-windows", "-t", session, "-F", "#{window_name}|#{pane_current_path}")
}

// SelectAgentWindow selects the agent window in a session.
func SelectAgentWindow(session string) error {
	out, err := run("list-windows", "-t", session, "-F", "#{window_index}|#{window_name}")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(line, "|", 2)
		if len(parts) == 2 && parts[1] == "agent" {
			_, err = run("select-window", "-t", session+":"+parts[0])
			return err
		}
	}
	return nil
}
