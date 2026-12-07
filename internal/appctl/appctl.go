// Package appctl stops and restarts the Claude Desktop application around
// a sync, so Desktop isn't holding a session file open (or writing one) at
// the same moment claude-sync pushes or pulls it.
package appctl

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// defaultProcessName is the exact process name claude-sync looks for on
// each OS, used when no override is configured. Matching is always exact,
// never substring/prefix, so this never touches an unrelated process whose
// name happens to start with "claude" - the claude-sync CLI itself or the
// Claude Code CLI included.
func defaultProcessName(goos string) string {
	switch goos {
	case "darwin":
		return "Claude"
	case "windows":
		return "Claude" // Get-Process takes the bare name; taskkill gets ".exe" appended where needed.
	default:
		return "claude-desktop"
	}
}

// CommandRunner runs an external command to completion and returns its
// combined stdout+stderr. It exists so tests can stub out real process
// control.
type CommandRunner func(name string, args ...string) ([]byte, error)

// Launcher starts a command without waiting for it to exit - used only for
// the Linux relaunch path, which execs the captured binary directly rather
// than handing off to an OS "open this app" helper. env replaces the
// child's environment entirely when non-empty, so a GUI app that depends
// on session state it can't rediscover on its own - DISPLAY, WAYLAND_DISPLAY,
// DBUS_SESSION_BUS_ADDRESS - gets back the environment it actually had
// instead of whatever claude-sync itself happened to be running under
// (e.g. a plain, non-graphical SSH session).
type Launcher func(path string, args []string, env []string) error

// TimeoutRunner is CommandRunner's bounded counterpart: it kills the command
// if it hasn't finished within timeout instead of waiting indefinitely.
// Used for the one external call (macOS's osascript "quit" Apple Event)
// that can itself block far longer than this package's own grace period if
// the target app is unresponsive - its own default Apple Event timeout is
// much longer than ours.
type TimeoutRunner func(timeout time.Duration, name string, args ...string) ([]byte, error)

