package core

// What the wizard does differently in the container (docs/container.md 6): the network step writes the rules and
// loads them in this network namespace, a failure takes back only what was loaded, and the reset backs up and
// empties the data directory instead of removing a system installation.

import (
	"atom-installer/internal/platform"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// stepNetworkContainer records the network settings, writes the rules and loads them. There is no changes.json:
// what is loaded lives in the network namespace of the container and goes with it.
func (ins *Installer) StepNetworkContainer(cfg Config, j *Job) error {
	st := &platform.InstallState{Version: ins.Version, InstalledAt: time.Now(), UpdatedAt: time.Now(), Topology: "bypass", LAN: cfg.LAN,
		PanelPort: cfg.PanelPort, NftBin: platform.LookPathOr("nft", "/usr/sbin/nft"), SysctlBin: platform.LookPathOr("sysctl", "/usr/sbin/sysctl")}
	if cfg.ReplyVia {
		st.ReplyVia = strings.TrimSpace(cfg.Router)
	}
	if old, err := platform.LoadState(ins.Paths); err == nil { // a reconfigure keeps what the first installation recorded
		st.InstalledAt, st.Complete = old.InstalledAt, old.Complete
	}
	if err := platform.WriteJSON(ins.Paths.State(), st); err != nil {
		return err
	}
	if !cfg.ReplyVia {
		if err := RemoveReplyRouting(); err != nil { // an installation before this one had the option: its rule and table go
			return err
		}
	}
	ins.RedirectsBefore = nil // per attempt: what a failed one changed goes back
	if cfg.ReplyVia && len(st.LAN) > 0 {
		ins.RedirectsBefore = ReadRedirects(st.LAN[0])
	}
	if err := LoadContainerNetwork(ins.Paths); err != nil {
		return err
	}
	j.Logf("规则已加载：%s", ins.Paths.Etc("atom.nft"))
	return nil
}

// the installer's: another rule or table 234 is not touched.
func RemoveReplyRouting() error {
	rules, err := platform.QuietCmd("ip", "rule", "show")
	if err != nil {
		return fmt.Errorf("ip rule show：%w: %s", err, rules)
	}
	ours := false
	for _, l := range strings.Split(rules, "\n") {
		ours = ours || strings.TrimSpace(l) == ReplyRule
	}
	if !ours {
		return nil
	}
	var errs []string
	// the route first: while the rule is there, a retry finds it and does both again
	for _, args := range [][]string{
		{"route", "del", "default", "table", platform.ReplyTable},
		{"rule", "del", "fwmark", platform.ReplyMark, "lookup", platform.ReplyTable, "priority", platform.ReplyPriority},
	} {
		if err := platform.RunCmd(platform.QuietLogger{}, 30*time.Second, "ip", args...); err != nil && !platform.AbsentErr(err) {
			errs = append(errs, err.Error())
			break // the rule stays, so that the next try finds it
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "；"))
	}
	return nil
}

// containerTeardown is the rollback of a failed installation: the services stop and the nft table and the policy
// routing this installation loaded go. The files stay, so that the wizard can go back and try again. What cannot
// be taken away is returned (what is already gone is not an error).
func ContainerTeardown(p platform.Paths, log platform.Logger) error {
	log.Logf("撤销本次加载的网络规则")
	in := p.Init()
	for _, n := range []string{platform.DNSUnitName, platform.SingBoxUnitName, platform.MihomoUnitName, platform.Ref1ndUnitName} {
		if err := in.Stop(log, n); err != nil {
			log.Logf("  （忽略）%v", err)
		}
	}
	var errs []string
	del := func(name string, args ...string) {
		if err := platform.RunCmd(log, 60*time.Second, name, args...); err != nil && !platform.AbsentErr(err) {
			errs = append(errs, err.Error())
		}
	}
	del("nft", "delete", "table", "inet", "atom")
	del("ip", "rule", "del", "fwmark", platform.Fwmark, "lookup", platform.RouteTable, "priority", platform.RoutePriority)
	del("ip", "route", "flush", "table", platform.RouteTable)
	if err := RemoveReplyRouting(); err != nil {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return fmt.Errorf("没有撤销网络规则：%s", strings.Join(errs, "；"))
	}
	return nil
}

// readRedirects is the accept_redirects values the reply option is going to change, by /proc path.
func ReadRedirects(lan string) map[string]string {
	out := map[string]string{}
	for _, dev := range []string{"all", lan} {
		f := "/proc/sys/net/ipv4/conf/" + dev + "/accept_redirects"
		if v, err := os.ReadFile(f); err == nil {
			out[f] = strings.TrimSpace(string(v))
		}
	}
	return out
}

