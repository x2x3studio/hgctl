package hgctl

import (
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/x2x3studio/hgctl/internal/fsx"
	"github.com/x2x3studio/hgctl/internal/proc"

	"github.com/x2x3studio/hgctl/internal/config"
)

const (
	schedulerOwnership          = "x2x3studio.hgctl.scheduler/v1"
	schedulerProcessTypeEnv     = "HGCTL_SCHEDULER_PROCESS_TYPE"
	defaultSchedulerProcessType = "Standard"
)

func parseSchedulerProcessType(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultSchedulerProcessType, nil
	}
	switch strings.ToLower(trimmed) {
	case "standard":
		return "Standard", nil
	case "adaptive":
		return "Adaptive", nil
	case "interactive":
		return "Interactive", nil
	case "background":
		return "Background", nil
	default:
		return "", fmt.Errorf("invalid %s=%q: want Standard, Adaptive, Interactive, or Background", schedulerProcessTypeEnv, raw)
	}
}

func (a *App) installScheduler(ctx context.Context) error {
	if err := a.writeSchedulerDefinition(); err != nil {
		return err
	}
	return a.activateScheduler(ctx)
}

func systemdServiceDefinition(stable, data, home, vault string, reindexTimeout time.Duration, explicitReindexTimeout string) string {
	pathValue := filepath.Dir(stable) + ":" + filepath.Join(home, ".local", "bin") + ":/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	timeoutStartSec := int((syncTimeout + reindexTimeout + time.Minute).Seconds())
	extraEnv := ""
	if explicitReindexTimeout != "" {
		extraEnv = fmt.Sprintf("Environment=\"%s=%s\"\n", reindexTimeoutEnv, systemdQuote(explicitReindexTimeout))
	}
	return fmt.Sprintf("# X-HGCTL-Ownership=%s\n[Unit]\nDescription=Hourglass sync\n\n[Service]\nType=oneshot\nTimeoutStartSec=%d\nEnvironment=\"PATH=%s\"\nEnvironment=\"HGCTL_HOME=%s\"\nEnvironment=\"HGCTL_DATA_DIR=%s\"\nEnvironment=\"HOURGLASS_VAULT=%s\"\n%sExecStart=%s sync --update\n", schedulerOwnership, timeoutStartSec, systemdQuote(pathValue), systemdQuote(home), systemdQuote(data), systemdQuote(vault), extraEnv, systemdEscape(stable))
}

func (a *App) writeSchedulerDefinition() error {
	stable := filepath.Join(a.Paths.Bin, "hgctl")
	rawReindexTimeout := strings.TrimSpace(os.Getenv(reindexTimeoutEnv))
	reindexTimeout, err := parseReindexTimeout(rawReindexTimeout)
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		processType, err := parseSchedulerProcessType(os.Getenv(schedulerProcessTypeEnv))
		if err != nil {
			return err
		}
		dir := filepath.Join(a.Paths.Home, "Library", "LaunchAgents")
		path := filepath.Join(dir, config.LaunchLabel+".plist")
		plist := launchAgentWithOptions(stable, a.Paths.Data, a.Paths.Home, a.Paths.Vault, processType, rawReindexTimeout)
		if err := verifySchedulerFile(path, stable); err != nil {
			return err
		}
		if err := fsx.WriteAtomic(path, []byte(plist), 0o644); err != nil {
			return err
		}
		if err := removeLegacySchedulerLogs(a.Paths.Data); err != nil {
			return err
		}
		return nil
	case "linux":
		dir := filepath.Join(a.Paths.Home, ".config", "systemd", "user")
		service := filepath.Join(dir, config.LaunchLabel+".service")
		timer := filepath.Join(dir, config.LaunchLabel+".timer")
		serviceBody := systemdServiceDefinition(stable, a.Paths.Data, a.Paths.Home, a.Paths.Vault, reindexTimeout, rawReindexTimeout)
		timerBody := "# X-HGCTL-Ownership=" + schedulerOwnership + "\n[Unit]\nDescription=Run Hourglass sync every minute\n\n[Timer]\nOnBootSec=30s\nOnUnitActiveSec=60s\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n"
		for _, path := range []string{service, timer} {
			if err := verifySchedulerFile(path, stable); err != nil {
				return err
			}
		}
		if err := fsx.WriteAtomic(service, []byte(serviceBody), 0o644); err != nil {
			return err
		}
		return fsx.WriteAtomic(timer, []byte(timerBody), 0o644)
	default:
		return nil
	}
}

