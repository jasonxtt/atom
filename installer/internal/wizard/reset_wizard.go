package wizard

import (
	"atom-installer/internal/core"
	"atom-installer/internal/platform"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// resetRetryEvery is how often the wizard tries a removal that did not complete again by itself, so that a
// passing failure does not keep the network down when nobody is at the page; a variable for the tests.
var ResetRetryEvery = time.Minute

// resetUninstall takes atom off the machine for the reset; a variable for the tests.
var ResetUninstall = core.UninstallForReset

// resetRun is the reset a wizard in reset mode does (Server.reset).
type ResetRun struct {
	jobID    string
	deadline time.Time // a browser must ask for the reset before this
	phase    string
	err      string
	previous core.Config    // the installed network, shown in the wizard and used by the default installation
	panel    int            // the panel to go back to while nothing changed
	steps    *core.Job      // the backup and the removal, shown while they run
	backup   string         // the copy of the data
	plan     core.ResetPlan // the default installation
	purgedAt time.Time
	failedAt time.Time // the last removal that did not complete

	Listen  platform.ListenInfo // published in runFile for the maintenance service
	runFile string
	// writes holds the panel's write lock (maintenance-writes.lock) from before the backup until the old
	// installation is gone, so the backup is what the reset takes off the machine.
	writes *os.File
}

var resetSteps = []string{"备份数据", "移除旧的安装"}

func NewResetRun(p platform.Paths, id string, li platform.ListenInfo, runFile string) (*ResetRun, error) {
	st, err := platform.LoadState(p)
	if err != nil || !st.Complete {
		return nil, fmt.Errorf("没有已完成的安装")
	}
	li.ResetJob, li.Reset = id, platform.ResetWaiting
	return &ResetRun{jobID: id, deadline: time.Now().Add(platform.ResetWait), phase: platform.ResetWaiting, previous: core.ConfigFromState(st),
		panel: st.PanelPort, steps: core.NewJob(resetSteps), Listen: li, runFile: runFile}, nil
}

// resetView is the reset in the wizard's state.
type ResetView struct {
	Phase    string    `json:"phase"`
	Error    string    `json:"error,omitempty"`
	Deadline time.Time `json:"deadline"`
	// PanelPort: the panel, which keeps running while nothing has been changed.
	PanelPort int          `json:"panel_port"`
	Previous  core.Config  `json:"previous"`
	Backup    string       `json:"backup,omitempty"`
	Job       core.JobView `json:"job"`
	// AutoInstall is when the wizard installs with the previous network and default settings by itself.
	AutoInstall *time.Time `json:"auto_install,omitempty"`
}

// resetState is the view for the wizard page; with s.mu held.
func (s *Server) ResetState() *ResetView {
	r := s.Reset
	if r == nil {
		return nil
	}
	v := &ResetView{Phase: r.phase, Error: r.err, Deadline: r.deadline, PanelPort: r.panel, Previous: r.previous,
		Backup: r.backup, Job: r.steps.View(0)}
	if r.phase == platform.ResetReady {
		if at, ok := s.autoInstallAt(); ok {
			v.AutoInstall = &at
		}
	}
	return v
}

// autoInstallAt is when the default installation starts: idleLimit after the reset or after the last failed
// installation, while none runs or succeeded. With s.mu held.
func (s *Server) autoInstallAt() (time.Time, bool) {
	from := s.Reset.purgedAt
	if s.job != nil {
		v := s.job.View(0)
		if !v.Done || v.OK {
			return time.Time{}, false
		}
		from = s.job.FinishedAt()
	}
	return from.Add(IdleLimit), true
}

// publishReset writes the phase to the run file, where the maintenance service reads it.
func (s *Server) publishReset() {
	s.mu.Lock()
	li := s.Reset.Listen
	li.Reset, li.ResetError = s.Reset.phase, s.Reset.err
	runFile := s.Reset.runFile
	s.mu.Unlock()
	// the run file holds the code: root only in every write, as when the wizard started
	if err := platform.WritePrivateJSON(runFile, li); err != nil {
		platform.StderrLogger{}.Logf("记录重置状态：%v", err)
	}
}

func (s *Server) setResetPhase(phase, msg string) {
	s.mu.Lock()
	s.Reset.phase, s.Reset.err = phase, msg
	switch phase {
	case platform.ResetReady:
		s.Reset.purgedAt = time.Now()
	case platform.ResetPurgeFailed:
		s.Reset.failedAt = time.Now()
	}
	s.mu.Unlock()
	s.publishReset()
}

// retryPurge tries the removal again from resetPurgeFailed (the data is backed up already: only the removal
// runs); false when the reset is not there. With s.opMu held.
func (s *Server) retryPurge() bool {
	s.mu.Lock()
	retry := s.Reset.phase == platform.ResetPurgeFailed && !s.closing
	if retry {
		s.Reset.phase, s.Reset.err = platform.ResetPurging, ""
	}
	s.mu.Unlock()
	if retry {
		s.publishReset()
		go s.purgeForReset()
	}
	return retry
}

// handleReset starts the reset: the browser has the code, so this is the user who confirmed it in the panel.
func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	if s.Reset == nil {
		platform.WriteErr(w, 404, "不是重置")
		return
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.retryPurge() {
		s.mu.Lock()
		v := s.ResetState()
		s.mu.Unlock()
		platform.WriteResp(w, 202, v)
		return
	}
	s.mu.Lock()
	phase, closing, late := s.Reset.phase, s.closing, time.Now().After(s.Reset.deadline)
	if phase == platform.ResetWaiting && !closing && !late {
		s.Reset.phase = platform.ResetBackingUp
	}
	s.mu.Unlock()
	switch {
	case phase != platform.ResetWaiting:
		s.mu.Lock()
		v := s.ResetState()
		s.mu.Unlock()
		platform.WriteResp(w, 200, v)
		return
	case closing || late:
		platform.WriteErr(w, 409, "重置已取消，未做任何更改")
		return
	}
	s.publishReset()
	go s.runReset()
	s.mu.Lock()
	v := s.ResetState()
	s.mu.Unlock()
	platform.WriteResp(w, 202, v)
}

// runReset backs the data up and takes atom off the machine. A failure before anything changed ends the wizard
// (the panel keeps running). A removal that did not complete leaves the wizard in resetPurgeFailed, from which
// the page tries it again; only a verified removal leads to a new installation.
func (s *Server) runReset() {
	p := s.ins.Paths
	j := s.Reset.steps
	refuse := func(err error) {
		j.Logf("重置没有开始：%v", err)
		j.Finish(err, 0)
		s.setResetPhase(platform.ResetFailed, err.Error()+"。未做任何更改")
		// let the page show it, then exit: the maintenance service has read it by then
		time.AfterFunc(10*time.Second, func() {
			s.mu.Lock()
			s.closing = true
			s.mu.Unlock()
			s.Stop(false)
		})
	}
	j.SetStep(0, "running")
	if _, err := platform.LoadChanges(p); err != nil {
		j.SetStep(0, "fail")
		refuse(err)
		return
	}
	// The panel's writes are drained and held off as for an upgrade (maintenance.holdWrites), until the old
	// installation is gone: a change made after the backup would be lost with the data.
	writes, err := platform.HoldPanelWrites(p, 30*time.Second)
	if err != nil {
		j.SetStep(0, "fail")
		refuse(fmt.Errorf("暂停面板的写入：%w", err))
		return
	}
	backup, err := core.BackupForReset(p, j)
	if err == nil {
		var plan core.ResetPlan
		if plan, err = core.PlanReset(p, s.Reset.previous, backup); err == nil {
			s.mu.Lock()
			s.Reset.backup, s.Reset.plan, s.Reset.writes = backup, plan, writes
			s.mu.Unlock()
		}
	} else {
		err = fmt.Errorf("备份数据：%w", err)
	}
	if err != nil {
		writes.Close()
		j.SetStep(0, "fail")
		refuse(err)
		return
	}
	j.SetStep(0, "ok")
	s.purgeForReset()
}

// purgeForReset takes atom off the machine (after the backup, and again for each retry from the page) and
// checks that it is gone before the wizard offers a new installation.
func (s *Server) purgeForReset() {
	p := s.ins.Paths
	j := s.Reset.steps
	s.mu.Lock()
	backup := s.Reset.backup
	s.mu.Unlock()
	j.SetStep(1, "running")
	s.setResetPhase(platform.ResetPurging, "")
	// The maintenance service records the reset before it is removed with the rest.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		var job platform.MaintenanceJob
		if platform.ReadJSON(p.Run(platform.MaintenanceRecord), &job) != nil || job.ID != s.Reset.jobID || job.Done {
			break
		}
	}
	warning, err := ResetUninstall(p, []string{filepath.Base(s.ins.PkgDir), "backup"}, j)
	if err == nil {
		err = core.VerifyPurged(p)
	}
	if err != nil {
		j.Logf("移除旧的安装没有完成：%v", err)
		j.SetStep(1, "fail")
		s.setResetPhase(platform.ResetPurgeFailed, fmt.Sprintf("移除旧的安装没有完成：%v。数据已备份在 %s；处理好之后可以重试", err, backup))
		return
	}
	if warning != "" {
		j.Warn("%s", warning)
	}
	j.SetStep(1, "ok")
	j.Finish(nil, 0)
	j.Logf("已重置，数据备份在 %s", backup)
	s.mu.Lock()
	if s.Reset.writes != nil {
		s.Reset.writes.Close() // the panel is gone with the rest
		s.Reset.writes = nil
	}
	s.mu.Unlock()
	s.setResetPhase(platform.ResetReady, "")
}