func realRunner(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

func realTimeoutRunner(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func realLauncher(path string, args []string, env []string) error {
	cmd := exec.Command(path, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	return cmd.Start()
}

// runPowerShell runs script via powershell's -EncodedCommand instead of
// -Command with the script text as a literal argument. -Command requires
// the script to survive two independent layers of quoting/escaping intact
// - Go's own Windows command-line argument encoding, then PowerShell's own
// -Command argument parsing - and a script with nested quotes, backticks
// or $ sigils (all of which these scripts need) can come out mangled, or
// make powershell.exe exit nonzero with no output at all. Base64-encoding
// the script as -EncodedCommand sidesteps both layers entirely: the actual
// command-line argument is just [A-Za-z0-9+/=], immune to any shell or
// argv escaping rule.
func runPowerShell(run CommandRunner, script string) ([]byte, error) {
	// powershell.exe -Command/-EncodedCommand exits nonzero whenever $? is
	// false at the end, and a non-terminating error sets $? to false even
	// when -ErrorAction SilentlyContinue suppressed it from being shown -
	// so Get-Process finding no match (the ordinary, expected "Desktop
	// isn't running" case) by itself makes powershell.exe report failure,
	// confirmed live against a real machine with Desktop closed. The
	// try/catch distinguishes that from an actual terminating error (a
	// genuine failure), which still exits 1.
	//
	// $ProgressPreference: under -NonInteractive there's no host to render
	// a progress bar, and on at least one real machine a module needing
	// one for "Preparing modules for first use" (triggered by
	// Get-Item/Get-Process, every run, not just the first) wrote a
	// progress record anyway - serialized to the error stream as CLIXML
	// with no interactive host to receive it, which also manifested as
	// powershell.exe exiting 1. Silencing progress output avoids that
	// entirely, on top of (not instead of) the try/catch above.
	script = fmt.Sprintf(`$ProgressPreference = 'SilentlyContinue'; try { %s } catch { exit 1 }; exit 0`, script)
	return run("powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShellCommand(script))
}

func encodePowerShellCommand(script string) string {
	u16 := utf16.Encode([]rune(script))
	buf := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], v)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

const (
	gracePeriod  = 8 * time.Second
	pollInterval = 250 * time.Millisecond
)

// maxPolls bounds waitForExit by iteration count rather than wall clock, so
// it behaves identically in production (roughly gracePeriod worth of
// polling) while tests can shrink it to make the "gave up waiting" path
// deterministic and instant.
var maxPolls = int(gracePeriod / pollInterval)

// Handle identifies a Claude Desktop instance Stop just shut down, so Start
// can bring back the same instance. A Handle for which Desktop was never
// running makes Start a no-op.
type Handle struct {
	running     bool
	processName string
	exePath     string   // resolved relaunch path; used on windows/linux, not darwin
	args        []string // linux only: the live process's own argv[1:], captured so Start replays it faithfully
	env         []string // linux only: the live process's own environment, captured for the same reason
}

// Stop shuts down any running Claude Desktop process: gracefully first,
// then forcefully if it hasn't exited within a few seconds. processName
// overrides the per-OS default when non-empty (set via
// config's desktop_process_name). If Desktop was not running, Stop is a
// no-op, not an error.
func Stop(processName string) (*Handle, error) {
	return stop(realRunner, realTimeoutRunner, sleepReal, processName)
}

// Start relaunches Claude Desktop using what Stop captured. Calling Start
// on a nil Handle, or one for which Desktop wasn't running, does nothing.
func (h *Handle) Start() error {
	if h == nil || !h.running {
		return nil
	}
	return start(realRunner, realLauncher, h)
}

func sleepReal(d time.Duration) { time.Sleep(d) }

func stop(run CommandRunner, runBounded TimeoutRunner, sleep func(time.Duration), processName string) (*Handle, error) {
	if processName == "" {
		processName = defaultProcessName(runtime.GOOS)
	}

	switch runtime.GOOS {
	case "darwin":
		return stopDarwin(run, runBounded, sleep, processName)
	case "windows":
		return stopWindows(run, sleep, processName)
	default:
		return stopLinux(run, sleep, processName)
	}
}

func start(run CommandRunner, launch Launcher, h *Handle) error {
	switch runtime.GOOS {
	case "darwin":
		return startDarwin(run, h)
	case "windows":
		return startWindows(run, h)
	default:
		return startLinux(launch, h)
	}
}

// waitForExit polls isGone (which should return true once the process is
// no longer found) up to maxPolls times, sleeping pollInterval between
// attempts. Returns true if the process exited within the window.
func waitForExit(sleep func(time.Duration), isGone func() (bool, error)) bool {
	for i := 0; i < maxPolls; i++ {
		gone, err := isGone()
		if err == nil && gone {
			return true
		}
		if i < maxPolls-1 {
			sleep(pollInterval)
		}
	}
	return false
}

// --- darwin ---

func stopDarwin(run CommandRunner, runBounded TimeoutRunner, sleep func(time.Duration), name string) (*Handle, error) {
	pids, err := livePIDs(run, name)
	if err != nil {
		return nil, err
	}
	if len(pids) == 0 {
		return &Handle{running: false}, nil
	}

	// Graceful quit first, so Desktop closes its session files cleanly
	// rather than being cut off mid-write. Bounded by gracePeriod: an Apple
	// Event to an unresponsive app can itself block far longer than that
	// (its own default timeout is much longer than ours), which would
	// otherwise starve the polling/force-kill fallback below of the
	// ~gracePeriod it's promised to run within.
	_, _ = runBounded(gracePeriod, "osascript", "-e", fmt.Sprintf(`tell application "%s" to quit`, name))

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := livePIDs(run, name)
		return len(p) == 0, err
	})
	if !exited {
		remaining, err := livePIDs(run, name)
		if err != nil {
			return nil, err
		}
		if len(remaining) > 0 {
			// Signal the exact PIDs already identified by name+state,
			// never pkill/pgrep's own name matching: -x only requires a
			// full-string match, it doesn't escape regex metacharacters
			// in name, so a configured override like "claude.desktop"
			// would also match an unrelated "claudeXdesktop" process.
			_, _ = run("kill", append([]string{"-9"}, remaining...)...)
			remaining, err = livePIDs(run, name)
			if err != nil {
				return nil, err
			}
			if len(remaining) > 0 {
				return nil, fmt.Errorf("%s is still running after a force-kill attempt", name)
			}
		}
	}

	return &Handle{running: true, processName: name}, nil
}

func startDarwin(run CommandRunner, h *Handle) error {
	_, err := run("open", "-a", h.processName)
	return err
}

// livePIDs returns the PIDs of every process exactly named name, excluding
// zombies. A zombie (state Z) keeps matching by name forever - until its
// parent reaps it, which some Electron builds never get around to for
// short-lived helper processes - even though it's already dead and can't
// be signaled or relaunched. Without this filter, one stray zombie makes
// Stop wrongly conclude Desktop never exited even after a successful kill.
func livePIDs(run CommandRunner, name string) ([]string, error) {
	// -ww: don't truncate the comm column to terminal width. On Linux comm
	// is already the bare process name (and typically short), but on macOS
	// ps reports comm as the full executable path (e.g.
	// "/Applications/Claude.app/Contents/MacOS/Claude"), which -ww keeps
	// intact so the basename comparison below sees the whole thing.
	out, err := run("ps", "-eo", "pid,stat,comm", "-ww")
	if err != nil {
		return nil, fmt.Errorf("checking for running %s: %w", name, err)
	}
	var pids []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, stat, comm := fields[0], fields[1], fields[2]
		// filepath.Base is a no-op on an already-bare name (the common
		// Linux case), so this is safe unconditionally rather than
		// branching on GOOS.
		if filepath.Base(comm) != name || strings.ContainsRune(stat, 'Z') {
			continue
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

// --- windows ---

func stopWindows(run CommandRunner, sleep func(time.Duration), name string) (*Handle, error) {
	procs, err := windowsDesktopProcesses(run, name)
	if err != nil {
		return nil, err
	}
	if len(procs) == 0 {
		return &Handle{running: false}, nil
	}
	exePath := procs[0].path
	if exePath == "" {
		// Without a relaunch path there's no way for Start to bring the
		// app back - refuse to stop it rather than leave the user without
		// their app even after a successful sync.
		return nil, fmt.Errorf("could not determine the relaunch path for %s, refusing to stop it", name)
	}

	_, _ = run("taskkill", windowsKillArgs(procs)...)

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := windowsDesktopProcesses(run, name)
		return len(p) == 0, err
	})
	if !exited {
		remaining, err := windowsDesktopProcesses(run, name)
		if err != nil {
			return nil, err
		}
		if len(remaining) > 0 {
			_, _ = run("taskkill", append(windowsKillArgs(remaining), "/F", "/T")...)
			remaining, err = windowsDesktopProcesses(run, name)
			if err != nil {
				return nil, err
			}
			if len(remaining) > 0 {
				return nil, fmt.Errorf("%s.exe is still running after a force-kill attempt", name)
			}
		}
	}

	return &Handle{running: true, processName: name, exePath: exePath}, nil
}

func startWindows(run CommandRunner, h *Handle) error {
	if h.exePath == "" {
		return fmt.Errorf("no executable path captured for %s, cannot relaunch", h.processName)
	}
	psCmd := fmt.Sprintf("Start-Process -FilePath '%s'", strings.ReplaceAll(h.exePath, "'", "''"))
	_, err := runPowerShell(run, psCmd)
	return err
}

// windowsProcess identifies one running Desktop process.
type windowsProcess struct {
	pid  string
	path string
}

// windowsDesktopProcesses returns every running process named name that
// isn't the Claude Code CLI. The CLI is also named "claude" (Get-Process
// and taskkill /IM both match names case-insensitively on Windows, so the
// default "Claude" name matches it too), so matching by name alone isn't
// enough. MainWindowHandle looked like the obvious way to tell them apart
// (a CLI session in a terminal has no top-level window of its own) but
// doesn't actually work: verified live against a real Store-installed
// (MSIX) Claude Desktop, every one of its processes reports
// MainWindowHandle 0, same as the CLI - Electron and packaged-app windows
// often aren't owned the way that property expects. The executable's own
// embedded version metadata is reliable instead: Desktop's ProductName is
// "Claude", the CLI's is "Claude Code" (verified against a real install of
// each). Excluding "Claude Code" rather than requiring an exact "Claude"
// match also still works for a custom-branded Desktop build. Returning
// PIDs (rather than just a path) lets callers terminate exactly these
// verified processes via taskkill /PID, never /IM, which would still match
// by name alone and so could just as easily hit the CLI.
func windowsDesktopProcesses(run CommandRunner, name string) ([]windowsProcess, error) {
	psCmd := fmt.Sprintf(
		`Get-Process -Name '%s' -ErrorAction SilentlyContinue | Where-Object { $_.Path -and (Get-Item $_.Path -ErrorAction SilentlyContinue).VersionInfo.ProductName -ne 'Claude Code' } | ForEach-Object { "$($_.Id)`+"`t"+`$($_.Path)" }`,
		strings.ReplaceAll(name, "'", "''"),
	)
	out, err := runPowerShell(run, psCmd)
	if err != nil {
		return nil, fmt.Errorf("checking for running %s: %w", name, err)
	}
	var procs []windowsProcess
	for _, line := range strings.Split(string(out), "\n") {
		// Trim only a trailing \r (Windows line endings) - a blanket
		// TrimSpace would also strip a legitimately empty trailing Path
		// field (rare, but possible if PowerShell can't read it for a
		// protected process), making that line indistinguishable from one
		// with no tab at all.
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		pid := strings.TrimSpace(parts[0])
		if _, err := strconv.Atoi(pid); err != nil {
			continue
		}
		procs = append(procs, windowsProcess{pid: pid, path: strings.TrimRight(parts[1], "\r")})
	}
	return procs, nil
}

// windowsKillArgs builds "/PID <id>" pairs for taskkill, one per process.
func windowsKillArgs(procs []windowsProcess) []string {
	args := make([]string, 0, len(procs)*2)
	for _, p := range procs {
		args = append(args, "/PID", p.pid)
	}
	return args
}

// --- linux ---

func stopLinux(run CommandRunner, sleep func(time.Duration), name string) (*Handle, error) {
	pids, err := livePIDs(run, name)
	if err != nil {
		return nil, err
	}
	if len(pids) == 0 {
		return &Handle{running: false}, nil
	}
	exePath := readlinkExe(run, pids[0])
	if exePath == "" {
		// Without a relaunch path there's no way for Start to bring the
		// app back - refuse to stop it rather than leave the user without
		// their app even after a successful sync.
		return nil, fmt.Errorf("could not determine the relaunch path for %s, refusing to stop it", name)
	}
	args := procArgs(run, pids[0])
	env := procEnviron(run, pids[0])

	// Signal the exact PIDs already identified by name+state, never
	// pkill/pgrep's own name matching: -x only requires a full-string
	// match, it doesn't escape regex metacharacters in name, so a
	// configured override like "claude.desktop" would also match an
	// unrelated "claudeXdesktop" process.
	_, _ = run("kill", append([]string{"-TERM"}, pids...)...)

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := livePIDs(run, name)
		return len(p) == 0, err
	})
	if !exited {
		remaining, err := livePIDs(run, name)
		if err != nil {
			return nil, err
		}
		if len(remaining) > 0 {
			_, _ = run("kill", append([]string{"-9"}, remaining...)...)
			remaining, err = livePIDs(run, name)
			if err != nil {
				return nil, err
			}
			if len(remaining) > 0 {
				return nil, fmt.Errorf("%s is still running after a force-kill attempt", name)
			}
		}
	}

	return &Handle{running: true, processName: name, exePath: exePath, args: args, env: env}, nil
}

