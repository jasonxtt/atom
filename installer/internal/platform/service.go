package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// initSystem is what the installer needs of the service manager, for atom's own two services and for the
// services it stops to free a port. Names may be given with or without the systemd ".service" suffix.
type InitSystem interface {
	Reload(log Logger) error // pick up changed service files
	Enable(log Logger, names ...string) error
	DisableNow(log Logger, names ...string) error
	Start(log Logger, name string) error
	Stop(log Logger, name string) error
	Restart(log Logger, name string) error
	IsActive(name string) string // "active" when running
	Logs(name string) string     // the last lines of its log
	Forget(log Logger, names ...string)
}

// useOpenRC says which service manager this machine has: systemd when it runs, else OpenRC. ATOM_INIT
// (systemd or openrc) exists for the tests.
func UseOpenRC() bool {
	switch os.Getenv("ATOM_INIT") {
	case "openrc":
		return true
	case "systemd":
		return false
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		return false
	}
	if _, err := os.Stat("/run/openrc"); err == nil {
		return true
	}
	_, err := os.Stat("/sbin/openrc-run")
	return err == nil
}

type SystemdInit struct{}

func SysdName(n string) string {
	if !strings.HasSuffix(n, ".service") {
		return n + ".service"
	}
	return n
}

func SysdNames(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = SysdName(n)
	}
	return out
}

func (SystemdInit) Reload(log Logger) error {
	return RunCmd(log, 30*time.Second, "systemctl", "daemon-reload")
}

func (SystemdInit) Enable(log Logger, names ...string) error {
	return RunCmd(log, 30*time.Second, "systemctl", append([]string{"enable"}, SysdNames(names)...)...)
}

func (SystemdInit) DisableNow(log Logger, names ...string) error {
	return RunCmd(log, 60*time.Second, "systemctl", append([]string{"disable", "--now"}, SysdNames(names)...)...)
}

func (SystemdInit) Start(log Logger, name string) error {
	return RunCmd(log, 60*time.Second, "systemctl", "start", SysdName(name))
}

func (SystemdInit) Stop(log Logger, name string) error {
	return RunCmd(log, 60*time.Second, "systemctl", "stop", SysdName(name))
}

func (SystemdInit) Restart(log Logger, name string) error {
	return RunCmd(log, 60*time.Second, "systemctl", "restart", SysdName(name))
}

func (SystemdInit) IsActive(name string) string {
	out, _ := QuietCmd("systemctl", "is-active", SysdName(name))
	return out
}

// IsEnabled is for the services of others that the wizard stops (free.go).
func (SystemdInit) IsEnabled(name string) bool {
	out, _ := QuietCmd("systemctl", "is-enabled", SysdName(name))
	return strings.HasPrefix(out, "enabled")
}

func (SystemdInit) Logs(name string) string {
	out, _ := QuietCmd("journalctl", "-u", SysdName(name), "-n", "15", "--no-pager")
	return out
}

func (SystemdInit) Forget(log Logger, names ...string) {
	_ = RunCmd(log, 30*time.Second, "systemctl", "daemon-reload")
	_ = RunCmd(log, 30*time.Second, "systemctl", append([]string{"reset-failed"}, SysdNames(names)...)...)
}

// openRCInit runs atom's services in the default runlevel. The log of each is /var/log/atom/<name>.log.
type OpenRCInit struct{}

var OpenRCLogDir = "/var/log/atom" // a variable for the tests

func RcName(n string) string { return strings.TrimSuffix(n, ".service") }

func (OpenRCInit) Reload(Logger) error { return nil }

func (OpenRCInit) Enable(log Logger, names ...string) error {
	for _, n := range names {
		if err := RunCmd(log, 30*time.Second, "rc-update", "add", RcName(n), "default"); err != nil {
			return err
		}
	}
	return nil
}

