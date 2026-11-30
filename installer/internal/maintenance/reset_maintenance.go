package maintenance

import (
	"atom-installer/internal/core"
	"atom-installer/internal/platform"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"
)

// runReset prepares the reset and hands it to the wizard. operation is released just before the wizard
// starts, which takes it for the rest of the reset.
func (m *Service) RunReset(st *platform.InstallState, operation *os.File) {
	p := m.paths
	log := platform.StderrLogger{}
	pkg := "" // the container installs from the image: no package to assemble
	if !p.Container {
		var err error
		if pkg, err = core.PrepareResetPackage(p, st.Version); err != nil {
			m.Failed(err)
			return
		}
		if err := m.Change(func(job *platform.MaintenanceJob) { job.Package = pkg }); err != nil {
			os.RemoveAll(pkg)
			m.Failed(err)
			return
		}
	}
	id := m.Snapshot().ID
	os.Remove(p.Run("installer.json"))
	operation.Close()
	var err error
	if p.Container {
		if StartContainerReset == nil {
			err = fmt.Errorf("入口进程没有安装向导的宿主")
		} else {
			err = StartContainerReset(p, id)
		}
	} else {
		err = platform.LaunchResetWizard(p, pkg, id, log)
	}
	if err != nil {
		if pkg != "" {
			os.RemoveAll(pkg)
		}
		m.Failed(fmt.Errorf("启动安装向导：%w", err))
		return
	}
	var li platform.ListenInfo
	started := false
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if got, ok := platform.RunningWizard(p); ok && got.ResetJob == id && got.Code != "" {
			li, started = got, true
			break
		}
	}
	if !started {
		// A wizard that starts after this checks the job, finds it finished and exits (removing the package).
		m.Failed(fmt.Errorf("安装向导没有启动，未做任何更改（详情见 atom-installer 的日志）"))
		return
	}
	m.adoptWizard(st.LAN, li)
	m.watchReset()
}

// adoptWizard records the wizard of the reset job (its port, code and process) for the panel.
func (m *Service) adoptWizard(lan []string, li platform.ListenInfo) {
	deadline := time.Now().Add(platform.ResetWait)
	urls := platform.WizardURLs(li.Port)
	if ips := PanelIPs(lan, platform.ListInterfaces()); len(ips) > 0 {
		urls = nil
		for _, ip := range ips {
			urls = append(urls, "http://"+net.JoinHostPort(ip, strconv.Itoa(li.Port))+"/")
		}
	}
	if err := m.Change(func(job *platform.MaintenanceJob) {
		job.Phase, job.Deadline = "awaiting_browser", &deadline
		if li.Reset == platform.ResetBackingUp {
			job.Phase = "resetting"
		}
		job.WizardPort, job.WizardCode, job.WizardPID, job.WizardURLs = li.Port, li.Code, li.PID, urls
	}); err != nil {
		platform.StderrLogger{}.Logf("记录重置任务：%v", err)
	}
}

// watchReset follows the wizard through its run file until the reset began, failed, or the wizard exited.
// Once the wizard takes atom off the machine it also stops this service; the record goes with the data.
func (m *Service) watchReset() {
	for {
		job := m.Snapshot()
		if job.Done {
			return
		}
		li, alive := platform.RunningWizard(m.paths)
		if alive && (li.PID != job.WizardPID || (m.paths.Container && li.ResetJob != job.ID)) {
			alive = false
		}
		var err error
		switch {
		case !alive && job.Phase == "resetting":
			err = m.Finish("failed", fmt.Errorf("安装向导在开始改动前退出，未做任何更改"))
		case !alive && job.Deadline != nil && time.Now().After(*job.Deadline):
			err = m.Finish("cancelled", fmt.Errorf("%d 分钟内没有在浏览器打开安装向导，重置已取消，未做任何更改", int(platform.ResetWait/time.Minute)))
		case !alive:
			err = m.Finish("cancelled", fmt.Errorf("安装向导已关闭，重置已取消，未做任何更改"))
		case li.Reset == platform.ResetBackingUp && job.Phase != "resetting":
			err = m.Change(func(job *platform.MaintenanceJob) { job.Phase = "resetting" })
		case li.Reset == platform.ResetFailed:
			err = m.Finish("failed", fmt.Errorf("%s", li.ResetError))
		case li.Reset == platform.ResetPurging || li.Reset == platform.ResetPurgeFailed || li.Reset == platform.ResetReady:
			err = m.Finish("reset", nil)
		}
		if err != nil {
			platform.StderrLogger{}.Logf("记录重置任务：%v", err)
		}
		if !alive && job.Package != "" && m.paths.ManagedPackage(job.Package) {
			os.RemoveAll(job.Package) // a wizard that was killed did not remove it
		}
		if m.Snapshot().Done {
			m.mu.Lock()
			if m.job.WizardCode != "" { // the code is of no use to the panel any more
				job := *m.job
				job.WizardCode = ""
				m.Save(job)
			}
			m.mu.Unlock()
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// recoverWizardWait is how long a restarted maintenance service waits for a wizard that was launched for the
// job but has not written its run file yet; a variable for the tests.
var RecoverWizardWait = 20 * time.Second

// recoverReset picks up an unfinished reset after this service restarted: a wizard that still waits or works is
// followed again; otherwise the reset did not happen. The run file decides, not the job record: the service may
// have stopped after it launched the wizard and before it recorded the wizard's process (phase "preparing"), and
// such a wizard runs from the job's package, which must then not be removed.
func (m *Service) recoverReset() error {
	job := *m.job
	p := m.paths
	ours := func(li platform.ListenInfo) bool { return li.ResetJob == job.ID && li.Code != "" }
	li, ok := platform.RunningWizard(p)
	if ok && job.WizardPID != 0 && li.PID == job.WizardPID {
		go m.watchReset()
		return nil
	}
	// A wizard process without a run file may be this job's, still starting; a live wizard with another run file
	// is not (the job was only created while no wizard ran), and this job's wizard cannot start beside it.
	starting := func() bool { return !ok && platform.WizardStarting(p) }
	if job.WizardPID == 0 && job.Phase == "preparing" && starting() {
		for deadline := time.Now().Add(RecoverWizardWait); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
			if li, ok = platform.RunningWizard(p); ok || !platform.WizardStarting(p) {
				break
			}
		}
	}
	if ok && ours(li) && job.WizardPID == 0 {
		var lan []string
		if st, err := platform.LoadState(p); err == nil {
			lan = st.LAN
		}
		m.adoptWizard(lan, li)
		go m.watchReset()
		return nil
	}
	if job.Phase == "preparing" && job.Package != "" && p.ManagedPackage(job.Package) && !(ok && ours(li)) && !starting() {
		os.RemoveAll(job.Package) // no wizard got it
	}
	return m.Finish("cancelled", fmt.Errorf("维护服务中断，重置没有开始，未做任何更改"))
}
