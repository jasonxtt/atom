package maintenance

import (
	"atom-installer/internal/core"
	"atom-installer/internal/platform"
	"atom-installer/internal/release"
	"context"
	"crypto/ed25519"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

var (
	OSReleasePath = "/etc/os-release"
	HostArch      = func() string { return runtime.GOARCH }
	HostAMD64V3   = platform.CPUAMD64V3
)

func (m *Service) runUpdate(st *platform.InstallState, job platform.MaintenanceJob, operation *os.File) {
	if err := m.update(st, job, operation); err != nil {
		current := m.Snapshot()
		if current.Blocking {
			m.rollback(current, err)
		} else {
			m.Failed(err)
		}
	}
}

func (m *Service) runOfflineUpgrade(st *platform.InstallState, job platform.MaintenanceJob, stage, archive string, pubKey ed25519.PublicKey, operation *os.File) {
	if err := m.offlineUpgrade(st, job, stage, archive, pubKey, operation); err != nil {
		current := m.Snapshot()
		if current.Blocking {
			m.rollback(current, err)
		} else {
			m.Failed(err)
		}
	}
}

func (m *Service) offlineUpgrade(st *platform.InstallState, job platform.MaintenanceJob, stage, archive string, pubKey ed25519.PublicKey, operation *os.File) error {
	osRelease, err := os.ReadFile(OSReleasePath)
	if err != nil {
		return err
	}
	arch := HostArch()
	plat, err := release.UpdatePlatform(arch, platform.ParseOSRelease(string(osRelease))["ID"])
	if err != nil {
		return err
	}
	expectedLibc := "glibc"
	if plat != arch {
		expectedLibc = "musl"
	}

	extractDir := filepath.Join(stage, "extracted")
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return err
	}
	if err := platform.ExtractPackageArchive(archive, extractDir); err != nil {
		return err
	}
	_ = os.Remove(archive)

	entries, err := os.ReadDir(extractDir)
	if err != nil {
		return err
	}
	if len(entries) != 1 || !entries[0].IsDir() || !strings.HasPrefix(entries[0].Name(), "atom-") {
		return fmt.Errorf("离线安装包结构无效")
	}
	pkg := filepath.Join(extractDir, entries[0].Name())

	signedPkg, err := release.VerifyPackageDir(pkg, pubKey)
	if err != nil {
		return err
	}
	if entries[0].Name() != "atom-"+signedPkg.Version {
		return fmt.Errorf("离线安装包目录名与签名版本不符")
	}
	var pkgManifest struct {
		Version string `json:"version"`
		Arch    string `json:"arch"`
		Variant string `json:"variant"`
		Libc    string `json:"libc"`
	}
	if err := platform.ReadJSON(filepath.Join(pkg, "manifest.json"), &pkgManifest); err != nil {
		return fmt.Errorf("离线安装包缺少有效的 manifest.json")
	}
	if pkgManifest.Version != signedPkg.Version || pkgManifest.Arch != signedPkg.Arch ||
		pkgManifest.Variant != signedPkg.Variant || pkgManifest.Libc != signedPkg.Libc {
		return fmt.Errorf("离线安装包 manifest.json 与签名信息不符")
	}
	if signedPkg.Arch != arch || signedPkg.Libc != expectedLibc {
		return fmt.Errorf("离线安装包平台不匹配（包为 %s/%s，本机需要 %s/%s）", signedPkg.Arch, signedPkg.Libc, arch, expectedLibc)
	}
	if signedPkg.Variant == "v3" && (arch != "amd64" || !HostAMD64V3()) {
		return fmt.Errorf("离线安装包为 amd64-v3 版本，当前机器 CPU 不支持 x86-64-v3（AVX2），请改用标准 amd64 安装包")
	}
	curVariant := core.InstalledVariant(m.paths)
	if !core.IsUpgradeTarget(signedPkg.Version, signedPkg.Variant, st.Version, curVariant) {
		return fmt.Errorf("离线包版本 %s 不高于当前版本 %s（同版本重装或降级请使用命令行 --force）", signedPkg.Version, st.Version)
	}
	if err := m.Change(func(job *platform.MaintenanceJob) {
		job.Version = signedPkg.Version
		job.Variant = signedPkg.Variant
	}); err != nil {
		return err
	}
	return m.commitValidatedPackage(st, pkg, signedPkg.Version, stage, operation)
}