// resetIdle decides for the idle timer while the wizard resets: it keeps the wizard open (tries a removal that
// did not complete again, and starts the default installation when it is due) until an installation succeeded; a reset nobody asked for in time ends
// the wizard (closed). hold false: the normal rules apply.
func (s *Server) resetIdle() (closed, hold bool) {
	s.mu.Lock()
	phase, deadline, failedAt := s.Reset.phase, s.Reset.deadline, s.Reset.failedAt
	installed := s.job != nil && s.job.View(0).Done && s.job.View(0).OK
	at, due := time.Time{}, false
	if phase == platform.ResetReady {
		at, due = s.autoInstallAt()
	}
	s.mu.Unlock()
	switch phase {
	case platform.ResetWaiting:
		if time.Now().After(deadline) && s.RequestClose() {
			platform.StderrLogger{}.Logf("%d 分钟内没有浏览器打开安装向导，重置已取消", int(platform.ResetWait/time.Minute))
			s.Stop(false)
			return true, true
		}
	case platform.ResetPurgeFailed:
		if time.Since(failedAt) >= ResetRetryEvery {
			s.opMu.Lock()
			if s.retryPurge() {
				s.Reset.steps.Logf("自动重试移除旧的安装")
			}
			s.opMu.Unlock()
		}
	case platform.ResetReady:
		if installed {
			return false, false
		}
		if due && !time.Now().Before(at) {
			s.startDefaultInstall()
		}
	}
	return false, true
}

