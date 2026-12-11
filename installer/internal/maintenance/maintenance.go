package maintenance

import (
	"atom-installer/internal/core"
	"atom-installer/internal/platform"
	"atom-installer/internal/release"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Service struct {
	paths     platform.Paths
	mu        sync.Mutex
	job       *platform.MaintenanceJob
	confirm   chan struct{}
	reload    chan struct{}
	reloading bool
	uploading bool
}

func (m *Service) Save(job platform.MaintenanceJob) error {
	job.Updated = time.Now()
	data, err := json.Marshal(job)
	if err == nil {
		err = platform.WriteFile(m.paths.Run(platform.MaintenanceRecord), data, 0o600, true)
	}
	if err == nil {
		m.job = &job
	}
	return err
}

func (m *Service) Change(edit func(*platform.MaintenanceJob)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	job := *m.job
	edit(&job)
	return m.Save(job)
}

func (m *Service) currentSource(source string) {
	if err := m.Change(func(job *platform.MaintenanceJob) { job.Source = source }); err != nil {
		platform.StderrLogger{}.Logf("记录下载来源：%v", err)
	}
}

func (m *Service) Finish(phase string, failure error) error {
	return m.Change(func(job *platform.MaintenanceJob) {
		job.Done, job.Phase = true, phase
		job.Blocking = phase == "recovery_failed"
		job.Deadline = nil
		job.Error = ""
		if failure != nil {
			job.Error = failure.Error()
		}
	})
}

func (m *Service) Failed(failure error) {
	platform.StderrLogger{}.Logf("维护任务：%v", failure)
	if err := m.Finish("failed", failure); err != nil {
		platform.StderrLogger{}.Logf("保存任务结果：%v", err)
	}
}

func (m *Service) Overview(w http.ResponseWriter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, err := platform.LoadState(m.paths)
	if err != nil || !st.Complete {
		platform.WriteErr(w, 503, "没有已完成的 Atom 安装")
		return
	}
	stVersion := st.Version
	stVariant := core.InstalledVariant(m.paths)
	if m.job != nil && m.job.Blocking && m.job.Backup != "" {
		var old platform.InstallState
		if platform.ReadJSON(filepath.Join(m.paths.Backup(), m.job.Backup, "etc", "install.json"), &old) == nil {
			stVersion = old.Version
		}
		var oldManifest platform.Manifest
		if platform.ReadJSON(filepath.Join(m.paths.Backup(), m.job.Backup, "share", "manifest.json"), &oldManifest) == nil {
			stVariant = oldManifest.Variant
		}
	}
	view := map[string]any{"version": stVersion, "online": release.UpdatePublicKey() != ""}
	if stVariant != "" {
		view["variant"] = stVariant
	}
	if m.job != nil {
		view["job"] = m.job
	}
	platform.WriteResp(w, 200, view)
}

func (m *Service) Handler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == "POST" && r.URL.Path == "/upgrade/upload" {
		m.startOfflineUpgrade(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	switch {
	case r.Method == "GET" && r.URL.Path == "/":
		m.Overview(w)
	case r.Method == "GET" && r.URL.Path == "/network":
		m.Network(w)
	case r.Method == "GET" && r.URL.Path == "/services":
		m.Services(w)
	case r.Method == "POST" && r.URL.Path == "/restart":
		m.RestartService(w, r)
	case r.Method == "POST" && r.URL.Path == "/confirm":
		m.ConfirmNetwork(w, r)
	case r.Method == "POST" && (r.URL.Path == "/check" || r.URL.Path == "/upgrade" || r.URL.Path == "/network" || r.URL.Path == "/reset" || r.URL.Path == "/kernel"):
		m.Start(w, r)
	default:
		platform.WriteErr(w, 404, "没有这个维护接口")
	}
}

func DecodeMaintenance(r *http.Request, out any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("请求包含额外数据")
	}
	return nil
}

func (m *Service) Start(w http.ResponseWriter, r *http.Request) {
	kind := strings.TrimPrefix(r.URL.Path, "/")
	var upgrade struct {
		Version string `json:"version"`
	}
	var network networkRequest
	var kernel struct {
		Name string `json:"name"`
	}
	switch kind {
	case "check":
		if DecodeMaintenance(r, &struct{}{}) != nil {
			platform.WriteErr(w, 400, "无效的检查请求")
			return
		}
	case "reset":
		if DecodeMaintenance(r, &struct{}{}) != nil {
			platform.WriteErr(w, 400, "无效的重置请求")
			return
		}
	case "upgrade":
		if DecodeMaintenance(r, &upgrade) != nil || !release.ReleaseVersion.MatchString(upgrade.Version) {
			platform.WriteErr(w, 400, "无效的升级版本")
			return
		}
	case "network":
		if DecodeMaintenance(r, &network) != nil {
			platform.WriteErr(w, 400, "无效的网络配置")
			return
		}
	case "kernel":
		if DecodeMaintenance(r, &kernel) != nil || !slices.Contains(release.Kernels, kernel.Name) {
			platform.WriteErr(w, 400, "无效的内核")
			return
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reloading || m.uploading || (m.job != nil && (!m.job.Done || m.job.Blocking)) {
		platform.WriteErr(w, 409, "已有维护任务进行中或等待恢复")
		return
	}
	lock, err := platform.OperationLock(m.paths)
	if err != nil {
		platform.WriteErr(w, 409, err.Error())
		return
	}
	started := false
	defer func() {
		if !started {
			lock.Close()
		}
	}()
	st, err := platform.LoadState(m.paths)
	if err != nil || !st.Complete {
		platform.WriteErr(w, 503, "没有已完成的 Atom 安装")
		return
	}
	if kind == "upgrade" {
		cmp := core.CompareVersions(upgrade.Version, st.Version)
		canUpgradeToV3 := cmp == 0 && HostArch() == "amd64" && HostAMD64V3() && core.InstalledVariant(m.paths) != "v3"
		if cmp < 0 || (cmp == 0 && !canUpgradeToV3) {
			platform.WriteErr(w, 409, "请选择比当前版本更新的正式发布")
			return
		}
	}
	if kind == "reset" && platform.WizardRunning(m.paths) {
		platform.WriteErr(w, 409, "安装向导已在运行，请先关闭它")
		return
	}

	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		platform.WriteErr(w, 500, "无法创建维护任务")
		return
	}
	job := platform.MaintenanceJob{ID: hex.EncodeToString(random[:]), Kind: kind, Phase: "checking", Version: upgrade.Version}
	if kind == "reset" {
		job.Phase = "preparing"
	}
	if kind == "kernel" {
		job.Phase, job.Version, job.Kernel = "downloading", st.Version, kernel.Name
	}
	if kind == "network" {
		if network.Revision != networkRevision(st) {
			platform.WriteErr(w, 409, "网络配置已更新，请重新读取")
			return
		}
		prepareNetworkJob(&job, st, &network)
	}
	if err := m.Save(job); err != nil {
		platform.WriteErr(w, 500, "无法记录维护任务")
		return
	}
	started = true
	go func() {
		defer lock.Close()
		switch kind {
		case "network":
			m.runNetwork(st, network)
		case "check", "upgrade":
			m.runUpdate(st, job, lock)
		case "reset":
			m.RunReset(st, lock)
		case "kernel":
			m.runKernel(st, kernel.Name)
		}
	}()
	platform.WriteResp(w, 202, m.job)
}

func sanitizeUploadFilename(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	raw = strings.ReplaceAll(raw, "\\", "/")
	if idx := strings.LastIndex(raw, "/"); idx >= 0 {
		raw = raw[idx+1:]
	}
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if b.Len()+len(string(r)) > 96 {
			break
		}
		b.WriteRune(r)
	}
	name := strings.TrimSpace(b.String())
	if name == "." || name == ".." {
		return ""
	}
	return name
}

func (m *Service) startOfflineUpgrade(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(10 * time.Minute))
	_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Minute))

	pubKey, err := release.DecodeUpdatePublicKey()
	if err != nil {
		platform.WriteErr(w, 400, err.Error())
		return
	}
	if r.ContentLength == 0 {
		platform.WriteErr(w, 400, "请先选择离线安装包")
		return
	}
	if r.ContentLength > release.MaxUploadPackage {
		platform.WriteErr(w, 400, "离线安装包超过大小限制（最大 256 MB）")
		return
	}

	m.mu.Lock()
	if m.reloading || m.uploading || (m.job != nil && (!m.job.Done || m.job.Blocking)) {
		m.mu.Unlock()
		platform.WriteErr(w, 409, "已有维护任务进行中或等待恢复")
		return
	}
	lock, err := platform.OperationLock(m.paths)
	if err != nil {
		m.mu.Unlock()
		platform.WriteErr(w, 409, err.Error())
		return
	}
	st, err := platform.LoadState(m.paths)
	if err != nil || !st.Complete {
		lock.Close()
		m.mu.Unlock()
		platform.WriteErr(w, 503, "没有已完成的 Atom 安装")
		return
	}
	m.uploading = true
	m.mu.Unlock()

	started := false
	var stage string
	defer func() {
		if !started {
			m.mu.Lock()
			m.uploading = false
			m.mu.Unlock()
			if stage != "" {
				_ = os.RemoveAll(stage)
			}
			lock.Close()
		}
	}()

	if err := os.MkdirAll(m.paths.Run(""), 0o755); err != nil {
		platform.WriteErr(w, 500, "无法准备临时目录")
		return
	}
	stage, err = os.MkdirTemp(m.paths.Run(""), "update-upload-")
	if err != nil {
		platform.WriteErr(w, 500, "无法创建临时目录")
		return
	}
	archive := filepath.Join(stage, "package.tar.gz")
	f, err := os.OpenFile(archive, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		platform.WriteErr(w, 500, "无法写入离线安装包")
		return
	}
	limited := http.MaxBytesReader(w, r.Body, release.MaxUploadPackage)
	n, copyErr := io.Copy(f, limited)
	closeErr := f.Close()
	if copyErr != nil {
		var maxErr *http.MaxBytesError
		if errors.As(copyErr, &maxErr) {
			platform.WriteErr(w, 400, "离线安装包超过大小限制（最大 256 MB）")
			return
		}
		platform.WriteErr(w, 400, fmt.Sprintf("接收离线安装包失败：%v", copyErr))
		return
	}
	if closeErr != nil {
		platform.WriteErr(w, 500, fmt.Sprintf("保存离线安装包失败：%v", closeErr))
		return
	}
	if n == 0 {
		platform.WriteErr(w, 400, "上传的离线安装包为空")
		return
	}

	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		platform.WriteErr(w, 500, "无法创建维护任务")
		return
	}
	source := "本地离线包"
	if name := sanitizeUploadFilename(r.Header.Get("X-Atom-Filename")); name != "" {
		source = "离线包 · " + name
	}
	job := platform.MaintenanceJob{
		ID:     hex.EncodeToString(random[:]),
		Kind:   "upgrade",
		Phase:  "validating",
		Source: source,
	}

	m.mu.Lock()
	m.uploading = false
	if err := m.Save(job); err != nil {
		m.mu.Unlock()
		platform.WriteErr(w, 500, "无法记录维护任务")
		return
	}
	respJob := *m.job
	started = true
	m.mu.Unlock()

	go func() {
		defer lock.Close()
		defer os.RemoveAll(stage)
		m.runOfflineUpgrade(st, respJob, stage, archive, pubKey, lock)
	}()
	platform.WriteResp(w, 202, &respJob)
}