// DisableNow can be repeated: a service that is already stopped and a service that is not (or no longer) in the
// default runlevel are what it asks for, not errors (`rc-update del` fails for a service that is not there).
func (o OpenRCInit) DisableNow(log Logger, names ...string) error {
	var first error
	for _, n := range names {
		if err := o.Stop(log, n); err != nil {
			// an older openrc-run may refuse to stop what is stopped already: that is a stopped service
			ctx, cancel := context.WithTimeout(context.Background(), ServiceStopWait)
			code, qerr := OpenRCStatus(ctx, n)
			cancel()
			if qerr == nil && OpenRCStopped(code) {
				log.Logf("%s 已经停止", RcName(n))
			} else if first == nil {
				first = err
			}
		}
		if !inRunlevel(n, "default") {
			continue
		}
		if err := RunCmd(log, 30*time.Second, "rc-update", "del", RcName(n), "default"); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// inRunlevel: the service is in the runlevel (rc-update keeps it as /etc/runlevels/<level>/<name>).
func inRunlevel(name, level string) bool {
	_, err := os.Lstat(filepath.Join(RunlevelsDir, level, RcName(name)))
	return err == nil
}

func (OpenRCInit) Start(log Logger, name string) error {
	return RunCmd(log, 60*time.Second, "rc-service", RcName(name), "start")
}

func (OpenRCInit) Stop(log Logger, name string) error {
	return RunCmd(log, 60*time.Second, "rc-service", RcName(name), "stop")
}

func (OpenRCInit) Restart(log Logger, name string) error {
	return RunCmd(log, 60*time.Second, "rc-service", RcName(name), "restart")
}

func (OpenRCInit) IsActive(name string) string {
	if _, err := QuietCmd("rc-service", RcName(name), "status"); err == nil {
		return "active"
	}
	return "inactive"
}

func (OpenRCInit) Logs(name string) string {
	out, _ := QuietCmd("tail", "-n", "15", OpenRCLogDir+"/"+RcName(name)+".log")
	return out
}

func (OpenRCInit) Forget(Logger, ...string) {}

// queryCmd runs a status query of the service manager within ctx. A query cut short by ctx is an error, never
// an answer: its exit code says nothing about the service.
func QueryCmd(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 200 * time.Millisecond // a child that keeps the output open does not hold the query either
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", fmt.Errorf("%s %s：没有在时限内回答", name, strings.Join(args, " "))
	}
	return string(out), err
}

// openRCStatus is the exit code of `rc-service <name> status`; err is a query that gave no exit code.
func OpenRCStatus(ctx context.Context, name string) (int, error) {
	out, err := QueryCmd(ctx, "rc-service", RcName(name), "status")
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &ee):
		return ee.ExitCode(), nil
	default:
		return -1, fmt.Errorf("%v %s", err, strings.TrimSpace(out))
	}
}

// openRCStopped: the exit codes of openrc-run status that mean nothing runs: 3 stopped, 16 inactive, 32 crashed
// (started, but the daemon is gone). 0 is started, 4 stopping, 8 starting.
func OpenRCStopped(code int) bool { return code == 3 || code == 16 || code == 32 }

// serviceRunning asks the service manager, within ctx, whether one of atom's services runs (or is starting or
// stopping). An answer that cannot be had is an error, never "stopped": the reset deletes the data only once it
// is sure.
func ServiceRunning(ctx context.Context, p Paths, name string) (bool, error) {
	if p.OpenRC {
		code, err := OpenRCStatus(ctx, name)
		switch {
		case err != nil:
			return false, fmt.Errorf("查询 %s 的状态：%v", name, err)
		case code == 0 || code == 4 || code == 8:
			return true, nil
		case OpenRCStopped(code):
			return false, nil
		}
		// rc-service fails (1) for a service it does not know: stopped only when its script is really gone
		if _, serr := os.Lstat(p.UnitFile(name)); code == 1 && os.IsNotExist(serr) {
			return false, nil
		}
		return false, fmt.Errorf("查询 %s 的状态：rc-service status 的退出码 %d 不是已知的状态", name, code)
	}
	out, err := QueryCmd(ctx, "systemctl", "is-active", SysdName(name))
	if err == nil {
		return true, nil
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	switch state := strings.TrimSpace(lines[len(lines)-1]); state {
	case "inactive", "failed", "unknown": // unknown: an older systemd, for a unit it does not know
		return false, nil
	case "activating", "deactivating", "reloading", "refreshing":
		return true, nil
	default:
		return false, fmt.Errorf("查询 %s 的状态：%v %s", name, err, strings.TrimSpace(out))
	}
}

type SvcRequest struct {
	Action string `json:"action"` // start | stop | restart | reload | enable
	Name   string `json:"name"`
}

// ContainerInit is the InitSystem of the container version: it asks the entry process.
type ContainerInit struct{ Socket string }

var containerNames = map[string]bool{"atom-dns": true, "atom-sing-box": true, "atom-mihomo": true, "atom-sing-box-ref1nd": true}

func (c ContainerInit) client(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", c.Socket)
		},
	}}
}

