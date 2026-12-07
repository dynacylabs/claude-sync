package appctl

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// psLine formats one row the way `ps -eo pid,stat,comm` would.
func psLine(pid, stat, comm string) string {
	return fmt.Sprintf("%s %s %s", pid, stat, comm)
}

type call struct {
	name string
	args []string
}

// fakeRunner replays pre-programmed outputs/errors per command name, in
// call order, so tests can simulate a process disappearing after a few
// polls without spawning anything real.
type fakeRunner struct {
	calls     []call
	responses map[string][][]byte
	errs      map[string][]error
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{responses: map[string][][]byte{}, errs: map[string][]error{}}
}

func (f *fakeRunner) queue(name string, out []byte, err error) {
	f.responses[name] = append(f.responses[name], out)
	f.errs[name] = append(f.errs[name], err)
}

func (f *fakeRunner) run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, call{name, args})
	var out []byte
	if q := f.responses[name]; len(q) > 0 {
		out = q[0]
		f.responses[name] = q[1:]
	}
	var err error
	if q := f.errs[name]; len(q) > 0 {
		err = q[0]
		f.errs[name] = q[1:]
	}
	return out, err
}

func (f *fakeRunner) countCalls(name string) int {
	n := 0
	for _, c := range f.calls {
		if c.name == name {
			n++
		}
	}
	return n
}

func noSleep(time.Duration) {}

// withSinglePoll shrinks maxPolls to 1 for the duration of a test, so a
// "still running" response given to waitForExit causes it to give up
// (and move on to a force-kill) after exactly one check, instead of the
// ~32 checks production waits through.
func withSinglePoll(t *testing.T) {
	old := maxPolls
	maxPolls = 1
	t.Cleanup(func() { maxPolls = old })
}

// --- darwin ---

func TestStopDarwin_NotRunning(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(""), nil)

	h, err := stopDarwin(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.running {
		t.Fatalf("expected running=false")
	}
	if f.countCalls("osascript") != 0 {
		t.Fatalf("should not attempt quit when Desktop isn't running")
	}
}

func TestStopDarwin_GracefulQuitSucceeds(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // initial check: running
	f.queue("osascript", nil, nil)                            // quit
	f.queue("ps", []byte(""), nil)                            // poll: exited

	h, err := stopDarwin(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true (Desktop was running before Stop)")
	}
	if f.countCalls("pkill") != 0 {
		t.Fatalf("should not force-kill after a clean graceful quit")
	}
}

