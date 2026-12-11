package core

import (
	"atom-installer/internal/platform"
	"fmt"
	"os"
	"strings"
	"time"
)

// reconfigureRun is a reconfigure under way: the backup taken before the network changes and the records of
// the state it started from.
type ReconfigureRun struct {
	Dir   string
	OldSt platform.InstallState
	OldCh platform.Changes
}

// beginReconfigure backs up what the run changes (the upgrade's backup: programs, nft rules, service files,
// policy-route.sh, install.json, changes.json, the shipped configuration).
func (ins *Installer) BeginReconfigure(log platform.Logger) (*ReconfigureRun, error) {
	st, err := platform.LoadState(ins.Paths)
	if err != nil || !st.Complete {
		return nil, fmt.Errorf("没有已完成的安装")
	}
	ch, err := platform.LoadChanges(ins.Paths)
	if err != nil {
		return nil, err
	}
	rc := &ReconfigureRun{Dir: BackupPath(ins.Paths, "reconfigure"), OldSt: *st, OldCh: *ch}
	if err := ins.MakeBackup(rc.Dir); err != nil {
		return nil, fmt.Errorf("备份: %w", err)
	}
	log.Logf("备份到 %s", rc.Dir)
	return rc, nil
}

// restore puts the old configuration back after a failed reconfigure: whatever the new state added that the old
// one did not have, then the files (the panel login included) and the services (their start step loads the old
// nft rules and routing again). It never takes the network down.
func (rc *ReconfigureRun) Restore(ins *Installer, log platform.Logger) {
	log.Logf("恢复备份")
	newCh, err := platform.LoadChanges(ins.Paths)
	if err != nil {
		log.Logf("无法撤销新网络设置：%v（备份在 %s）", err, rc.Dir)
		return
	}
	rc.Quiesce(ins.Paths.Init(), log)
	// first what the new state added (ip_forward back to its old value resets accept_redirects of the
	// interfaces, which the old services then turn off again when they start)
	rc.UndoAdditions(newCh, log)
	if ins.Paths.Container {
		if rc.OldSt.ReplyVia == "" {
			if err := RemoveReplyRouting(); err != nil {
				log.Logf("  （忽略）%v", err)
			}
		}
		ins.UndoRedirects(log)
	}
	if err := ins.RestoreBackup(rc.Dir, rc.OldSt.PanelPort, log); err != nil {
		log.Logf("恢复备份出错：%v（备份在 %s）", err, rc.Dir)
	}
}

// quiesce stops the new services (and with them any restart the service manager still has pending for them), so
// that nothing recreates what is undone next.
func (rc *ReconfigureRun) Quiesce(init platform.InitSystem, log platform.Logger) {
	for _, n := range []string{platform.DNSUnitName, platform.SingBoxUnitName, platform.MihomoUnitName, platform.Ref1ndUnitName} {
		if err := init.Stop(log, n); err != nil {
			log.Logf("  （忽略）%v", err)
		}
	}
}

// undoAdditions removes what a run left in the live network that the old state does not have: the NAT table
// and ip_forward of a gateway, the reply rule and table 234, client routes the installer added.
func (rc *ReconfigureRun) UndoAdditions(newCh *platform.Changes, log platform.Logger) {
	if rc.OldSt.Topology != "gateway" && newCh.IPForwardBefore != "" && rc.OldCh.IPForwardBefore == "" {
		UndoGateway(newCh, log)
	}
	if rc.OldSt.ReplyVia == "" && newCh.Reply {
		UndoReply(newCh, log)
	}
	for f, v := range newCh.RedirectsBefore { // an interface only the new state turned redirects off for
		if _, old := rc.OldCh.RedirectsBefore[f]; !old {
			if err := os.WriteFile(f, []byte(v), 0o644); err != nil {
				log.Logf("  （忽略）恢复 %s: %v", f, err)
			}
		}
	}
	had := map[platform.ClientRoute]bool{}
	for _, r := range rc.OldCh.Routes {
		had[r] = true
	}
	for _, r := range newCh.Routes {
		if !had[r] {
			if err := platform.RunCmd(log, 30*time.Second, "ip", "route", "del", r.Net, "via", r.Via, "dev", r.Dev); err != nil {
				log.Logf("  （忽略）%v", err)
			}
		}
	}
}

// configFromState is what the wizard shows for an installed machine.
func ConfigFromState(st *platform.InstallState) Config {
	c := Config{Topology: st.Topology, LAN: st.LAN, WAN: st.WAN,
		ReplyVia: st.ReplyVia != "", Router: st.ReplyVia, PanelPort: st.PanelPort}
	if c.LAN == nil {
		c.LAN = []string{}
	}
	var nets []string
	for _, r := range st.ClientRoutes {
		c.LANGateway = r.Via
		nets = append(nets, r.Net)
	}
	c.ClientNets = strings.Join(nets, "\n")
	return c
}
