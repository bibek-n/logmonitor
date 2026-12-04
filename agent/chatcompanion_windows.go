//go:build windows

package main

import (
	"encoding/xml"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// installChatCompanion registers this SAME running executable ("agent.exe tray") to
// autostart at logon via a per-user Registry Run key (a Windows Service can't show a tray
// icon — see chatcompanion_run.go's package comment), then launches it immediately so it's
// live without waiting for the next logon. Used to download and launch a separate
// chattray.exe companion binary; now that the chat/notifications/remote-support companion
// mode lives in this same binary (invoked via the "tray" subcommand), there's nothing to
// download or keep version-matched anymore - one binary, one update mechanism. Best-effort
// throughout: chat is a bonus feature layered on top of the main agent, so nothing here is
// allowed to fail the overall `install` command.
func installChatCompanion() {
	exePath, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning: chat companion not installed:", err)
		return
	}

	key, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.SET_VALUE)
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning: failed to register chat companion autostart:", err)
		return
	}
	defer key.Close()
	autostartCommand := trayLaunchCommandLine(exePath)
	if err := key.SetStringValue("LogMonitorChat", autostartCommand); err != nil {
		fmt.Fprintln(os.Stderr, "warning: failed to register chat companion autostart:", err)
		return
	}

	command, args := trayLaunchCommand(exePath)
	launch := exec.Command(command)
	// Set the command line verbatim: Go's own quoting of the arguments is not what
	// conhost.exe expects for the path of the program it hosts.
	launch.SysProcAttr = &syscall.SysProcAttr{CmdLine: fmt.Sprintf(`"%s" %s`, command, args)}
	_ = launch.Start()
}

// agent.exe is a console program, so starting "agent.exe tray" in an employee's session makes
// Windows open a console for it - on Windows 11 a Windows Terminal window that flashes on
// screen for about a second before the tray lets go of it (see detachConsole). Starting it
// through "conhost.exe --headless" gives it a console with no window at all, so nothing is
// drawn. Measured on a Windows 11 PC: the direct launch opened a terminal window, the
// headless one opened none and the tray came up the same.
//
// --headless needs Windows 10 1809 (build 17763) or newer; older systems keep the direct
// launch, which is what they had before.
const conhostHeadlessMinBuild = 17763

func headlessConhostPath() string {
	major, _, build := windows.RtlGetNtVersionNumbers()
	if major < 10 || build < conhostHeadlessMinBuild {
		return ""
	}
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return ""
	}
	path := filepath.Join(dir, "conhost.exe")
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// trayLaunchCommand returns the program and argument string that start the tray without a
// visible console window where the system supports it.
func trayLaunchCommand(exePath string) (command, args string) {
	if conhost := headlessConhostPath(); conhost != "" {
		return conhost, fmt.Sprintf(`--headless "%s" tray`, exePath)
	}
	return exePath, "tray"
}

func trayLaunchCommandLine(exePath string) string {
	command, args := trayLaunchCommand(exePath)
	return fmt.Sprintf(`"%s" %s`, command, args)
}

// refreshTrayAutostartCommand rewrites this user's Run key entry, when one exists, to the
// windowless launch. The entry was written once at install time and nothing else can reach
// it later: the service runs as SYSTEM and has no access to the user's registry hive. Called
// by the tray itself at startup. Never creates the entry - PCs that rely on the logon task
// alone stay that way.
func refreshTrayAutostartCommand() {
	exePath, err := os.Executable()
	if err != nil {
		return
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return
	}
	defer key.Close()
	current, _, err := key.GetStringValue("LogMonitorChat")
	if err != nil {
		return
	}
	if want := trayLaunchCommandLine(exePath); current != want {
		_ = key.SetStringValue("LogMonitorChat", want)
	}
}

const chatAutostartTaskName = "LogMonitorChatAutostart"

