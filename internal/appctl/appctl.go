// Package appctl stops and restarts the Claude Desktop application around
// a sync, so Desktop isn't holding a session file open (or writing one) at
// the same moment claude-sync pushes or pulls it.
package appctl

import (
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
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

func realRunner(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

func realLauncher(path string, args []string, env []string) error {
	cmd := exec.Command(path, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	return cmd.Start()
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
	return stop(realRunner, sleepReal, processName)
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

func stop(run CommandRunner, sleep func(time.Duration), processName string) (*Handle, error) {
	if processName == "" {
		processName = defaultProcessName(runtime.GOOS)
	}

	switch runtime.GOOS {
	case "darwin":
		return stopDarwin(run, sleep, processName)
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

func stopDarwin(run CommandRunner, sleep func(time.Duration), name string) (*Handle, error) {
	pids, err := livePIDs(run, name)
	if err != nil {
		return nil, err
	}
	if len(pids) == 0 {
		return &Handle{running: false}, nil
	}

	// Graceful quit first, so Desktop closes its session files cleanly
	// rather than being cut off mid-write.
	_, _ = run("osascript", "-e", fmt.Sprintf(`tell application "%s" to quit`, name))

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := livePIDs(run, name)
		return len(p) == 0, err
	})
	if !exited {
		_, _ = run("pkill", "-9", "-x", name)
		remaining, err := livePIDs(run, name)
		if err != nil {
			return nil, err
		}
		if len(remaining) > 0 {
			return nil, fmt.Errorf("%s is still running after a force-kill attempt", name)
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
	out, err := run("ps", "-eo", "pid,stat,comm")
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
		if comm != name || strings.ContainsRune(stat, 'Z') {
			continue
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

// --- windows ---

func stopWindows(run CommandRunner, sleep func(time.Duration), name string) (*Handle, error) {
	exePath, err := windowsProcessPath(run, name)
	if err != nil {
		return nil, err
	}
	if exePath == "" {
		return &Handle{running: false}, nil
	}

	_, _ = run("taskkill", "/IM", name+".exe")

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := windowsProcessPath(run, name)
		return p == "", err
	})
	if !exited {
		_, _ = run("taskkill", "/IM", name+".exe", "/F", "/T")
		stillPath, err := windowsProcessPath(run, name)
		if err != nil {
			return nil, err
		}
		if stillPath != "" {
			return nil, fmt.Errorf("%s.exe is still running after a force-kill attempt", name)
		}
	}

	return &Handle{running: true, processName: name, exePath: exePath}, nil
}

func startWindows(run CommandRunner, h *Handle) error {
	if h.exePath == "" {
		return fmt.Errorf("no executable path captured for %s, cannot relaunch", h.processName)
	}
	psCmd := fmt.Sprintf("Start-Process -FilePath '%s'", strings.ReplaceAll(h.exePath, "'", "''"))
	_, err := run("powershell", "-NoProfile", "-NonInteractive", "-Command", psCmd)
	return err
}

// windowsProcessPath returns the executable path of the first running
// process named name (no ".exe" suffix), or "" if none is running.
func windowsProcessPath(run CommandRunner, name string) (string, error) {
	psCmd := fmt.Sprintf(
		"(Get-Process -Name '%s' -ErrorAction SilentlyContinue | Select-Object -First 1 -ExpandProperty Path)",
		strings.ReplaceAll(name, "'", "''"),
	)
	out, err := run("powershell", "-NoProfile", "-NonInteractive", "-Command", psCmd)
	if err != nil {
		return "", fmt.Errorf("checking for running %s: %w", name, err)
	}
	return strings.TrimSpace(string(out)), nil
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
	args := procArgs(run, pids[0])
	env := procEnviron(run, pids[0])

	_, _ = run("pkill", "-TERM", "-x", name)

	exited := waitForExit(sleep, func() (bool, error) {
		p, err := livePIDs(run, name)
		return len(p) == 0, err
	})
	if !exited {
		_, _ = run("pkill", "-9", "-x", name)
		remaining, err := livePIDs(run, name)
		if err != nil {
			return nil, err
		}
		if len(remaining) > 0 {
			return nil, fmt.Errorf("%s is still running after a force-kill attempt", name)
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
	out, err := run("sh", "-c", fmt.Sprintf("tr '\\0' '\\n' < /proc/%s/%s", pid, field))
	if err != nil {
		return nil
	}
	lines := strings.Split(string(out), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
