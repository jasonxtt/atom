package core

import (
	"atom-installer/internal/platform"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// compareVersions compares dotted numeric versions ("0.1.0"); anything after a non-digit is ignored.
func CompareVersions(a, b string) int {
	pa, pb := versionParts(a), versionParts(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func versionParts(v string) [3]int {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	for i, s := range strings.SplitN(v, ".", 3) {
		n := 0
		for _, r := range s {
			if r < '0' || r > '9' {
				break
			}
			n = n*10 + int(r-'0')
		}
		out[i] = n
	}
	return out
}

// IsUpgradeTarget reports whether a candidate (version, variant) upgrades the installed (curVersion, curVariant).
// Same-version upgrades are allowed only when moving from baseline ("") to "v3".
func IsUpgradeTarget(candVersion, candVariant, curVersion, curVariant string) bool {
	cmp := CompareVersions(candVersion, curVersion)
	return cmp > 0 || (cmp == 0 && candVariant == "v3" && curVariant != "v3")
}

// InstalledVariant reads the architecture variant ("v3" or "") of the installed Atom package from share/manifest.json.
func InstalledVariant(p platform.Paths) string {
	var m platform.Manifest
	if err := platform.ReadJSON(filepath.Join(p.Shipped(), "manifest.json"), &m); err != nil {
		return ""
	}
	return m.Variant
}

func (ins *Installer) Upgrade(st *platform.InstallState, log platform.Logger) error {
	p := ins.Paths
	if _, err := platform.LoadChanges(p); err != nil {
		return err
	}
	if err := CheckLegacyTor(p); err != nil {
		return err
	}
	if err := ins.CheckUpgradeConfig(st.PanelPort, log); err != nil {
		return err
	}
	backup := BackupPath(p, st.Version)
	log.Logf("备份到 %s", backup)
	if err := ins.MakeBackup(backup); err != nil {
		return fmt.Errorf("备份: %w", err)
	}
	backend, _, _ := p.ProxyService()
	oldProxy := platform.FileSHA256(p.Bin(backend))

	oldVersion := st.Version
	err := ins.ApplyUpgrade(st, oldProxy, log)
	if err == nil {
		st.Version, st.UpdatedAt = ins.Version, time.Now()
		if err = platform.WriteJSON(p.State(), st); err != nil {
			err = fmt.Errorf("记录新版本失败: %w", err)
		}
	}
	if err != nil {
		st.Version = oldVersion
		log.Logf("升级失败：%v", err)
		log.Logf("恢复备份")
		if rerr := ins.RestoreBackup(backup, st.PanelPort, log); rerr != nil {
			return fmt.Errorf("%w（恢复备份也失败了：%v，备份在 %s）", err, rerr, backup)
		}
		return fmt.Errorf("%w（已恢复到 %s）", err, st.Version)
	}
	PruneBackups(p.Backup(), 3)
	return nil
}

func (ins *Installer) CheckUpgradeConfig(panelPort int, log platform.Logger) error {
	root, err := os.MkdirTemp("", "atom-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	// Stage the same overlay as the upgrade. The checker only reads retained
	// data, so link it instead of copying large lists and caches.
	data, err := filepath.Abs(ins.Paths.Data())
	if err != nil {
		return err
	}
	if err := filepath.WalkDir(data, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(data, path)
		if err != nil {
			return err
		}
		target := filepath.Join(root, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return os.Symlink(path, target)
	}); err != nil {
		return fmt.Errorf("准备升级检查：%w", err)
	}
	if err := ins.refreshConfig(root, panelPort); err != nil {
		return fmt.Errorf("准备升级检查：%w", err)
	}
	atomdns := filepath.Join(ins.PkgDir, "bin", "atomdns")
	if ins.Paths.Container { // the programs are in the image, not in the shipped files
		atomdns = ins.Paths.Bin("atomdns")
	}
	if err := platform.RunCmd(log, 2*time.Minute, atomdns, "check", "-d", root, "-c", "config_custom.yaml"); err != nil {
		return fmt.Errorf("候选版本无法读取现有配置，当前服务继续运行：%w", err)
	}
	return nil
}

// Check both the saved nodes and the config sing-box can start from on its own.
func CheckLegacyTor(p platform.Paths) error {
	type outbound struct {
		Type string `json:"type"`
		Tag  string `json:"tag"`
	}
	for _, path := range []string{filepath.Join(p.Data(), "webinfo", "atom_proxy.json"), filepath.Join(p.Data(), "sing-box", "config.json")} {
		var config struct {
			Nodes []struct {
				ID       string   `json:"id"`
				Outbound outbound `json:"outbound"`
			} `json:"nodes"`
			Outbounds []outbound `json:"outbounds"`
		}
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err == nil {
			err = json.Unmarshal(data, &config)
		}
		if err != nil {
			return fmt.Errorf("检查旧节点 %s：%w", path, err)
		}
		for _, node := range config.Nodes {
			if node.Outbound.Type == "tor" {
				return fmt.Errorf("%s 中有 Tor 节点 %q，请先从旧面板移除后再继续", path, node.ID)
			}
		}
		for _, item := range config.Outbounds {
			if item.Type == "tor" {
				return fmt.Errorf("%s 中仍有 Tor 节点 %q，请先移除后再继续", path, item.Tag)
			}
		}
	}
	return nil
}

func (ins *Installer) ApplyUpgrade(st *platform.InstallState, oldProxy string, log platform.Logger) error {
	backend, unit, _ := ins.Paths.ProxyService()
	settings, _ := InstalledProxySettings(ins.Paths, st.PanelPort) // no mixed port: the download goes without it
	if err := ins.InstallBinaries(log, CompareVersions(ins.Version, st.Version) < 0, backend, settings.MixedPort); err != nil {
		return err
	}
	if err := ins.InstallData(st.PanelPort, log); err != nil {
		return err
	}
	if err := ins.WriteNetworkFiles(st, log); err != nil {
		return err
	}
	if err := ins.Paths.Init().Restart(log, platform.DNSUnitName); err != nil {
		return err
	}
	api := NewAPIClient(st.PanelPort, ins.Paths.Data())
	if _, err := api.WaitStatus(60*time.Second, func(*APIStatus) bool { return true }); err != nil {
		return fmt.Errorf("atomdns 的管理接口没有起来: %w", err)
	}
	if platform.FileSHA256(ins.Paths.Bin(backend)) != oldProxy {
		log.Logf("%s 程序变了，重启它", backend)
		if err := ins.Paths.Init().Restart(log, unit); err != nil {
			return err
		}
	}
	if _, err := api.WaitStatus(90*time.Second, func(s *APIStatus) bool { return s.SingBox.Running && s.SingBox.InSync }); err != nil {
		return fmt.Errorf("升级后 sing-box 没有处于最新配置: %w", err)
	}
	return nil
}

// backupItem is something the upgrade may replace. exact items are put back as they were (a file the new
// version added is removed); the others are laid over.
type BackupItem struct {
	path, name string
	file       bool
	exact      bool
	mode       os.FileMode // of a file item when put back; 0 is 0644
}

// backed up: programs, the state and network files, the shipped configuration (not the data), the WebUI, the panel login,
// and the copy of the shipped package a reset installs from.
func (ins *Installer) BackupItems() []BackupItem {
	p := ins.Paths
	if p.Container {
		return ins.ContainerBackupItems()
	}
	items := []BackupItem{
		{path: filepath.Join(p.Root, "bin"), name: "bin"},
		{path: filepath.Join(p.Root, "etc"), name: "etc"},
		{path: p.Etc("atom-wan.nft"), name: "gateway/atom-wan.nft", file: true},
		{path: p.Etc("atom-gateway.nft"), name: "gateway/atom-gateway.nft", file: true},
		{path: filepath.Join(p.Root, "lib"), name: "lib"},
		{path: p.Shipped(), name: "share", exact: true},
		{path: filepath.Join(p.Data(), "sub_config"), name: "data/sub_config", exact: true},
		{path: filepath.Join(p.Data(), "ui", "main"), name: "data/ui/main", exact: true},
		{path: filepath.Join(p.Data(), "config_custom.yaml"), name: "data/config_custom.yaml", file: true},
		{path: filepath.Join(p.Data(), "mihomo", "config.yaml"), name: "data/mihomo/config.yaml", file: true, mode: 0o600},
		{path: filepath.Join(p.Data(), "sing-box", "config.json"), name: "data/sing-box/config.json", file: true, mode: 0o600},
		{path: filepath.Join(p.Data(), platform.Ref1ndKernel, "config.json"), name: "data/sing-box-ref1nd/config.json", file: true, mode: 0o600},
		{path: filepath.Join(p.Data(), "rule", "atom_catalog.json"), name: "data/rule/atom_catalog.json", file: true},
		{path: filepath.Join(p.Data(), "webinfo", "atom_auth.json"), name: "data/webinfo/atom_auth.json", file: true, mode: 0o600}, // the panel login: a failed reconfigure puts it back
		{path: p.DNSUnit(), name: "units/" + filepath.Base(p.DNSUnit()), file: true, mode: p.UnitMode()},
		{path: p.MihomoUnit(), name: "units/" + filepath.Base(p.MihomoUnit()), file: true, mode: p.UnitMode()},
		{path: p.SingBoxUnit(), name: "units/" + filepath.Base(p.SingBoxUnit()), file: true, mode: p.UnitMode()},
		{path: p.Ref1ndUnit(), name: "units/" + filepath.Base(p.Ref1ndUnit()), file: true, mode: p.UnitMode()},
		{path: p.UnitFile(platform.MaintenanceUnitName), name: "units/" + filepath.Base(p.UnitFile(platform.MaintenanceUnitName)), file: true, mode: p.UnitMode()},
	}
	if p.OpenRC {
		items = append(items, BackupItem{path: p.LogrotateConfig(), name: "logrotate/atom-installer", file: true})
	}
	return items
}

const AbsentList = "absent.txt"

func (ins *Installer) MakeBackup(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var absent []string
	for _, it := range ins.BackupItems() {
		if _, err := os.Stat(it.path); os.IsNotExist(err) {
			absent = append(absent, it.name)
			continue
		} else if err != nil {
			return err
		}
		var err error
		if it.file {
			mode := it.mode
			if mode == 0 {
				mode = 0o644
			}
			err = platform.CopyFileAtomic(it.path, filepath.Join(dir, it.name), mode)
		} else {
			err = platform.CopyTree(it.path, filepath.Join(dir, it.name))
		}
		if err != nil {
			return err
		}
	}
	return platform.WriteFileAtomic(filepath.Join(dir, AbsentList), []byte(strings.Join(absent, "\n")+"\n"), 0o644)
}

func (ins *Installer) RestoreBackup(dir string, panelPort int, log platform.Logger) error {
	if err := ins.RestoreBackupFiles(dir); err != nil {
		return err
	}
	absent := map[string]bool{}
	if data, err := os.ReadFile(filepath.Join(dir, AbsentList)); err == nil {
		for _, n := range strings.Fields(string(data)) {
			absent[n] = true
		}
	}
	if absent["gateway/atom-wan.nft"] {
		if _, err := platform.QuietCmd("nft", "list", "table", "inet", "atom_wan"); err == nil {
			if err := platform.RunCmd(log, 15*time.Second, "nft", "delete", "table", "inet", "atom_wan"); err != nil {
				return err
			}
		}
	}
	init := ins.Paths.Init()
	if err := init.Reload(log); err != nil {
		return err
	}
	// Bring the backed-up generated proxy config up before DNS reconciles it.
	_, unit, config := ins.Paths.ProxyService()
	if _, err := os.Stat(config); err == nil {
		if err := init.Restart(log, unit); err != nil {
			return err
		}
	}
	if err := init.Restart(log, platform.DNSUnitName); err != nil {
		return err
	}
	if _, err := NewAPIClient(panelPort, ins.Paths.Data()).WaitStatus(60*time.Second, func(s *APIStatus) bool { return s.SingBox.Running && s.SingBox.InSync }); err != nil {
		return fmt.Errorf("恢复后服务没有起来: %w", err)
	}
	log.Logf("已恢复，服务正常")
	return nil
}

// restoreBackupFiles puts the backed-up files back; the services are not touched (the container version
// restores while nothing runs).
func (ins *Installer) RestoreBackupFiles(dir string) error {
	absent := map[string]bool{}
	if data, err := os.ReadFile(filepath.Join(dir, AbsentList)); err == nil {
		for _, n := range strings.Fields(string(data)) {
			absent[n] = true
		}
	}
	for _, it := range ins.BackupItems() {
		src := filepath.Join(dir, it.name)
		if _, err := os.Stat(src); os.IsNotExist(err) {
			if !absent[it.name] {
				// An older backup may not have tracked this item.
				continue
			}
			if it.file || it.exact {
				if err := os.RemoveAll(it.path); err != nil {
					return err
				}
			}
			continue
		} else if err != nil {
			return err
		}
		var err error
		if it.file {
			mode := it.mode
			if mode == 0 {
				mode = 0o644
			}
			err = platform.CopyFileAtomic(src, it.path, mode)
		} else {
			if it.exact {
				if err := os.RemoveAll(it.path); err != nil {
					return err
				}
			}
			err = platform.CopyTree(src, it.path)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

const BackupTimeFormat = "20060102-150405"

var BackupName = regexp.MustCompile(`^(?:reconfigure|dev|v?\d+\.\d+\.\d+(?:[-+][a-zA-Z0-9.+-]+)?)-(\d{8}-\d{6}(?:\.\d{9})?)$`)

func BackupPath(p platform.Paths, prefix string) string {
	return filepath.Join(p.Backup(), prefix+"-"+time.Now().Format(BackupTimeFormat+".000000000"))
}

func PruneBackups(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type backup struct{ name, timestamp string }
	var backups []backup
	for _, e := range entries {
		if stamp := BackupName.FindStringSubmatch(e.Name()); e.IsDir() && stamp != nil {
			if _, err := time.Parse(BackupTimeFormat, stamp[1]); err == nil {
				backups = append(backups, backup{e.Name(), stamp[1]})
			}
		}
	}
	sort.SliceStable(backups, func(i, j int) bool { return backups[i].timestamp > backups[j].timestamp })
	for _, backup := range backups[min(keep, len(backups)):] {
		os.RemoveAll(filepath.Join(dir, backup.name))
	}
}