func TestStopDarwin_ForceKillNeeded(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // initial check: running
	f.queue("osascript", nil, nil)                            // quit (ignored by app)
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // poll: still running -> grace period expires
	f.queue("pkill", nil, nil)                                // force kill
	f.queue("ps", []byte(""), nil)                            // verify: gone

	h, err := stopDarwin(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
	if f.countCalls("pkill") != 1 {
		t.Fatalf("expected exactly one force-kill attempt, got %d", f.countCalls("pkill"))
	}
}

func TestStopDarwin_StillRunningAfterForceKill(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // initial: running
	f.queue("osascript", nil, nil)
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // poll: still running
	f.queue("pkill", nil, nil)
	f.queue("ps", []byte(psLine("123", "Sl", "Claude")), nil) // verify: still running

	_, err := stopDarwin(f.run, noSleep, "Claude")
	if err == nil {
		t.Fatalf("expected an error when Desktop survives a force-kill")
	}
}

func TestStopDarwin_PsErrorPropagates(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", nil, fmt.Errorf("ps: command not found"))

	_, err := stopDarwin(f.run, noSleep, "Claude")
	if err == nil {
		t.Fatalf("expected an error to propagate when ps itself fails")
	}
}

// TestStopDarwin_IgnoresZombiesAfterForceKill reproduces the real bug found
// testing on jumpbox: a zombie (state Z) keeps matching by name forever
// since nothing reaps it, so after the live process is genuinely
// force-killed, a naive name match still finds the zombie and wrongly
// reports Desktop as still running.
func TestStopDarwin_IgnoresZombiesAfterForceKill(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	live := psLine("1", "Sl", "Claude")
	zombie := psLine("2", "Z", "Claude")
	f.queue("ps", []byte(live+"\n"+zombie), nil) // initial: live + a stray zombie
	f.queue("osascript", nil, nil)
	f.queue("ps", []byte(live+"\n"+zombie), nil) // poll: live one hasn't exited yet
	f.queue("pkill", nil, nil)                   // force kill
	f.queue("ps", []byte(zombie), nil)           // verify: live one is gone, zombie lingers forever

	h, err := stopDarwin(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: a lingering zombie should not count as still running: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
}

func TestStartDarwin(t *testing.T) {
	f := newFakeRunner()
	h := &Handle{running: true, processName: "Claude"}

	if err := startDarwin(f.run, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.calls) != 1 || f.calls[0].name != "open" {
		t.Fatalf("expected a single 'open' call, got %v", f.calls)
	}
	if got := strings.Join(f.calls[0].args, " "); got != "-a Claude" {
		t.Fatalf("unexpected args: %q", got)
	}
}

// --- windows ---

func TestStopWindows_NotRunning(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(""), nil)

	h, err := stopWindows(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.running {
		t.Fatalf("expected running=false")
	}
	if f.countCalls("taskkill") != 0 {
		t.Fatalf("should not attempt taskkill when Desktop isn't running")
	}
}

func TestStopWindows_GracefulQuitSucceeds(t *testing.T) {
	f := newFakeRunner()
	f.queue("powershell", []byte(`C:\Program Files\Claude\Claude.exe`), nil) // initial check
	f.queue("taskkill", nil, nil)                                            // graceful
	f.queue("powershell", []byte(""), nil)                                   // poll: exited

	h, err := stopWindows(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running || h.exePath == "" {
		t.Fatalf("expected running=true with a captured exe path, got %+v", h)
	}
	if f.countCalls("taskkill") != 1 {
		t.Fatalf("should not force-kill after a clean graceful quit")
	}
}

func TestStopWindows_ForceKillNeeded(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	exe := `C:\Program Files\Claude\Claude.exe`
	f.queue("powershell", []byte(exe), nil) // initial
	f.queue("taskkill", nil, nil)           // graceful
	f.queue("powershell", []byte(exe), nil) // poll: still running
	f.queue("taskkill", nil, nil)           // force
	f.queue("powershell", []byte(""), nil)  // verify: gone

	h, err := stopWindows(f.run, noSleep, "Claude")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.exePath != exe {
		t.Fatalf("exePath = %q, want %q", h.exePath, exe)
	}
	if f.countCalls("taskkill") != 2 {
		t.Fatalf("expected a graceful then a forced taskkill, got %d calls", f.countCalls("taskkill"))
	}
	lastArgs := f.calls[len(f.calls)-2].args // last taskkill call (verify poll is last overall)
	if !strings.Contains(strings.Join(lastArgs, " "), "/F") {
		t.Fatalf("second taskkill should be forceful, got args %v", lastArgs)
	}
}

func TestStartWindows_NoExePath(t *testing.T) {
	h := &Handle{running: true, processName: "Claude"}
	if err := startWindows(nil, h); err == nil {
		t.Fatalf("expected an error when no exe path was captured")
	}
}

func TestStartWindows(t *testing.T) {
	f := newFakeRunner()
	h := &Handle{running: true, processName: "Claude", exePath: `C:\Program Files\Claude\Claude.exe`}

	if err := startWindows(f.run, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(f.calls) != 1 || f.calls[0].name != "powershell" {
		t.Fatalf("expected a single 'powershell' call, got %v", f.calls)
	}
	joined := strings.Join(f.calls[0].args, " ")
	if !strings.Contains(joined, "Start-Process") || !strings.Contains(joined, h.exePath) {
		t.Fatalf("unexpected powershell args: %q", joined)
	}
}

// --- linux ---

func TestStopLinux_NotRunning(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(""), nil)

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.running {
		t.Fatalf("expected running=false")
	}
	if f.countCalls("pkill") != 0 {
		t.Fatalf("should not attempt pkill when Desktop isn't running")
	}
}

func TestStopLinux_GracefulQuitSucceeds(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil) // initial
	f.queue("readlink", []byte("/usr/bin/claude-desktop\n"), nil)
	f.queue("sh", []byte("claude-desktop\n--no-sandbox\n"), nil) // cmdline
	f.queue("sh", []byte("DISPLAY=:1\nHOME=/home/user\n"), nil)  // environ
	f.queue("pkill", nil, nil)                                   // SIGTERM
	f.queue("ps", []byte(""), nil)                               // poll: exited

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running || h.exePath != "/usr/bin/claude-desktop" {
		t.Fatalf("unexpected handle: %+v", h)
	}
	if got := strings.Join(h.args, ","); got != "--no-sandbox" {
		t.Fatalf("args = %q, want [--no-sandbox]", got)
	}
	if got := strings.Join(h.env, ","); got != "DISPLAY=:1,HOME=/home/user" {
		t.Fatalf("env = %q, want [DISPLAY=:1 HOME=/home/user]", got)
	}
	if f.countCalls("pkill") != 1 {
		t.Fatalf("should not force-kill after a clean graceful quit")
	}
}

// TestStopLinux_FallsBackToParentEnvWhenScrubbed reproduces the second bug
// found live on jumpbox, after the args/env capture was added: Chromium
// (which claude-desktop-unofficial is built on) scrubs its own envp after
// startup for security, so /proc/<pid>/environ for the live Electron
// process reads back as all-NUL - a list of empty lines once split, not an
// error. Capturing that gave Start an "environment" with no real
// variables, so DISPLAY was still missing on relaunch even with the fix in
// place. The parent process (the wrapper script that launched it) doesn't
// scrub its own environment, so procEnviron must fall back to it.
func TestStopLinux_FallsBackToParentEnvWhenScrubbed(t *testing.T) {
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("8450", "Sl", "claude-desktop")), nil) // initial
	f.queue("readlink", []byte("/usr/lib/claude-desktop-unofficial/claude-desktop\n"), nil)
	f.queue("sh", []byte("claude-desktop\n--no-sandbox\n"), nil)                                 // cmdline
	f.queue("sh", []byte("\n\n\n"), nil)                                                         // environ: scrubbed, all blank
	f.queue("ps", []byte("8351\n"), nil)                                                         // ppid lookup
	f.queue("sh", []byte("DISPLAY=:1.0\nDBUS_SESSION_BUS_ADDRESS=unix:path=/tmp/dbus-x\n"), nil) // parent's environ
	f.queue("pkill", nil, nil)                                                                   // SIGTERM
	f.queue("ps", []byte(""), nil)                                                               // poll: exited

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := strings.Join(h.env, ","); got != "DISPLAY=:1.0,DBUS_SESSION_BUS_ADDRESS=unix:path=/tmp/dbus-x" {
		t.Fatalf("env = %q, want the parent's environment since the live process's own was scrubbed", got)
	}
}