// startDefaultInstall installs with the previous network and the default settings (resetPlan).
func (s *Server) startDefaultInstall() {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.busyOrClosing() {
		return
	}
	s.mu.Lock()
	plan := s.Reset.plan
	job := core.NewJob(s.ins.StepNames())
	s.job = job
	s.mu.Unlock()
	go func() {
		job.Logf("重置后 %d 分钟内没有完成安装：按原来的网络设置和默认配置安装", int(IdleLimit/time.Minute))
		cfg := plan.Cfg
		cfg.LAN = slices.Clone(plan.Cfg.LAN)
		// A reset installs the default settings, never the old ones; this runs only in resetReady, which
		// purgeForReset reaches once the old installation was verified gone.
		cfg.KeepData = false
		if sys, _ := s.system(true); len(sys.Problems) > 0 {
			job.Finish(fmt.Errorf("%s", strings.Join(sys.Problems, "；")), 0)
			return
		}
		if err := core.FreeForDefault(s.ins.Paths, plan, job); err != nil {
			job.Logf("安装失败：%v", err)
			job.Finish(err, 0)
			return
		}
		if errs := s.ValidateConfig(&cfg); len(errs) > 0 {
			err := fmt.Errorf("原来的网络设置不能用（%s）：%s", errs[0].Field, errs[0].Msg)
			job.Logf("安装失败：%v", err)
			job.Finish(err, 0)
			return
		}
		s.ins.RunInstall(cfg, job)
	}()
}
