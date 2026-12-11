package core

import (
	"atom-installer/internal/platform"
	"atom-installer/internal/release"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// keepShipped keeps the shipped configuration, WebUI and manifest of the version being installed in share/;
// a reset installs from them again, together with the programs in bin/.
func (ins *Installer) KeepShipped() error {
	p := ins.Paths
	share := p.Shipped()
	if filepath.Clean(ins.PkgDir) == share {
		return nil
	}
	next := share + ".new"
	os.RemoveAll(next)
	err := func() error {
		if err := platform.CopyTree(filepath.Join(ins.PkgDir, "config"), filepath.Join(next, "config")); err != nil {
			return err
		}
		if err := platform.CopyFileAtomic(filepath.Join(ins.PkgDir, "atom-webui.tar.gz"), filepath.Join(next, "atom-webui.tar.gz"), 0o644); err != nil {
			return err
		}
		m := platform.Manifest{Version: ins.Version, Variant: ins.Variant}
		if data, err := os.ReadFile(filepath.Join(ins.PkgDir, "manifest.json")); err == nil {
			return platform.WriteFileAtomic(filepath.Join(next, "manifest.json"), data, 0o644)
		}
		return platform.WriteJSON(filepath.Join(next, "manifest.json"), m)
	}()
	if err != nil {
		os.RemoveAll(next)
		return err
	}
	old := share + ".old"
	os.RemoveAll(old)
	if _, err := os.Lstat(share); err == nil {
		if err := os.Rename(share, old); err != nil {
			os.RemoveAll(next)
			return err
		}
	}
	if err := os.Rename(next, share); err != nil {
		os.Rename(old, share)
		return err
	}
	os.RemoveAll(old)
	return nil
}

// prepareResetPackage assembles an unpacked package of the installed version under the root (pkg.reset-*, which
// the wizard removes when it exits): the programs from bin/, the rest from share/.
func PrepareResetPackage(p platform.Paths, ver string) (string, error) {
	var m platform.Manifest
	if err := platform.ReadJSON(filepath.Join(p.Shipped(), "manifest.json"), &m); err != nil {
		return "", fmt.Errorf("没有找到已安装版本的安装包副本，请先升级一次或重新运行安装命令（%v）", err)
	}
	if m.Version != ver {
		return "", fmt.Errorf("安装包副本的版本 %s 与已安装的 %s 不一致", m.Version, ver)
	}
	dir, err := os.MkdirTemp(p.Root, "pkg.reset-")
	if err != nil {
		return "", err
	}
	err = func() error {
		if err := platform.CopyTree(filepath.Join(p.Shipped(), "config"), filepath.Join(dir, "config")); err != nil {
			return err
		}
		for _, f := range []string{"atom-webui.tar.gz", "manifest.json"} {
			if err := platform.CopyFileAtomic(filepath.Join(p.Shipped(), f), filepath.Join(dir, f), 0o644); err != nil {
				return err
			}
		}
		for _, name := range InstalledBinaries {
			src := p.Bin(name)
			if _, err := os.Stat(src); os.IsNotExist(err) && slices.Contains(release.Kernels, name) { // the wizard downloads it
				continue
			}
			if err := platform.CopyFileAtomic(src, filepath.Join(dir, "bin", name), 0o755); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	}()
	if err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("准备安装包：%w", err)
	}
	return dir, nil
}

func VerifyPurged(p platform.Paths) error {
	if p.Container {
		return VerifyPurgedContainer(p)
	}
	left := []string{p.Data(), platform.DataMarker(p), p.State(), filepath.Join(p.Root, "bin"), p.Shipped(), p.Lib("")}
	if p.UnitDir != "" {
		left = append(left, p.UnitFile(platform.MaintenanceUnitName), p.DNSUnit(), p.SingBoxUnit(), p.MihomoUnit(), p.Ref1ndUnit())
	}
	var found []string
	for _, f := range left {
		if _, err := os.Lstat(f); err == nil || !os.IsNotExist(err) {
			found = append(found, f)
		}
	}
	if len(found) > 0 {
		return fmt.Errorf("仍然存在：%s", strings.Join(found, "、"))
	}
	// an old service still running would keep port 53 from the new installation; the check is bounded too
	ctx, cancel := context.WithTimeout(context.Background(), platform.ServiceStopWait)
	defer cancel()
	return CheckStopped(ctx, p)
}

// backupForReset copies the data and the install records to backup/reset-<time>/. The name is not one that
// pruneBackups knows: the copy stays until the user removes it (or uninstalls).
func BackupForReset(p platform.Paths, log platform.Logger) (string, error) {
	copyData := func(dir string) error { return platform.CopyTree(p.Data(), dir) }
	if p.Container { // the backups are inside the data directory: not a part of what is copied
		copyData = func(dir string) error { return platform.CopyTreeExcept(p.Data(), dir, KeptByReset(p)) }
	}
	dir := filepath.Join(p.Backup(), "reset-"+time.Now().Format(BackupTimeFormat))
	if _, err := os.Stat(dir); err == nil {
		dir += "-" + strconv.FormatInt(time.Now().UnixNano()%1e9, 10)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_, statErr := os.Stat(p.Data())
	if p.Container && statErr != nil && !os.IsNotExist(statErr) {
		return "", statErr // the data cannot be read: it is not deleted either
	}
	if p.Container {
		if err := RequireRealDirs(p); err != nil {
			return "", err
		}
	}
	if statErr == nil {
		if err := copyData(filepath.Join(dir, "data")); err != nil {
			return "", err
		}
	}
	for _, f := range []string{p.State(), p.Changes()} {
		if _, err := os.Stat(f); err == nil {
			if err := platform.CopyFileAtomic(f, filepath.Join(dir, "etc", filepath.Base(f)), 0o600); err != nil {
				return "", err
			}
		}
	}
	if err := platform.SyncBackup(dir); err != nil {
		return "", err
	}
	log.Logf("数据 → %s", dir)
	return dir, nil
}

// resetPlan is the installation the wizard does by itself when nobody installs after the reset: the previous
// network (topology, interfaces, routes, panel port) and panel login, everything else default.
type ResetPlan struct {
	Cfg Config
	// freeResolved, FreeUnits: what the previous installation had freed port 53 from, freed again.
	FreeResolved bool
	FreeUnits    []string
}

func PlanReset(p platform.Paths, previous Config, backup string) (ResetPlan, error) {
	ch, err := platform.LoadChanges(p)
	if err != nil {
		return ResetPlan{}, err
	}
	cfg := previous
	cfg.LAN = slices.Clone(previous.LAN)
	cfg.Backend = "sing-box"
	cfg.MixedPort = DefaultMixed
	cfg.FillDefaults()
	if auth := filepath.Join(backup, "data", "webinfo", "atom_auth.json"); platform.FileExists(auth) {
		cfg.PanelAuth = auth
	}
	plan := ResetPlan{Cfg: cfg, FreeResolved: ch.ResolvedDropIn}
	for _, u := range ch.DisabledUnits {
		plan.FreeUnits = append(plan.FreeUnits, u.Unit)
	}
	return plan, nil
}

func FreeForDefault(p platform.Paths, plan ResetPlan, log platform.Logger) error {
	if p.Container { // the container has no one else on port 53
		return nil
	}
	occ, err := platform.PortOccupants(53)
	if err != nil {
		return err
	}
	if len(occ) == 0 {
		return nil
	}
	for _, o := range occ {
		switch {
		case o.Kind == "resolved" && plan.FreeResolved:
			err = platform.FreeResolvedStub(p, log)
		case o.Kind == "unit" && slices.Contains(plan.FreeUnits, o.Unit):
			err = platform.FreeUnit(p, o.Unit, log)
		case o.Kind == "openrc" && slices.Contains(plan.FreeUnits, o.Unit):
			err = platform.FreeOpenRCService(p, o.Unit, log)
		default:
			err = fmt.Errorf("53 端口被 %s 占用", o.Proc)
		}
		if err != nil {
			return err
		}
	}
	time.Sleep(time.Second) // let the listeners go away before the next scan
	if occ, err := platform.PortOccupants(53); err != nil || len(occ) > 0 {
		return fmt.Errorf("53 端口仍被占用")
	}
	return nil
}

// resetIdle decides for the idle timer while the wizard resets: it keeps the wizard open (tries a removal that
// did not complete again, and starts the default installation when it is due) until an installation succeeded; a reset nobody asked for in time ends
// the wizard (closed). hold false: the normal rules apply.