// undoRedirects puts the values back that the installation read before it turned them off (where it could).
func (ins *Installer) UndoRedirects(log platform.Logger) {
	for f, v := range ins.RedirectsBefore {
		if cur, err := os.ReadFile(f); err == nil && strings.TrimSpace(string(cur)) == v {
			continue
		}
		if err := os.WriteFile(f, []byte(v), 0o644); err != nil {
			log.Logf("  （忽略）恢复 %s: %v", f, err)
		}
	}
	ins.RedirectsBefore = nil
}

// containerBackupItems is backupItems of the container: the programs and the shipped files are in the image, so
// only the records and rules in data/.atom and the files of the data a reconfigure changes.
func (ins *Installer) ContainerBackupItems() []BackupItem {
	p := ins.Paths
	return []BackupItem{
		{path: p.State(), name: "etc/install.json", file: true},
		{path: p.Etc("atom.nft"), name: "etc/atom.nft", file: true},
		{path: p.Lib("policy-route.sh"), name: "lib/policy-route.sh", file: true, mode: 0o755},
		{path: filepath.Join(p.Data(), "sub_config"), name: "data/sub_config", exact: true},
		{path: filepath.Join(p.Data(), "ui", "main"), name: "data/ui/main", exact: true},
		{path: filepath.Join(p.Data(), "config_custom.yaml"), name: "data/config_custom.yaml", file: true},
		{path: filepath.Join(p.Data(), "mihomo", "config.yaml"), name: "data/mihomo/config.yaml", file: true, mode: 0o600},
		{path: filepath.Join(p.Data(), "sing-box", "config.json"), name: "data/sing-box/config.json", file: true, mode: 0o600},
		{path: filepath.Join(p.Data(), platform.Ref1ndKernel, "config.json"), name: "data/sing-box-ref1nd/config.json", file: true, mode: 0o600},
		{path: filepath.Join(p.Data(), "rule", "atom_catalog.json"), name: "data/rule/atom_catalog.json", file: true},
		{path: filepath.Join(p.Data(), "webinfo", "atom_auth.json"), name: "data/webinfo/atom_auth.json", file: true, mode: 0o600},
	}
}

// ---- the reset ----

// keptByReset is what the reset leaves in the data directory: the backups.
func KeptByReset(p platform.Paths) string { return filepath.Join(p.Data(), ".atom", "backup") }

func ResetPending(p platform.Paths) string { return filepath.Join(KeptByReset(p), ".reset-pending") }

// containerUninstallForReset is uninstallForReset of the container: the services stop (and are checked to be
// stopped before anything is deleted), the network rules go, and the data directory is emptied except for the
// backups. The programs and the shipped files are the image's and stay.
func ContainerUninstallForReset(p platform.Paths, log platform.Logger) (string, error) {
	in := p.Init()
	var failed []string
	for _, n := range []string{platform.DNSUnitName, platform.SingBoxUnitName, platform.MihomoUnitName, platform.Ref1ndUnitName} {
		if err := in.Stop(log, n); err != nil {
			failed = append(failed, fmt.Sprintf("%s（%v）", n, err))
		}
	}
	if len(failed) == 0 {
		if left := ContainerRunning(context.Background(), p); len(left) > 0 {
			failed = left
		}
	}
	if len(failed) > 0 {
		return "", fmt.Errorf("旧的服务没有停下，未删除任何数据：%s", strings.Join(failed, "、"))
	}
	if err := ContainerTeardown(p, log); err != nil {
		return "", fmt.Errorf("%w，未删除任何数据", err)
	}
	if err := RequireRealDirs(p); err != nil {
		return "", fmt.Errorf("%w，未删除任何数据", err)
	}
	if err := os.MkdirAll(KeptByReset(p), 0o700); err != nil {
		return "", err
	}
	if err := platform.WriteFile(ResetPending(p), []byte(time.Now().Format(time.RFC3339)+"\n"), 0o600, true); err != nil {
		return "", fmt.Errorf("记录重置：%w，未删除任何数据", err)
	}
	if err := PurgeData(p, log); err != nil {
		return "", err
	}
	if err := os.Remove(ResetPending(p)); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return "", nil
}

// purgeData empties the data directory except for the backups; the install record goes last, so that a removal
// that failed half way can be tried again in full.
func PurgeData(p platform.Paths, log platform.Logger) error {
	if err := RequireRealDirs(p); err != nil {
		return err
	}
	data := p.Data()
	keep := KeptByReset(p)
	entries, err := os.ReadDir(data)
	if err != nil {
		return err
	}
	slices.SortStableFunc(entries, func(a, b os.DirEntry) int { return cmpBool(a.Name() == ".atom", b.Name() == ".atom") })
	for _, e := range entries {
		path := filepath.Join(data, e.Name())
		if path != filepath.Dir(keep) {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			continue
		}
		inner, err := os.ReadDir(path) // data/.atom: everything but the backups
		if err != nil {
			return err
		}
		slices.SortStableFunc(inner, func(a, b os.DirEntry) int { return cmpBool(a.Name() == "install.json", b.Name() == "install.json") })
		for _, f := range inner {
			if filepath.Join(path, f.Name()) == keep {
				continue
			}
			if err := os.RemoveAll(filepath.Join(path, f.Name())); err != nil {
				return err
			}
		}
	}
	log.Logf("已清空 %s，备份留在 %s", data, keep)
	return nil
}