func (c ContainerInit) Call(timeout time.Duration, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.CallCtx(ctx, timeout, method, path, body, out)
}

func (c ContainerInit) CallCtx(ctx context.Context, timeout time.Duration, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://atom"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	cl := c.client(timeout)
	defer cl.CloseIdleConnections()
	resp, err := cl.Do(req)
	if err != nil {
		return fmt.Errorf("入口进程没有回答：%w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return fmt.Errorf("%s", e.Error)
		}
		return fmt.Errorf("入口进程返回 %d", resp.StatusCode)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// action does one operation on one service; the entry process is itself the maintenance service, which
// therefore needs no start, stop or enabling.
func (c ContainerInit) Action(log Logger, action, name string) error {
	name = strings.TrimSuffix(name, ".service")
	if name == "atom-maintenance" {
		return nil
	}
	if !containerNames[name] {
		return fmt.Errorf("没有这个服务：%s", name)
	}
	log.Logf("$ atom-installer svc %s %s", action, name)
	return c.Call(90*time.Second, "POST", "/svc", SvcRequest{Action: action, Name: name}, nil)
}

func (ContainerInit) Reload(Logger) error { return nil } // there are no service files

func (c ContainerInit) Enable(log Logger, names ...string) error {
	for _, n := range names {
		if err := c.Action(log, "enable", n); err != nil {
			return err
		}
	}
	return nil
}

func (c ContainerInit) DisableNow(log Logger, names ...string) error {
	var first error
	for _, n := range names {
		if err := c.Action(log, "stop", n); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (c ContainerInit) Start(log Logger, name string) error   { return c.Action(log, "start", name) }
func (c ContainerInit) Stop(log Logger, name string) error    { return c.Action(log, "stop", name) }
func (c ContainerInit) Restart(log Logger, name string) error { return c.Action(log, "restart", name) }
func (ContainerInit) Forget(Logger, ...string)                {}

func (c ContainerInit) State(name string) string {
	return c.StateCtx(context.Background(), name)
}

func (c ContainerInit) StateCtx(ctx context.Context, name string) string {
	name = strings.TrimSuffix(name, ".service")
	if name == "atom-maintenance" {
		return "running"
	}
	var out struct {
		Services []ServiceInfo `json:"services"`
	}
	if err := c.CallCtx(ctx, 5*time.Second, "GET", "/svc", nil, &out); err != nil {
		return "unknown"
	}
	for _, s := range out.Services {
		if s.Name == name {
			return s.State
		}
	}
	return "unknown"
}

func (c ContainerInit) IsActive(name string) string {
	switch c.State(name) {
	case "running":
		return "active"
	case "failed":
		return "failed"
	}
	return "inactive"
}

func (c ContainerInit) Logs(name string) string {
	var out struct {
		Lines []string `json:"lines"`
	}
	if c.Call(5*time.Second, "GET", "/svc/logs?name="+strings.TrimSuffix(name, ".service"), nil, &out) != nil {
		return ""
	}
	return strings.Join(out.Lines, "\n")
}

// containerServiceState is serviceState (maintenance_services.go) of the container version.
func ContainerServiceState(ctx context.Context, p Paths, name string) string {
	return ContainerInit{Socket: p.Run(ControlSocket)}.StateCtx(ctx, name)
}

type ServiceInfo struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	PID     int    `json:"pid,omitempty"`
	Desired string `json:"desired"`
	// Draining: a start or a stop is still under way (a start hook may be running although there is no process
	// yet); the reset waits for it.
	Draining bool `json:"draining,omitempty"`
}

// PanelServices are the services the panel shows and may restart, in this order.
var PanelServices = []string{"atom-maintenance", "atom-dns", "atom-sing-box", "atom-mihomo", "atom-sing-box-ref1nd"}

type ServiceStatus struct {
	Name  string `json:"name"`
	State string `json:"state"` // running | stopped | failed | unknown
}

// serviceState asks the service manager within ctx; an answer that cannot be had is "unknown".
func ServiceState(ctx context.Context, p Paths, name string) string {
	if p.Container {
		return ContainerServiceState(ctx, p, name)
	}
	if p.OpenRC {
		code, err := OpenRCStatus(ctx, name)
		switch {
		case err != nil:
			return "unknown"
		case code == 0 || code == 4 || code == 8:
			return "running"
		case code == 3 || code == 16:
			return "stopped"
		case code == 32 || code == 64: // crashed, or unsupervised after a crash
			return "failed"
		}
		return "unknown"
	}
	out, _ := QueryCmd(ctx, "systemctl", "is-active", SysdName(name)) // no answer: no line, "unknown"
	lines := strings.Split(strings.TrimSpace(out), "\n")
	switch strings.TrimSpace(lines[len(lines)-1]) {
	case "active", "activating", "deactivating", "reloading", "refreshing":
		return "running"
	case "inactive":
		return "stopped"
	case "failed":
		return "failed"
	}
	return "unknown"
}

// installedServices are the panel services whose service definition is there. Of the two proxy kernels only
// the selected one counts: the other shares its ports and nft sets and must stay stopped.
func InstalledServices(p Paths) []string {
	kernel := SelectedKernel(p)
	var names []string
	for _, n := range PanelServices {
		unit := n + ".service"
		if IsKernel(unit) && unit != kernel {
			continue
		}
		if p.Container { // no service definitions, and the entry process is not a service of its own
			if n != "atom-maintenance" {
				names = append(names, n)
			}
			continue
		}
		if _, err := os.Lstat(p.UnitFile(unit)); err == nil {
			names = append(names, n)
		}
	}
	return names
}

func IsKernel(unit string) bool {
	return unit == SingBoxUnitName || unit == MihomoUnitName || unit == Ref1ndUnitName
}

// selectedKernel is the unit of the proxy kernel atom_proxy.json selects. "sing-box" (or the alias "singbox"),
// and no backend at all (atomdns leaves out its default when it writes the settings), select sing-box;
// "mihomo" selects mihomo, "sing-box-ref1nd" the reF1nd sing-box. A file that cannot be read, no settings, null or anything else: "", neither.
func SelectedKernel(p Paths) string {
	var state struct {
		Settings map[string]json.RawMessage `json:"settings"`
	}
	data, err := os.ReadFile(filepath.Join(p.Data(), "webinfo", "atom_proxy.json"))
	if err != nil || json.Unmarshal(data, &state) != nil || state.Settings == nil {
		return ""
	}
	raw, ok := state.Settings["backend"]
	if !ok {
		return SingBoxUnitName
	}
	var backend string
	if json.Unmarshal(raw, &backend) != nil {
		return ""
	}
	switch backend {
	case "sing-box", "singbox":
		return SingBoxUnitName
	case "mihomo":
		return MihomoUnitName
	case Ref1ndKernel:
		return Ref1ndUnitName
	}
	return ""
}

// requireServicesActive checks atom-dns and the selected proxy backend; the two backends share their
// ports, so only one of them runs at a time.
func RequireServicesActive(init InitSystem, p Paths) error {
	_, proxyUnit, _ := p.ProxyService()
	for _, name := range []string{DNSUnitName, proxyUnit} {
		if out := init.IsActive(name); out != "active" {
			return fmt.Errorf("%s 不是 active（%s）", name, out)
		}
	}
	return nil
}

// ServiceStopWait is how long the processes of a stopped service may take to go away.
var ServiceStopWait = 10 * time.Second