func startLinux(launch Launcher, h *Handle) error {
	if h.exePath == "" {
		return fmt.Errorf("no executable path captured for %s, cannot relaunch", h.processName)
	}
	return launch(h.exePath, h.args, h.env)
}

// readlinkExe best-effort resolves /proc/<pid>/exe. A failure here (e.g.
// permissions) just means Start won't be able to relaunch Desktop - it
// doesn't block stopping it.
func readlinkExe(run CommandRunner, pid string) string {
	if _, err := strconv.Atoi(pid); err != nil {
		return ""
	}
	out, err := run("readlink", "-f", "/proc/"+pid+"/exe")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// procArgs best-effort returns the live process's own argv[1:] from
// /proc/<pid>/cmdline, so Start relaunches it with the same flags it was
// actually running with (e.g. the sandbox/display flags an Electron
// launcher script builds dynamically) rather than bare.
func procArgs(run CommandRunner, pid string) []string {
	cmdline := readProcNulList(run, pid, "cmdline")
	if len(cmdline) <= 1 {
		return nil
	}
	return cmdline[1:]
}

// procEnviron best-effort returns a live process's own environment, so
// Start relaunches it with the session state (e.g. DISPLAY) it actually
// had, not whatever claude-sync itself happens to be running under (e.g. a
// plain SSH session). Chromium/Electron processes scrub their own envp
// after startup for security, which makes /proc/<pid>/environ read back as
// all-NUL (a list of empty lines, not an error) - so when that happens,
// fall back to the parent process, which is normally the launcher script
// that spawned it and doesn't scrub its own environment.
func procEnviron(run CommandRunner, pid string) []string {
	if env := meaningfulLines(readProcNulList(run, pid, "environ")); env != nil {
		return env
	}
	if ppid := procPPID(run, pid); ppid != "" {
		return meaningfulLines(readProcNulList(run, ppid, "environ"))
	}
	return nil
}

// meaningfulLines drops blank entries and reports nil if nothing is left,
// so a scrubbed-environ result (all blank) is indistinguishable from "no
// data" to callers deciding whether to fall back.
func meaningfulLines(lines []string) []string {
	var out []string
	for _, l := range lines {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// procPPID best-effort returns pid's parent PID, or "" if it can't be
// determined.
func procPPID(run CommandRunner, pid string) string {
	out, err := run("ps", "-o", "ppid=", "-p", pid)
	if err != nil {
		return ""
	}
	ppid := strings.TrimSpace(string(out))
	if _, err := strconv.Atoi(ppid); err != nil {
		return ""
	}
	return ppid
}

// readProcNulList best-effort reads a NUL-separated /proc/<pid>/<field>
// file (cmdline or environ) and splits it into its component strings. A
// failure here (e.g. permissions, or the process already gone) just means
// Start relaunches with less fidelity - it never blocks stopping Desktop.
func readProcNulList(run CommandRunner, pid, field string) []string {
	if _, err := strconv.Atoi(pid); err != nil {
		return nil
	}
	// Read the raw NUL-separated bytes and split only on NUL - translating
	// to newlines first (as this used to, via `tr '\0' '\n'`) would also
	// turn any literal newline already inside an argument or environment
	// value (e.g. a multi-line exported value, or a Bash function
	// definition carried in the environment) into a second split point,
	// truncating that entry.
	out, err := run("cat", "/proc/"+pid+"/"+field)
	if err != nil {
		return nil
	}
	raw := strings.TrimSuffix(string(out), "\x00")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\x00")
}