// A Windows named mutex, not a PID lock file - avoids any liveness-check ambiguity (a mutex
// is automatically released by the OS the instant the owning process exits or crashes, even
// on a hard kill, so there's no stale-lock-file edge case to handle). Makes it safe for
// multiple autostart mechanisms (the Registry Run key from installChatCompanion, and the
// Scheduled Task from ensureChatCompanionAutostart below) to coexist and both try to launch
// the tray without ever producing a duplicate icon.
func acquireTraySingleInstanceLock() bool {
	name, err := windows.UTF16PtrFromString(`Global\LogMonitorChatTray`)
	if err != nil {
		return true // best-effort - never block the feature over this
	}
	_, err = windows.CreateMutex(nil, false, name)
	if err == windows.ERROR_ALREADY_EXISTS {
		return false
	}
	return true
}

// ensureChatCompanionAutostart is the self-heal fix for devices enrolled before this existed
// (or before the chat companion feature existed at all): installChatCompanion() only ever
// runs once, during the original `install`/`install-unattended` command - auto-update (see
// update.go) just swaps the binary in place and restarts the service, it never re-runs that
// one-time registration. Best-effort and called on every service start (same reasoning as
// configureRestartOnFailure in service_windows.go) so already-enrolled devices fix themselves
// without needing a reinstall.
//
// Registers a persistent Scheduled Task, triggered "at log on" for ANY interactively-logging-
// on user (principal group S-1-5-4, the well-known "INTERACTIVE" group - not a specific named
// user), which is more general than installChatCompanion()'s per-user Registry Run key (that
// one only ever covered whichever single user happened to run the installer) - this covers
// every future login going forward, for every user of a shared machine. Then, since that
// trigger only fires on the *next* login (not retroactively), separately launches the tray
// once for whoever is already logged in right now.
func ensureChatCompanionAutostart() {
	exePath, err := os.Executable()
	if err != nil {
		log.Printf("chat companion self-heal skipped (non-fatal): %v", err)
		return
	}

	if err := registerChatAutostartTask(exePath); err != nil {
		log.Printf("chat companion autostart task registration failed (non-fatal): %v", err)
	}
	launchChatCompanionForActiveSessions(exePath)
}

func xmlEscape(s string) string {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		return s
	}
	return b.String()
}