func (m *Service) update(st *platform.InstallState, job platform.MaintenanceJob, operation *os.File) error {
	p := m.paths
	log := platform.StderrLogger{}
	settings, _ := core.InstalledProxySettings(p, st.PanelPort)
	sources := release.UpdateSources(settings.MixedPort)
	route := "latest/download/"
	if job.Kind == "upgrade" {
		route = "download/v" + job.Version + "/"
	}
	rel, err := release.FetchUpdateRelease(release.ReleaseBase+route+release.UpdateManifestName, job.Version, sources, log, m.currentSource)
	if err != nil {
		return err
	}
	osRelease, err := os.ReadFile(OSReleasePath)
	if err != nil {
		return err
	}
	arch := HostArch()
	distro := platform.ParseOSRelease(string(osRelease))["ID"]
	asset, targetVariant, expectedLibc, err := release.ResolveUpdateAsset(rel, arch, distro, arch == "amd64" && HostAMD64V3())
	if err != nil {
		return err
	}
	if lite, ok := rel.Lite[release.PackagePlatform(arch, targetVariant, expectedLibc)]; ok {
		asset = lite // the new installer downloads the kernel in use
	}
	curVariant := core.InstalledVariant(p)
	if job.Kind == "check" {
		if err := m.Change(func(job *platform.MaintenanceJob) {
			if core.IsUpgradeTarget(rel.Version, targetVariant, st.Version, curVariant) {
				job.Version = rel.Version
				job.Variant = targetVariant
			}
		}); err != nil {
			return err
		}
		return m.Finish("success", nil)
	}
	if !core.IsUpgradeTarget(rel.Version, targetVariant, st.Version, curVariant) {
		return fmt.Errorf("当前已是最新版本")
	}

	stage, err := os.MkdirTemp(p.Run(""), "update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	archive := filepath.Join(stage, asset.Name)
	if err := m.Change(func(job *platform.MaintenanceJob) {
		job.Phase = "downloading"
		job.Variant = targetVariant
	}); err != nil {
		return err
	}
	if err := release.FetchUpdatePackage(release.ReleaseBase+route+asset.Name, archive, asset, sources, log, m.currentSource); err != nil {
		return err
	}
	if err := m.Change(func(job *platform.MaintenanceJob) { job.Phase = "validating" }); err != nil {
		return err
	}
	if err := platform.ExtractPackageArchive(archive, stage); err != nil {
		return err
	}
	_ = os.Remove(archive)
	pkg := filepath.Join(stage, "atom-"+rel.Version)
	var pkgManifest struct {
		Version string `json:"version"`
		Arch    string `json:"arch"`
		Variant string `json:"variant"`
		Libc    string `json:"libc"`
	}
	if err := platform.ReadJSON(filepath.Join(pkg, "manifest.json"), &pkgManifest); err != nil {
		return err
	}
	if pkgManifest.Version != rel.Version || pkgManifest.Arch != arch ||
		pkgManifest.Variant != targetVariant || pkgManifest.Libc != expectedLibc {
		return fmt.Errorf("升级包内部的版本或平台与发布清单不符")
	}
	return m.commitValidatedPackage(st, pkg, rel.Version, stage, operation)
}

func (m *Service) commitValidatedPackage(st *platform.InstallState, pkg, targetVersion, stage string, operation *os.File) error {
	p := m.paths
	log := platform.StderrLogger{}
	ins := &core.Installer{Paths: p, Version: targetVersion, PkgDir: pkg}
	if _, err := platform.LoadChanges(p); err != nil {
		return err
	}

	// Drain panel writes before the candidate checks the data it will actually
	// start with. A crash after the backup is committed is handled by recover.
	writes, err := m.holdWrites()
	if err != nil {
		return err
	}
	defer writes.Close()
	if err := core.CheckLegacyTor(p); err != nil {
		return err
	}
	if err := ins.CheckUpgradeConfig(st.PanelPort, log); err != nil {
		return err
	}
	// Check the nested WebUI archive before activation as well.
	if err := platform.InstallWebUI(filepath.Join(pkg, "atom-webui.tar.gz"), filepath.Join(stage, "ui-check")); err != nil {
		return err
	}
	backup := core.BackupPath(p, st.Version)
	if err := m.begin(ins, backup, nil); err != nil {
		return err
	}
	if err := applyUpdatePackage(p, pkg, operation); err != nil {
		m.rollback(m.Snapshot(), err)
		return nil
	}
	if err := platform.RunCmd(log, 30*time.Second, "sync"); err != nil {
		m.rollback(m.Snapshot(), err)
		return nil
	}
	st.Version, st.UpdatedAt = ins.Version, time.Now()
	if err := platform.WriteJSON(p.State(), st); err != nil {
		m.rollback(m.Snapshot(), err)
		return nil
	}
	m.mu.Lock()
	m.reloading = true
	m.mu.Unlock()
	if err := m.Finish("success", nil); err != nil {
		m.mu.Lock()
		m.reloading = false
		m.mu.Unlock()
		m.rollback(m.Snapshot(), err)
		return nil
	}
	core.PruneBackups(p.Backup(), 3)
	// Drop this work directory before replacing the current process.
	os.RemoveAll(stage)
	m.reload <- struct{}{}
	return nil
}

// Use the new installer's templates and apply logic. The inherited file keeps
// competing operations out even if the supervising maintenance process dies.
func applyUpdatePackage(p platform.Paths, pkg string, operation *os.File) error {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(pkg, "bin", "atom-installer"), "apply-panel-upgrade", pkg)
	cmd.Env = append(os.Environ(), "ATOM_ROOT="+p.Root, "ATOM_UNIT_DIR="+p.UnitDir)
	cmd.ExtraFiles = []*os.File{operation}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("候选 Atom 安装或自检失败：%w（详情见维护服务日志）", err)
	}
	return nil
}