func TestStopLinux_ForceKillNeeded(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil)
	f.queue("readlink", []byte("/usr/bin/claude-desktop\n"), nil)
	f.queue("sh", []byte("claude-desktop\n"), nil)                    // cmdline
	f.queue("sh", []byte("DISPLAY=:1\n"), nil)                        // environ
	f.queue("pkill", nil, nil)                                        // SIGTERM
	f.queue("ps", []byte(psLine("456", "Sl", "claude-desktop")), nil) // poll: still running
	f.queue("pkill", nil, nil)                                        // SIGKILL
	f.queue("ps", []byte(""), nil)                                    // verify: gone

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
	if f.countCalls("pkill") != 2 {
		t.Fatalf("expected SIGTERM then SIGKILL, got %d pkill calls", f.countCalls("pkill"))
	}
}

// TestStopLinux_IgnoresZombiesAfterForceKill reproduces the exact scenario
// hit testing on jumpbox: claude-desktop-unofficial (an Electron app) left
// several zombie helper processes behind from earlier runs. A naive
// `pgrep -x claude-desktop` matches those zombies forever, so even after
// the real, live instance was successfully SIGKILLed, the old code
// reported "still running after a force-kill attempt" - a false positive
// that left Stop returning an error and Start never relaunching Desktop.
func TestStopLinux_IgnoresZombiesAfterForceKill(t *testing.T) {
	withSinglePoll(t)
	f := newFakeRunner()
	live := psLine("5525", "Sl", "claude-desktop")
	zombie := psLine("1811", "Z", "claude-desktop")
	f.queue("ps", []byte(live+"\n"+zombie), nil) // initial: live + stray zombies from earlier runs
	f.queue("readlink", []byte("/usr/lib/claude-desktop-unofficial/claude-desktop\n"), nil)
	f.queue("sh", []byte("claude-desktop\n"), nil) // cmdline
	f.queue("sh", []byte("DISPLAY=:1\n"), nil)     // environ
	f.queue("pkill", nil, nil)                     // SIGTERM
	f.queue("ps", []byte(live+"\n"+zombie), nil)   // poll: live one hasn't exited yet
	f.queue("pkill", nil, nil)                     // SIGKILL
	f.queue("ps", []byte(zombie), nil)             // verify: live one is dead, zombie lingers forever

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: a lingering zombie should not count as still running: %v", err)
	}
	if !h.running {
		t.Fatalf("expected running=true")
	}
}