// repairScheduler migrates managed scheduler definitions written by older hgctl
// releases (macOS LaunchAgents hardcoded to ProcessType=Background without an
// explicit HGCTL_SCHEDULER_PROCESS_TYPE entry, and Linux systemd services with
// TimeoutStartSec=180). On macOS it skips launchctl bootout when invoked from
// inside the sync LaunchAgent itself so the job never kills itself mid-reload.
func (a *App) repairScheduler(ctx context.Context) error {
	stable := filepath.Join(a.Paths.Bin, "hgctl")
	switch runtime.GOOS {
	case "darwin":
		path := filepath.Join(a.Paths.Home, "Library", "LaunchAgents", config.LaunchLabel+".plist")
		content, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := verifySchedulerFile(path, stable); err != nil {
			return nil
		}
		text := string(content)
		legacyBackground := strings.Contains(text, "<key>ProcessType</key><string>Background</string>") &&
			!strings.Contains(text, "<key>"+schedulerProcessTypeEnv+"</key>")
		if !legacyBackground {
			return nil
		}
		if err := a.writeSchedulerDefinition(); err != nil {
			return err
		}
		if os.Getenv("XPC_SERVICE_NAME") == config.LaunchLabel {
			return nil
		}
		return a.activateScheduler(ctx)
	case "linux":
		service := filepath.Join(a.Paths.Home, ".config", "systemd", "user", config.LaunchLabel+".service")
		content, err := os.ReadFile(service)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := verifySchedulerFile(service, stable); err != nil {
			return nil
		}
		if !strings.Contains(string(content), "\nTimeoutStartSec=180\n") {
			return nil
		}
		if err := a.writeSchedulerDefinition(); err != nil {
			return err
		}
		_, err = proc.Run(ctx, "", "systemctl", "--user", "daemon-reload")
		return err
	default:
		return nil
	}
}

func (a *App) activateScheduler(ctx context.Context) error {
	switch runtime.GOOS {
	case "darwin":
		path := filepath.Join(a.Paths.Home, "Library", "LaunchAgents", config.LaunchLabel+".plist")
		domain := "gui/" + strconv.Itoa(os.Getuid())
		_, _ = proc.Run(ctx, "", "launchctl", "bootout", domain, path)
		_, err := proc.Run(ctx, "", "launchctl", "bootstrap", domain, path)
		return err
	case "linux":
		if err := ensureUserLinger(ctx); err != nil {
			return err
		}
		if _, err := proc.Run(ctx, "", "systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		_, err := proc.Run(ctx, "", "systemctl", "--user", "enable", "--now", config.LaunchLabel+".timer")
		return err
	default:
		return nil
	}
}

func ensureUserLinger(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	uid := strconv.Itoa(os.Getuid())
	if enabled, _ := userLingerEnabled(ctx, uid); enabled {
		return nil
	}
	attemptOutput, attemptErr := proc.Run(ctx, "", "loginctl", "--no-ask-password", "enable-linger", uid)
	if enabled, verifyErr := userLingerEnabled(ctx, uid); enabled {
		return nil
	} else {
		detail := attemptErr
		if detail == nil {
			detail = verifyErr
		}
		if detail == nil {
			detail = errors.New("loginctl still reports Linger=no")
		}
		if strings.TrimSpace(attemptOutput) != "" {
			detail = fmt.Errorf("%w: %s", detail, strings.TrimSpace(attemptOutput))
		}
		return fmt.Errorf("persistent user services are required: %w; run once, then retry: sudo loginctl enable-linger %s", detail, uid)
	}
}

func userLingerEnabled(ctx context.Context, uid string) (bool, error) {
	out, err := proc.Run(ctx, "", "loginctl", "show-user", uid, "--property=Linger", "--value")
	if err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(out), "yes"), nil
}

func launchAgent(binary, data, home, vault string) string {
	return launchAgentWithOptions(binary, data, home, vault, defaultSchedulerProcessType, "")
}