func CmdApplyPanelUpgrade(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("没有候选安装包")
	}
	p := platform.DefaultPaths()
	var job platform.MaintenanceJob
	if err := platform.ReadJSON(p.Run(platform.MaintenanceRecord), &job); err != nil || job.Kind != "upgrade" || job.Phase != "applying" {
		return fmt.Errorf("没有进行中的升级事务")
	}
	lock, err := platform.AdoptOperationLock(p, 3)
	if err != nil {
		return err
	}
	defer lock.Close()
	st, err := platform.LoadState(p)
	if err != nil {
		return err
	}
	ins, err := core.NewInstaller(p, args[0])
	if err != nil {
		return err
	}
	if ins.Version != job.Version || !core.IsUpgradeTarget(ins.Version, ins.Variant, st.Version, core.InstalledVariant(p)) {
		return fmt.Errorf("候选包和升级事务不匹配")
	}
	log := platform.StderrLogger{}
	if err := ins.ApplyUpgrade(st, platform.FileSHA256(p.Bin("sing-box")), log); err != nil {
		return err
	}
	if err := p.WriteMaintenanceService(log); err != nil {
		return err
	}
	if err := MaintenanceHealthy(p, st.PanelPort, log); err != nil {
		return err
	}
	return PanelReady(p, st.PanelPort, true)
}

func PanelReady(p platform.Paths, port int, requireUI bool) error {
	api := core.NewAPIClient(port, p.Data())
	api.HTTP.Timeout = 4 * time.Second
	api.Base = strings.TrimSuffix(api.Base, "/atom")
	var health struct {
		Ready bool `json:"ready"`
		UI    []struct {
			Name    string `json:"name"`
			Mounted bool   `json:"mounted"`
		} `json:"external_ui"`
	}
	if err := api.CallOnce("GET", "/system/health", nil, &health); err != nil {
		return err
	}
	if !health.Ready {
		return fmt.Errorf("DNS 服务未就绪")
	}
	if !requireUI {
		return nil
	}
	for _, entry := range health.UI {
		if entry.Name == "main" && entry.Mounted {
			return nil
		}
	}
	return fmt.Errorf("候选版本的面板未挂载")
}