// TestStopLinux_PicksLivePIDNotZombieForExePath guards the other half of
// the same bug: the PID used to resolve /proc/<pid>/exe for relaunching
// must be a live process, not a zombie that happens to sort first (a
// zombie's /proc/<pid>/exe is gone, so readlink on it would silently
// return "" and break Start).
func TestStopLinux_PicksLivePIDNotZombieForExePath(t *testing.T) {
	zombie := psLine("1", "Z", "claude-desktop") // listed before the live one
	live := psLine("5525", "Sl", "claude-desktop")
	f := newFakeRunner()
	f.queue("ps", []byte(zombie+"\n"+live), nil)
	f.queue("readlink", []byte("/usr/lib/claude-desktop-unofficial/claude-desktop\n"), nil)
	f.queue("sh", []byte("claude-desktop\n"), nil)
	f.queue("sh", []byte("DISPLAY=:1\n"), nil)
	f.queue("pkill", nil, nil)
	f.queue("ps", []byte(""), nil)

	h, err := stopLinux(f.run, noSleep, "claude-desktop")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	readlinkArgs := strings.Join(f.calls[1].args, " ")
	if !strings.Contains(readlinkArgs, "/5525/") {
		t.Fatalf("expected readlink to target the live PID 5525, got args %q", readlinkArgs)
	}
	if h.exePath == "" {
		t.Fatalf("expected a resolved exe path")
	}
}

func TestStartLinux_NoExePath(t *testing.T) {
	h := &Handle{running: true, processName: "claude-desktop"}
	if err := startLinux(nil, h); err == nil {
		t.Fatalf("expected an error when no exe path was captured")
	}
}

func TestStartLinux(t *testing.T) {
	h := &Handle{running: true, processName: "claude-desktop", exePath: "/usr/bin/claude-desktop"}
	var launched string
	launch := func(path string, args []string, env []string) error {
		launched = path
		if len(args) != 0 {
			t.Fatalf("expected no args, got %v", args)
		}
		return nil
	}

	if err := startLinux(launch, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if launched != h.exePath {
		t.Fatalf("launched %q, want %q", launched, h.exePath)
	}
}

// TestStartLinux_ReplaysCapturedArgsAndEnv guards the fix for the bug found
// live on jumpbox: relaunching with the bare resolved exe path and
// claude-sync's own environment failed instantly (missing DISPLAY, missing
// the sandbox flags the app's launcher script builds dynamically), even
// though the kill itself succeeded. Start must replay what Stop captured
// from the live process, not launch bare.
func TestStartLinux_ReplaysCapturedArgsAndEnv(t *testing.T) {
	h := &Handle{
		running:     true,
		processName: "claude-desktop",
		exePath:     "/usr/lib/claude-desktop-unofficial/claude-desktop",
		args:        []string{"--no-sandbox", "--disable-gpu"},
		env:         []string{"DISPLAY=:1", "HOME=/home/user"},
	}
	var gotPath string
	var gotArgs, gotEnv []string
	launch := func(path string, args []string, env []string) error {
		gotPath, gotArgs, gotEnv = path, args, env
		return nil
	}

	if err := startLinux(launch, h); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotPath != h.exePath {
		t.Fatalf("path = %q, want %q", gotPath, h.exePath)
	}
	if strings.Join(gotArgs, ",") != "--no-sandbox,--disable-gpu" {
		t.Fatalf("args = %v, want the captured args replayed exactly", gotArgs)
	}
	if strings.Join(gotEnv, ",") != "DISPLAY=:1,HOME=/home/user" {
		t.Fatalf("env = %v, want the captured env replayed exactly", gotEnv)
	}
}

// --- Handle.Start no-op guard ---

func TestHandleStart_NilOrNotRunningIsNoop(t *testing.T) {
	var nilHandle *Handle
	if err := nilHandle.Start(); err != nil {
		t.Fatalf("nil handle: unexpected error: %v", err)
	}

	notRunning := &Handle{running: false}
	if err := notRunning.Start(); err != nil {
		t.Fatalf("not-running handle: unexpected error: %v", err)
	}
}