// requireRealDirs: the data directory, data/.atom and its backup directory are directories, not links to somewhere
// else, so that what is deleted below them is what was backed up.
func RequireRealDirs(p platform.Paths) error {
	for _, d := range []string{p.Data(), filepath.Join(p.Data(), ".atom"), KeptByReset(p)} {
		info, err := os.Lstat(d)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s 不是目录（是链接或文件）", d)
		}
	}
	return nil
}

// resumeReset finishes a reset that the entry process did not (it was stopped while the data was deleted).
func ResumeReset(p platform.Paths, log platform.Logger) error {
	if _, err := os.Stat(ResetPending(p)); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读不到重置记录 %s：%w", ResetPending(p), err)
	}
	log.Logf("上一次重置没有做完，继续清空数据")
	if err := PurgeData(p, log); err != nil {
		return err
	}
	return os.Remove(ResetPending(p))
}

// containerRunning names the services of atom that the entry process says run, or are still starting or stopping.
func ContainerRunning(ctx context.Context, p platform.Paths) []string {
	var out struct {
		Services []platform.ServiceInfo `json:"services"`
	}
	if err := (platform.ContainerInit{Socket: p.Run(platform.ControlSocket)}).CallCtx(ctx, 5*time.Second, "GET", "/svc", nil, &out); err != nil {
		return []string{"入口进程没有回答（" + err.Error() + "）"}
	}
	var left []string
	for _, s := range out.Services {
		switch {
		case s.State != "stopped":
			left = append(left, s.Name+"（"+s.State+"）")
		case s.Draining:
			left = append(left, s.Name+"（还在启动或停止）")
		}
	}
	return left
}

// verifyPurgedContainer checks that nothing the next installation could take over is left in the data
// directory, and that no service runs.
func VerifyPurgedContainer(p platform.Paths) error {
	var found []string
	entries, _ := os.ReadDir(p.Data())
	for _, e := range entries {
		path := filepath.Join(p.Data(), e.Name())
		if e.Name() != ".atom" {
			found = append(found, path)
			continue
		}
		inner, _ := os.ReadDir(path)
		for _, f := range inner {
			if filepath.Join(path, f.Name()) != KeptByReset(p) {
				found = append(found, filepath.Join(path, f.Name()))
			}
		}
	}
	if len(found) > 0 {
		return fmt.Errorf("仍然存在：%s", strings.Join(found, "、"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), platform.ServiceStopWait)
	defer cancel()
	if left := ContainerRunning(ctx, p); len(left) > 0 {
		return fmt.Errorf("仍在运行：%s", strings.Join(left, "、"))
	}
	return nil
}

// loadContainerNetwork is what renderDNSUnit does before atomdns starts: the base nft rules, the policy routing
// and, for the single-NIC option that sends the answers through the main router, accept_redirects=0. The rules
// are rendered from install.json each time.
func LoadContainerNetwork(p platform.Paths) error {
	st, err := platform.LoadState(p)
	if err != nil {
		return err
	}
	if err := (&Installer{Paths: p}).WriteNetworkFiles(st, platform.StderrLogger{}); err != nil {
		return err
	}
	if err := platform.SyncNftFn(p, false, true, ""); err != nil {
		return err
	}
	if st.ReplyVia != "" {
		// With forwarding off the kernel takes a redirect when either "all" or the interface accepts them, so both
		// are turned off. /proc/sys is read-only in Docker: the values are then to come from the compose file.
		var lines []string
		for _, dev := range []string{"all", st.LAN[0]} {
			f := "/proc/sys/net/ipv4/conf/" + dev + "/accept_redirects"
			if v, err := os.ReadFile(f); err == nil && strings.TrimSpace(string(v)) == "0" {
				continue
			}
			if err := os.WriteFile(f, []byte("0"), 0o644); err != nil {
				lines = append(lines, "net.ipv4.conf."+dev+".accept_redirects=0")
			}
		}
		if len(lines) > 0 {
			return fmt.Errorf("不能关闭 accept_redirects（/proc/sys 是只读的）：在 compose 的 sysctls 里加 [%s]", strings.Join(lines, ", "))
		}
	}
	out, err := exec.Command("/bin/sh", p.Lib("policy-route.sh")).CombinedOutput()
	if err != nil {
		return fmt.Errorf("策略路由：%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