func MaintenanceHealthy(p platform.Paths, port int, log platform.Logger) error {
	api := core.NewAPIClient(port, p.Data())
	api.HTTP.Timeout = 4 * time.Second
	if _, err := api.WaitStatus(45*time.Second, func(s *core.APIStatus) bool {
		return s.SingBox.Running && s.SingBox.InSync
	}); err != nil {
		return fmt.Errorf("DNS 管理接口未就绪或代理配置未同步：%w", err)
	}
	if err := platform.RequireServicesActive(p.Init(), p); err != nil {
		return err
	}
	ls, err := platform.Listeners()
	if err != nil {
		return err
	}
	var tcp, udp bool
	for _, listener := range ls {
		if listener.Port == 53 && listener.Proc == "atomdns" {
			tcp = tcp || listener.Proto == "tcp"
			udp = udp || listener.Proto == "udp"
		}
	}
	if !tcp || !udp {
		return fmt.Errorf("DNS 未同时监听 TCP 和 UDP 53 端口")
	}
	if err := PanelReady(p, port, false); err != nil {
		return err
	}
	log.Logf("DNS 已就绪，代理内核配置已同步")
	return nil
}

func RestoreMaintenanceBackup(ins *core.Installer, backup string, network bool, log platform.Logger) error {
	var st platform.InstallState
	if err := platform.ReadJSON(filepath.Join(backup, "etc", "install.json"), &st); err != nil {
		return err
	}
	p := ins.Paths
	for _, name := range []string{platform.DNSUnitName, platform.SingBoxUnitName, platform.MihomoUnitName, platform.Ref1ndUnitName} {
		if p.Init().IsActive(name) == "active" {
			if err := p.Init().Stop(log, name); err != nil {
				return err
			}
		}
	}
	var trial, old platform.Changes
	if network {
		if err := platform.ReadJSON(filepath.Join(backup, "etc", "changes.json"), &old); err != nil {
			return err
		}
		trialPath := filepath.Join(backup, "trial-changes.json")
		if err := platform.ReadJSON(trialPath, &trial); os.IsNotExist(err) {
			next, err := platform.LoadChanges(p)
			if err != nil {
				return err
			}
			trial = *next
			// Keep the trial's ownership records for recovery retries even
			// after restoreBackup puts the old changes.json back.
			if err := platform.WriteJSON(trialPath, trial); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		rc := core.ReconfigureRun{OldSt: st, OldCh: old}
		undo := trial
		rc.UndoAdditions(&undo, log)
	}
	if err := ins.RestoreBackup(backup, st.PanelPort, log); err != nil {
		return err
	}
	if err := MaintenanceHealthy(p, st.PanelPort, log); err != nil {
		return err
	}
	if network {
		if err := checkRestoredNetwork(st, old, trial); err != nil {
			return err
		}
	}
	return platform.RunCmd(log, 30*time.Second, "sync")
}

func checkRestoredNetwork(st platform.InstallState, old, trial platform.Changes) error {
	if st.Topology != "gateway" && trial.IPForwardBefore != "" && old.IPForwardBefore == "" {
		for _, table := range [][]string{{"inet", "atom_wan"}, {"ip", "atom_nat"}} {
			if _, err := platform.QuietCmd("nft", "list", "table", table[0], table[1]); err == nil {
				return fmt.Errorf("试用防火墙表 %s 未移除", table[1])
			}
		}
		forward, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
		if err != nil || strings.TrimSpace(string(forward)) != trial.IPForwardBefore {
			return fmt.Errorf("ip_forward 没有恢复到试用前的值")
		}
	}
	if st.ReplyVia == "" && trial.Reply {
		rules, err := platform.QuietCmd("ip", "rule", "show")
		if err != nil || strings.Contains(rules, "fwmark "+platform.ReplyMark+" lookup "+platform.ReplyTable) {
			return fmt.Errorf("试用的回包策略未移除")
		}
	}
	for _, r := range trial.Routes {
		if slices.Contains(old.Routes, r) {
			continue
		}
		out, err := platform.QuietCmd("ip", "-4", "route", "show", "exact", r.Net)
		if err != nil || core.Mine([]platform.ClientRoute{r}, r.Net, out) {
			return fmt.Errorf("试用路由 %s 未移除", r.Net)
		}
	}
	return nil
}