func launchAgentWithOptions(binary, data, home, vault, processType, explicitReindexTimeout string) string {
	escape := html.EscapeString
	extraEnv := ""
	if explicitReindexTimeout != "" {
		extraEnv = "\n\t<key>" + reindexTimeoutEnv + "</key><string>" + escape(explicitReindexTimeout) + "</string>"
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>` + config.LaunchLabel + `</string>
  <key>ProgramArguments</key>
  <array>
    <string>` + escape(binary) + `</string>
    <string>sync</string>
    <string>--update</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>StartInterval</key><integer>60</integer>
  <key>ProcessType</key><string>` + escape(processType) + `</string>
  <key>EnvironmentVariables</key>
  <dict>
	<key>PATH</key><string>` + escape(filepath.Dir(binary)) + `:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
	<key>HGCTL_HOME</key><string>` + escape(home) + `</string>
	<key>HGCTL_DATA_DIR</key><string>` + escape(data) + `</string>
	<key>HOURGLASS_VAULT</key><string>` + escape(vault) + `</string>
	<key>HGCTL_SCHEDULER_OWNERSHIP</key><string>` + schedulerOwnership + `</string>
	<key>` + schedulerProcessTypeEnv + `</key><string>` + escape(processType) + `</string>` + extraEnv + `
  </dict>
	<key>StandardOutPath</key><string>/dev/null</string>
	<key>StandardErrorPath</key><string>/dev/null</string>
</dict>
</plist>
`
}

func removeLegacySchedulerLogs(data string) error {
	for _, name := range []string{"sync.log", "sync.err.log"} {
		path := filepath.Join(data, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

func systemdEscape(path string) string {
	path = strings.ReplaceAll(path, "%", "%%")
	return strings.ReplaceAll(path, " ", "\\x20")
}

func systemdQuote(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "\"", "\\\"")
	return strings.ReplaceAll(value, "%", "%%")
}

func verifySchedulerFile(path, stable string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing unmanaged scheduler path %s", path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := string(content)
	managed := false
	marker := "X-HGCTL-Ownership=" + schedulerOwnership
	switch {
	case strings.HasSuffix(path, ".plist"):
		identity := strings.Contains(text, "<key>Label</key><string>"+config.LaunchLabel+"</string>") &&
			strings.Contains(text, "<string>"+html.EscapeString(stable)+"</string>")
		current := strings.Contains(text, "<key>HGCTL_SCHEDULER_OWNERSHIP</key><string>"+schedulerOwnership+"</string>")
		previousMarker := strings.Contains(text, "<key>HGCTLOwnership</key><string>"+schedulerOwnership+"</string>")
		hasMarker := strings.Contains(text, "<key>HGCTL_SCHEDULER_OWNERSHIP</key>") || strings.Contains(text, "<key>HGCTLOwnership</key>")
		legacy := !hasMarker && legacySchedulerFile(path, text, stable)
		managed = identity && (current || previousMarker || legacy)
	case strings.HasSuffix(path, ".service"):
		identity := strings.Contains(text, "\nExecStart="+systemdEscape(stable)+" sync --update\n")
		current := strings.Contains(text, marker+"\n")
		legacy := !strings.Contains(text, "X-HGCTL-Ownership=") && legacySchedulerFile(path, text, stable)
		managed = identity && (current || legacy)
	case strings.HasSuffix(path, ".timer"):
		current := strings.Contains(text, marker+"\n")
		legacy := !strings.Contains(text, "X-HGCTL-Ownership=") && legacySchedulerFile(path, text, stable)
		managed = current || legacy
	}
	if !managed {
		return fmt.Errorf("refusing unmanaged scheduler file %s", path)
	}
	return nil
}

func legacySchedulerFile(path, text, stable string) bool {
	switch {
	case strings.HasSuffix(path, ".plist"):
		return strings.Contains(text, "<key>StandardOutPath</key><string>") &&
			strings.Contains(text, "<key>StandardErrorPath</key><string>")
	case strings.HasSuffix(path, ".service"):
		return strings.Contains(text, "\nDescription=Hourglass sync\n") &&
			strings.Contains(text, "\nExecStart="+systemdEscape(stable)+" sync --update\n")
	case strings.HasSuffix(path, ".timer"):
		return strings.Contains(text, "\nDescription=Run Hourglass sync every minute\n") &&
			strings.Contains(text, "\nOnUnitActiveSec=60s\n")
	default:
		return false
	}
}

func (a *App) verifySchedulerOwnership() error {
	stable := filepath.Join(a.Paths.Bin, "hgctl")
	for _, path := range a.schedulerPaths() {
		if err := verifySchedulerFile(path, stable); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) schedulerPaths() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{filepath.Join(a.Paths.Home, "Library", "LaunchAgents", config.LaunchLabel+".plist")}
	case "linux":
		dir := filepath.Join(a.Paths.Home, ".config", "systemd", "user")
		return []string{filepath.Join(dir, config.LaunchLabel+".service"), filepath.Join(dir, config.LaunchLabel+".timer")}
	default:
		return nil
	}
}

func (a *App) quiesceScheduler(ctx context.Context) error {
	switch runtime.GOOS {
	case "darwin":
		domain := "gui/" + strconv.Itoa(os.Getuid())
		target := domain + "/" + config.LaunchLabel
		if _, err := proc.Run(ctx, "", "launchctl", "bootout", target); err != nil && !ignorableSchedulerStopError(err) {
			return err
		}
		if _, err := proc.Run(ctx, "", "launchctl", "print", target); err == nil {
			return fmt.Errorf("LaunchAgent %s is still loaded", config.LaunchLabel)
		} else if !ignorableSchedulerStopError(err) {
			return fmt.Errorf("verify LaunchAgent stopped: %w", err)
		}
	case "linux":
		if _, err := proc.Run(ctx, "", "systemctl", "--user", "disable", "--now", config.LaunchLabel+".timer"); err != nil && !ignorableSchedulerStopError(err) {
			return err
		}
		if _, err := proc.Run(ctx, "", "systemctl", "--user", "stop", config.LaunchLabel+".service"); err != nil && !ignorableSchedulerStopError(err) {
			return err
		}
		for _, name := range []string{config.LaunchLabel + ".timer", config.LaunchLabel + ".service"} {
			inactive, err := systemdUnitInactive(ctx, name)
			if err != nil {
				return err
			}
			if !inactive {
				return fmt.Errorf("systemd user unit %s is still active", name)
			}
		}
	}
	return nil
}

func systemdUnitInactive(ctx context.Context, name string) (bool, error) {
	out, err := proc.Run(ctx, "", "systemctl", "--user", "show", name, "--property=ActiveState", "--value")
	if err != nil {
		if ignorableSchedulerStopError(err) {
			return true, nil
		}
		return false, fmt.Errorf("verify systemd user unit %s stopped: %w", name, err)
	}
	switch strings.TrimSpace(out) {
	case "inactive", "failed":
		return true, nil
	default:
		return false, nil
	}
}

func (a *App) removeSchedulerFiles(ctx context.Context) error {
	if err := a.verifySchedulerOwnership(); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		path := filepath.Join(a.Paths.Home, "Library", "LaunchAgents", config.LaunchLabel+".plist")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	case "linux":
		dir := filepath.Join(a.Paths.Home, ".config", "systemd", "user")
		for _, name := range []string{config.LaunchLabel + ".service", config.LaunchLabel + ".timer"} {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if _, err := proc.Run(ctx, "", "systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) schedulerFilesPresent() (bool, error) {
	for _, path := range a.schedulerPaths() {
		if _, err := os.Lstat(path); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func ignorableSchedulerStopError(err error) bool {
	message := strings.ToLower(err.Error() + " " + proc.FailureOutput(err))
	for _, text := range []string{"could not find specified service", "could not find service", "could not be found", "no such process", "not loaded", "not found", "does not exist"} {
		if strings.Contains(message, text) {
			return true
		}
	}
	return false
}

func (a *App) schedulerLoaded(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		domain := "gui/" + strconv.Itoa(os.Getuid()) + "/" + config.LaunchLabel
		_, err := proc.Run(ctx, "", "launchctl", "print", domain)
		return err == nil
	case "linux":
		if _, err := proc.Run(ctx, "", "systemctl", "--user", "is-active", "--quiet", config.LaunchLabel+".timer"); err != nil {
			return false
		}
		out, err := proc.Run(ctx, "", "loginctl", "show-user", strconv.Itoa(os.Getuid()), "--property=Linger", "--value")
		return err == nil && strings.TrimSpace(out) == "yes"
	default:
		return true
	}
}