// utf16LEWithBOM encodes s the way schtasks wants a task XML file. schtasks rejects a file
// that declares encoding="UTF-8" ("The task XML is malformed ... unable to switch the
// encoding"), which made every registration below fail with exit status 1 since it was
// written - the logon task was never created or refreshed by the agent. Confirmed with
// schtasks on Windows 11: the UTF-8 declaration is refused, UTF-16 with a byte order mark
// is accepted.
func utf16LEWithBOM(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, 2+len(units)*2)
	out = append(out, 0xFF, 0xFE)
	for _, u := range units {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

func registerChatAutostartTask(exePath string) error {
	taskCommand, taskArgs := trayLaunchCommand(exePath)
	taskXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <GroupId>S-1-5-4</GroupId>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>
      <Arguments>%s</Arguments>
    </Exec>
  </Actions>
</Task>
`, xmlEscape(taskCommand), xmlEscape(taskArgs))

	tmpFile, err := os.CreateTemp("", "logmonitor-chat-task-*.xml")
	if err != nil {
		return err
	}
	defer os.Remove(tmpFile.Name())
	if _, err := tmpFile.Write(utf16LEWithBOM(taskXML)); err != nil {
		tmpFile.Close()
		return err
	}
	tmpFile.Close()

	if out, err := exec.Command("schtasks", "/Create", "/TN", chatAutostartTaskName, "/XML", tmpFile.Name(), "/F").CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// trayRunningInOutput reports whether "tasklist /FI IMAGENAME eq <exe> /FI SESSION ne 0 /NH"
// listed a process. With no match tasklist prints an "INFO: No tasks are running..." line
// instead of a row, so a row starting with the image name means the tray is alive.
func trayRunningInOutput(output, imageName string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), strings.ToLower(imageName)) {
			return true
		}
	}
	return false
}

// chatCompanionRunning: is a tray-mode copy of this binary already running in a logged-in
// user's session? (The service itself is always session 0, hence "SESSION ne 0".)
func chatCompanionRunning(exePath string) bool {
	image := filepath.Base(exePath)
	out, _ := exec.Command("tasklist", "/FI", "IMAGENAME eq "+image, "/FI", "SESSION ne 0", "/NH").Output()
	return trayRunningInOutput(string(out), image)
}

func launchChatCompanionForActiveSessions(exePath string) {
	// Only launch when the tray is NOT already running. The watchdog calls this every 3 minutes;
	// launching regardless started a second copy each time, which exited immediately on the
	// single-instance lock but still flashed a console window on the employee's screen every
	// 3 minutes (seen fleet-wide right after the launcher was fixed to work at all).
	if chatCompanionRunning(exePath) {
		return
	}
	// "query user" exits with code 1 when run as SYSTEM (i.e. from this service) even though it
	// prints the full session table - confirmed on a real Windows 11 PC. Treating any non-zero
	// exit as "nobody logged in" meant this function never launched anything from the service,
	// so the 3-minute watchdog could never bring back a tray that had exited mid-session; only
	// the at-logon task ever started it. Parse whatever stdout came back and ignore the code -
	// exec's Output() still returns stdout alongside an *ExitError.
	out, err := exec.Command("query", "user").Output()
	users := parseActiveSessionUsers(string(out))
	if len(users) == 0 {
		if err != nil && len(out) == 0 {
			log.Printf("chat companion: query user failed (no sessions to launch into): %v", err)
		}
		return
	}
	for _, user := range users {
		launchChatCompanionForUser(exePath, user)
	}
}

// query user's output is a fixed-width table:
//
//	USERNAME              SESSIONNAME        ID  STATE   IDLE TIME  LOGON TIME
//
// >bibek                 console              1  Active      none   7/30/2026 9:28 AM
//
// The current console session's username is prefixed with ">" - stripped before use. Only
// "Active" sessions are targeted, not "Disc"onnected ones - launching into a disconnected
// session either queues harmlessly or fails, and either way that session's user gets the tray
// via their own next real login regardless, so it's not worth handling specially here.
func parseActiveSessionUsers(output string) []string {
	var users []string
	lines := strings.Split(output, "\n")
	if len(lines) > 0 {
		lines = lines[1:] // skip the header row
	}
	for _, line := range lines {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), ">"))
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		isActive := false
		for _, f := range fields[1:] {
			if f == "Active" {
				isActive = true
				break
			}
			if f == "Disc" {
				break
			}
		}
		if isActive {
			users = append(users, fields[0])
		}
	}
	return users
}

// domainQualifiedUsername resolves a bare account name (as returned by "query user", e.g.
// "john.doe") to its fully-qualified "AUTHORITY\Name" form via a SID round-trip. This is the
// actual fix for chat/notifications never launching for an already-logged-in DOMAIN account:
// schtasks' /RU flag only accepts a bare name for a LOCAL account - for a domain account it
// needs "DOMAIN\username", and silently fails to resolve (logged, non-fatal, so it looked
// like nothing happened) when given just the short name "query user" reports. Local accounts
// are unaffected either way, since a bare name was already their correct /RU form - this
// just makes domain accounts work the same way local accounts always did.
//
// The NTAccount -> SID -> NTAccount round-trip is the standard, reliable way to fully qualify
// an ambiguous short name in Windows: .NET's account resolver checks well-known accounts, the
// local SAM, the machine's domain, and trusted domains, in that order, and the SID it finds
// always translates back to an unambiguous "AUTHORITY\Name" string - regardless of whether
// the account turned out to be local or domain. Best-effort like everything else in this
// file: any failure just falls back to the original bare name, degrading to the previous
// (local-account-only-working) behavior rather than blocking the feature entirely.
func domainQualifiedUsername(shortUsername string) string {
	script := fmt.Sprintf(
		`(New-Object System.Security.Principal.NTAccount(%s)).Translate([System.Security.Principal.SecurityIdentifier]).Translate([System.Security.Principal.NTAccount]).Value`,
		psQuote(shortUsername),
	)
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		return shortUsername
	}
	qualified := strings.TrimSpace(string(out))
	if qualified == "" {
		return shortUsername
	}
	return qualified
}

// psQuote wraps a value for embedding in a PowerShell -Command string, doubling any embedded
// single quote (PowerShell's own escape for a literal ' inside a '...'-quoted string).
// shortUsername only ever comes from parsing "query user"'s own output, never an external/
// untrusted source, but this costs nothing and removes any need to reason about it.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// A short-lived, per-user Scheduled Task - the exact same recipe already proven to work
// manually (see the incident this was written for), just automated: schtasks' /RU + /IT
// flags are what makes Task Scheduler launch the action inside that specific user's already-
// active interactive session, which a SYSTEM-context service has no other simple way to do.
func launchChatCompanionForUser(exePath, username string) {
	qualifiedUsername := domainQualifiedUsername(username)
	// A Scheduled Task name can't contain "\", which "DOMAIN\username" always does for a
	// domain account - sanitized separately from the /RU value, which needs the real
	// backslash-qualified form to correctly resolve.
	taskName := "LogMonitorChatLaunch-" + strings.NewReplacer(`\`, "_", "/", "_").Replace(qualifiedUsername)
	create := exec.Command("schtasks", "/Create", "/TN", taskName, "/TR", trayLaunchCommandLine(exePath),
		"/SC", "ONCE", "/ST", "23:59", "/RU", qualifiedUsername, "/IT", "/F")
	if out, err := create.CombinedOutput(); err != nil {
		log.Printf("chat companion immediate launch for %s failed to schedule (non-fatal): %v %s", qualifiedUsername, err, strings.TrimSpace(string(out)))
		return
	}
	if out, err := exec.Command("schtasks", "/Run", "/TN", taskName).CombinedOutput(); err != nil {
		log.Printf("chat companion launch for %s failed to run (non-fatal): %v %s", qualifiedUsername, err, strings.TrimSpace(string(out)))
	}
	time.AfterFunc(10*time.Second, func() {
		_ = exec.Command("schtasks", "/Delete", "/TN", taskName, "/F").Run()
	})
}

// uninstallChatCompanion is the symmetric teardown, called from UninstallService(). Ends any
// running companion-mode instance first (best-effort) - matched by image name, which is now
// the SAME agent.exe as the service itself (this used to be a distinctly-named chattray.exe,
// safe to match on its own). The "SESSION ne 0" filter is what keeps this from ever touching
// the real service process instead: Windows services always run in session 0, tray-mode
// copies only ever run in a real logged-in user's interactive session - never rely on call
// order against UninstallService() stopping the service first for this same guarantee.
func uninstallChatCompanion() {
	if exePath, err := os.Executable(); err == nil {
		_ = exec.Command("taskkill", "/IM", filepath.Base(exePath), "/FI", "SESSION ne 0", "/F").Run()
	}

	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.SET_VALUE)
	if err == nil {
		defer key.Close()
		_ = key.DeleteValue("LogMonitorChat")
	}

	_ = exec.Command("schtasks", "/Delete", "/TN", chatAutostartTaskName, "/F").Run()
}

// restartChatCompanion is called right after CheckForUpdate (update.go) successfully swaps in
// a new binary. The Windows Service gets restarted onto that new binary automatically (the
// SCM relaunches it once this process exits non-zero, right after this call returns) - but
// the separate tray-mode companion is just a normal, independently-running process with no
// reason to notice the file on disk underneath it changed. Left alone, it keeps running the
// old in-memory code indefinitely, so an update would never actually reach it until the
// employee happens to log out and back in. Ending it here and relaunching immediately closes
// that gap: same taskkill technique as uninstallChatCompanion (session-filtered so this never
// touches the service process itself), followed by the exact same "launch for whoever's
// already logged in" step ensureChatCompanionAutostart already uses.
func restartChatCompanion() {
	exePath, err := os.Executable()
	if err != nil {
		return
	}
	_ = exec.Command("taskkill", "/IM", filepath.Base(exePath), "/FI", "SESSION ne 0", "/F").Run()
	launchChatCompanionForActiveSessions(exePath)
}