// holdWrites drains HTTP mutations already in progress. Later requests see
// either the exclusive lock or the durable transaction record.
func (m *Service) holdWrites() (*os.File, error) {
	for deadline := time.Now().Add(30 * time.Second); ; {
		lock, err := platform.ExclusiveLock(m.paths.Run(platform.PanelWriteLock), true)
		if !errors.Is(err, platform.ErrMaintenanceBusy) || time.Now().After(deadline) {
			return lock, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (m *Service) begin(ins *core.Installer, backup string, prepare func(*platform.MaintenanceJob)) error {
	if err := ins.MakeBackup(backup); err != nil {
		return fmt.Errorf("备份：%w", err)
	}
	if err := platform.SyncBackup(backup); err != nil {
		return fmt.Errorf("同步备份：%w", err)
	}
	return m.Change(func(job *platform.MaintenanceJob) {
		job.Backup = filepath.Base(backup)
		job.Blocking, job.Phase = true, "applying"
		if prepare != nil {
			prepare(job)
		}
	})
}

func (m *Service) rollback(job platform.MaintenanceJob, failure error) {
	log := platform.StderrLogger{}
	log.Logf("维护任务失败，恢复备份：%v", failure)
	if err := m.Change(func(job *platform.MaintenanceJob) { job.Phase = "restoring" }); err != nil {
		log.Logf("记录恢复状态：%v", err)
	}
	backup := filepath.Join(m.paths.Backup(), job.Backup)
	var restoreErr error
	if job.Backup == "" || !core.BackupName.MatchString(job.Backup) {
		restoreErr = fmt.Errorf("备份记录无效")
	} else {
		ins := &core.Installer{Paths: m.paths}
		restoreErr = RestoreMaintenanceBackup(ins, backup, job.Kind == "network", log)
	}
	phase := "restored"
	if restoreErr != nil {
		phase = "recovery_failed"
		failure = fmt.Errorf("%v；恢复失败：%w", failure, restoreErr)
	}
	if err := m.Finish(phase, failure); err != nil {
		log.Logf("记录恢复结果：%v", err)
	}
}

func (m *Service) Snapshot() platform.MaintenanceJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return *m.job
}

func (m *Service) Recover() error {
	var job platform.MaintenanceJob
	if err := platform.ReadJSON(m.paths.Run(platform.MaintenanceRecord), &job); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	m.job = &job
	if job.Done && !job.Blocking {
		return nil
	}
	if job.Kind == "reset" {
		return m.recoverReset()
	}
	failure := fmt.Errorf("维护服务中断，任务未完成")
	if job.Blocking {
		deadline := time.Now().Add(3 * time.Minute)
		for {
			lock, err := platform.OperationLock(m.paths)
			if err == nil {
				defer lock.Close()
				break
			}
			if !errors.Is(err, platform.ErrMaintenanceBusy) || time.Now().After(deadline) {
				return err
			}
			time.Sleep(time.Second)
		}
		m.rollback(job, failure)
		return nil
	}
	return m.Finish("failed", failure)
}

func Serve(p platform.Paths) error {
	m := New(p)
	if err := os.MkdirAll(p.Run(""), 0o755); err != nil {
		return err
	}
	instance, err := platform.ExclusiveLock(p.Run("maintenance-process.lock"), true)
	if err != nil {
		return err
	}
	defer instance.Close()
	// This file must exist before the panel can take shared mutation locks.
	f, err := os.OpenFile(p.Run(platform.PanelWriteLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	if err := m.Recover(); err != nil {
		return err
	}
	if stale, err := filepath.Glob(p.Run("update-*")); err == nil {
		for _, dir := range stale {
			_ = os.RemoveAll(dir)
		}
	}
	socket := p.Run(platform.MaintenanceSocket)
	os.Remove(socket)
	oldMask := syscall.Umask(0o177)
	listener, err := net.Listen("unix", socket)
	syscall.Umask(oldMask)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0o600); err != nil {
		return err
	}
	server := &http.Server{
		Handler: http.HandlerFunc(m.Handler), ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 10 * time.Second,
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-m.reload:
		server.Close()
		<-done
		in := p.Bin("atom-installer")
		return syscall.Exec(in, []string{in, "maintenance"}, os.Environ())
	}
}

// New creates a maintenance Service for p.
func New(p platform.Paths) *Service {
	return &Service{paths: p, reload: make(chan struct{}, 1)}
}

// Paths returns the configured Paths.
func (m *Service) Paths() platform.Paths { return m.paths }

// CurrentJob returns a snapshot copy of the active maintenance job, or nil.
func (m *Service) CurrentJob() *platform.MaintenanceJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.job == nil {
		return nil
	}
	job := *m.job
	return &job
}

// SetJob replaces the active maintenance job (for tests).
func (m *Service) SetJob(job *platform.MaintenanceJob) {
	m.mu.Lock()
	m.job = job
	m.mu.Unlock()
}

// StartContainerReset launches a reset wizard inside the container runtime (registered by package container).
var StartContainerReset func(p platform.Paths, id string) error
