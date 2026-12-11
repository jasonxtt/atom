package platform

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func ExclusiveLock(path string, nonblocking bool) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_EX
	if nonblocking {
		mode |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), mode); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrMaintenanceBusy
		}
		return nil, err
	}
	return f, nil
}

func OperationLock(p Paths) (*os.File, error) {
	// The inode stays in place across uninstall/reinstall, so racing commands
	// cannot lock different inodes when the installation root is removed.
	if p.Container { // /opt is the image: the lock lives with the other runtime files
		return ExclusiveLock(p.Run("operation.lock"), true)
	}
	return ExclusiveLock(p.Root+".lock", true)
}

func CLIOperationLock(p Paths) (*os.File, error) {
	lock, err := OperationLock(p)
	if err != nil {
		return nil, err
	}
	var job MaintenanceJob
	if err := ReadJSON(p.Run(MaintenanceRecord), &job); (err == nil && job.Blocking && job.Phase != "recovery_failed") ||
		(err != nil && !os.IsNotExist(err)) {
		lock.Close()
		return nil, fmt.Errorf("维护记录有待恢复，请等待维护服务完成恢复")
	}
	return lock, nil
}

type MaintenanceJob struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Phase      string     `json:"phase"`
	Source     string     `json:"source,omitempty"`
	Version    string     `json:"version,omitempty"`
	Variant    string     `json:"variant,omitempty"`
	Error      string     `json:"error,omitempty"`
	Backup     string     `json:"backup,omitempty"`
	Blocking   bool       `json:"blocking"`
	Done       bool       `json:"done"`
	Updated    time.Time  `json:"updated_at"`
	Deadline   *time.Time `json:"deadline,omitempty"`
	OldURLs    []string   `json:"old_urls,omitempty"`
	NewURLs    []string   `json:"new_urls,omitempty"`
	NewPanel   int        `json:"new_panel,omitempty"`
	NewIPs     []string   `json:"new_ips,omitempty"`
	SameAccess bool       `json:"same_access,omitempty"`
	// A reset (reset.go): the wizard the panel hands over to, its code, and the package copy it installs from.
	WizardPort int      `json:"wizard_port,omitempty"`
	WizardCode string   `json:"wizard_code,omitempty"`
	WizardURLs []string `json:"wizard_urls,omitempty"`
	WizardPID  int      `json:"wizard_pid,omitempty"`
	Package    string   `json:"package,omitempty"`
	// A kernel download (maintenance_kernel.go): the kernel.
	Kernel string `json:"kernel,omitempty"`
}

func AdoptOperationLock(p Paths, fd uintptr) (*os.File, error) {
	lock := os.NewFile(fd, "maintenance operation")
	if lock == nil {
		return nil, fmt.Errorf("没有维护操作锁")
	}
	// Mark close-on-exec so services started during apply-panel-upgrade (such as
	// OpenRC supervise-daemon children) do not inherit the lock fd and keep it held.
	syscall.CloseOnExec(int(fd))
	inherited, err := lock.Stat()
	if err != nil {
		lock.Close()
		return nil, err
	}
	onDisk, err := os.Stat(p.Root + ".lock")
	if err != nil || !os.SameFile(inherited, onDisk) {
		lock.Close()
		return nil, fmt.Errorf("无效的维护操作锁")
	}
	return lock, nil
}

type ListenInfo struct {
	Port int    `json:"port"`
	PID  int    `json:"pid"`
	Code string `json:"code"`
	// A wizard in reset mode (reset.go): the maintenance job that started it and where the reset stands.
	ResetJob   string `json:"reset_job,omitempty"`
	Reset      string `json:"reset,omitempty"`
	ResetError string `json:"reset_error,omitempty"`
}

func WizardURLs(port int) []string {
	var out []string
	for _, a := range PrivateAddrs() {
		out = append(out, fmt.Sprintf("http://%s:%d/", a, port))
	}
	if len(out) == 0 {
		out = append(out, fmt.Sprintf("http://localhost:%d/", port))
	}
	return out
}

func FreePort() (int, error) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// ProcessAlive reports whether pid is a running atom-installer process.
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return err == nil && ProcessMatches(string(cmdline))
}

// runningWizard reads the run file of a wizard whose process is still there.
func RunningWizard(p Paths) (ListenInfo, bool) {
	var li ListenInfo
	if err := ReadJSON(p.Run("installer.json"), &li); err != nil {
		return li, false
	}
	if p.Container { // the wizard is a part of the entry process
		return li, ActiveWizardFunc != nil && ActiveWizardFunc(li)
	}
	return li, ProcessAlive(li.PID)
}

