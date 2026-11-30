package maintenance

import (
	"atom-installer/internal/platform"
	"context"
	"errors"
	"net/http"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"
)

// panelServices are the services the panel shows and may restart, in this order.
var (
	ServiceQueryWait = 3 * time.Second        // all status queries of one GET /services together
	RestartDelay     = 300 * time.Millisecond // lets the 202 get through atomdns before a restart cuts it off
	// SelfRestartHold keeps the operation lock while this service restarts itself: the stop ends this process
	// and the lock with it; should it never come, the lock goes after this long.
	SelfRestartHold = 2 * time.Minute
)

func (m *Service) Services(w http.ResponseWriter) {
	ctx, cancel := context.WithTimeout(context.Background(), ServiceQueryWait)
	defer cancel()
	names := platform.InstalledServices(m.paths)
	list := make([]platform.ServiceStatus, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list[i] = platform.ServiceStatus{Name: n, State: platform.ServiceState(ctx, m.paths, n)}
		}()
	}
	wg.Wait()
	platform.WriteResp(w, 200, map[string]any{"services": list})
}

// notRestartable says why the service cannot be restarted, "" if it can.
func notRestartable(p platform.Paths, service string) string {
	switch {
	case slices.Contains(platform.InstalledServices(p), service):
		return ""
	case !platform.IsKernel(service + ".service"):
		return "没有安装这个服务"
	case platform.SelectedKernel(p) == "":
		return "无法确定当前使用的代理内核"
	}
	return "不是当前使用的代理内核"
}

func (m *Service) RestartService(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Service string `json:"service"`
	}
	if DecodeMaintenance(r, &req) != nil || !slices.Contains(platform.PanelServices, req.Service) {
		platform.WriteErr(w, 400, "无效的服务")
		return
	}
	m.mu.Lock()
	if m.reloading || (m.job != nil && (!m.job.Done || m.job.Blocking)) {
		m.mu.Unlock()
		platform.WriteErr(w, 409, "已有维护任务进行中或等待恢复")
		return
	}
	// held until the restart is done: an upgrade, reset or other restart started meanwhile is refused
	lock, err := platform.OperationLock(m.paths)
	m.mu.Unlock()
	if err != nil {
		platform.WriteErr(w, 409, err.Error())
		return
	}
	// the panel switches the kernel under the shared write lock: with it held off, the kernel read below stays
	writes, err := m.holdWrites()
	if err != nil {
		lock.Close()
		platform.WriteErr(w, 409, err.Error())
		return
	}
	if msg := notRestartable(m.paths, req.Service); msg != "" {
		writes.Close()
		lock.Close()
		platform.WriteErr(w, 400, msg)
		return
	}
	platform.WriteResp(w, 202, map[string]bool{"ok": true})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	delay, hold := RestartDelay, SelfRestartHold
	go func() {
		defer lock.Close()
		defer writes.Close()
		time.Sleep(delay)
		if err := restartUnit(m.paths, req.Service+".service", hold); err != nil {
			platform.StderrLogger{}.Logf("重启 %s：%v", req.Service, err)
		}
	}()
}

// restartUnit restarts one of atom's services. For the maintenance service itself the service manager stops
// this process on the way: systemd gets the job without waiting for it, OpenRC's rc-service runs on its own.
// Either way the caller's lock is kept until the stop ends this process, or for hold at most.
func restartUnit(p platform.Paths, unit string, hold time.Duration) error {
	log := platform.StderrLogger{}
	if unit != platform.MaintenanceUnitName {
		return p.Init().Restart(log, unit)
	}
	done := make(chan error, 1)
	if !p.OpenRC {
		if err := platform.RunCmd(log, 30*time.Second, "systemctl", "restart", "--no-block", platform.SysdName(unit)); err != nil {
			return err
		}
	} else {
		// in a session of its own rc-service outlives this process, which its stop ends; if it returns first,
		// the restart did not happen
		cmd := exec.Command("rc-service", platform.RcName(unit), "restart")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { done <- cmd.Wait() }()
	}
	select {
	case err := <-done:
		if err == nil {
			err = errors.New("rc-service 返回了，维护服务没有被停掉")
		}
		return err
	case <-time.After(hold):
		return errors.New("维护服务没有被停掉")
	}
}