// wizardRunning: a wizard is running (its run file, or on systemd its unit), so another one cannot start.
func WizardRunning(p Paths) bool {
	if _, ok := RunningWizard(p); ok {
		return true
	}
	if p.Container {
		return false
	}
	if !p.OpenRC {
		if _, err := QuietCmd("systemctl", "is-active", "--quiet", "atom-installer.service"); err == nil {
			return true
		}
	}
	return false
}

// LaunchResetWizard starts the wizard as its own service, as install.sh does, so that it outlives the
// maintenance service it removes.
func LaunchResetWizard(p Paths, pkg, id string, log Logger) error {
	args := []string{filepath.Join(pkg, "bin", "atom-installer"), "serve", "--pkg", pkg, "--reset", id}
	env := []string{"ATOM_WIZARD_BACKGROUND=1"}
	for _, name := range []string{"ATOM_ROOT", "ATOM_UNIT_DIR"} {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	if p.OpenRC {
		// The wizard prints its code to this log (for a lost browser tab): root only, created so.
		if err := PrivateLog(p.Run("installer.log")); err != nil {
			return err
		}
		pidfile := p.Run("installer.pid")
		os.Remove(pidfile)
		var script []string
		for _, e := range env {
			script = append(script, "export "+ShellQuote(e)+";")
		}
		var quoted []string
		for _, a := range args {
			quoted = append(quoted, ShellQuote(a))
		}
		script = append(script, "exec", strings.Join(quoted, " "), ">>", ShellQuote(p.Run("installer.log")), "2>&1")
		return RunCmd(log, 30*time.Second, "start-stop-daemon", "--start", "--background", "--make-pidfile",
			"--pidfile", pidfile, "--exec", "/bin/sh", "--", "-c", strings.Join(script, " "))
	}
	QuietCmd("systemctl", "reset-failed", "atom-installer.service")
	run := []string{"--quiet", "--unit=atom-installer", "--collect"}
	for _, e := range env {
		run = append(run, "--setenv="+e)
	}
	return RunCmd(log, 30*time.Second, "systemd-run", append(run, args...)...)
}

func WizardStarting(p Paths) bool {
	if p.OpenRC {
		data, err := os.ReadFile(p.Run("installer.pid"))
		if err != nil {
			return false
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		return ProcessAlive(pid)
	}
	if TestWizardStarting != nil {
		return TestWizardStarting()
	}
	_, err := QuietCmd("systemctl", "is-active", "--quiet", "atom-installer.service")
	return err == nil
}

// testWizardStarting replaces the systemd check in the tests.
var TestWizardStarting func() bool
var ActiveWizardFunc func(ListenInfo) bool
var ProcessMatches = func(cmdline string) bool { return strings.Contains(cmdline, "atom-installer") }

// resetOperationLock is the wizard's lock in reset mode: the operation lock that the maintenance service released
// just before, for the reset job that started this wizard and is still open.
func ResetOperationLock(p Paths, id string) (*os.File, error) {
	var lock *os.File
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		var err error
		if lock, err = OperationLock(p); err == nil {
			break
		}
		if !errors.Is(err, ErrMaintenanceBusy) || time.Now().After(deadline) {
			return nil, err
		}
	}
	var job MaintenanceJob
	if err := ReadJSON(p.Run(MaintenanceRecord), &job); err != nil || job.ID != id || job.Kind != "reset" || job.Done {
		lock.Close()
		return nil, fmt.Errorf("没有等待中的重置任务")
	}
	return lock, nil
}

// HoldPanelWrites takes the panel's write lock exclusively: writes in progress
// finish first, later ones are refused while it is held.
func HoldPanelWrites(p Paths, wait time.Duration) (*os.File, error) {
	for deadline := time.Now().Add(wait); ; time.Sleep(100 * time.Millisecond) {
		lock, err := ExclusiveLock(p.Run(PanelWriteLock), true)
		if !errors.Is(err, ErrMaintenanceBusy) || time.Now().After(deadline) {
			return lock, err
		}
	}
}

// ResetWait is how long the wizard waits for a browser before the reset is cancelled.
const ResetWait = 3 * time.Minute

// The phases the reset wizard publishes in installer.json for the maintenance service.
const (
	ResetWaiting   = "waiting"   // for a browser with the code; nothing changed
	ResetBackingUp = "resetting" // checks and the data backup; nothing changed yet
	ResetPurging   = "purging"   // atom is being taken off the machine
	ResetFailed    = "failed"    // refused before anything changed; the wizard exits
	// ResetPurgeFailed: the data is backed up but atom is not (all) off the machine; the wizard stays, the page
	// offers to try the removal again (POST /api/reset) and the idle timer tries it every ResetRetryEvery. No
	// installation is possible until it succeeded.
	ResetPurgeFailed = "reset_failed"
	ResetReady       = "ready" // atom is verified gone; a new installation follows
)
