package platform

import (
	"fmt"
	"os"
	"path/filepath"
)

func (p Paths) WriteMaintenanceService(log Logger) error {
	unit := fmt.Sprintf(`[Unit]
Description=Atom maintenance
After=network-online.target

[Service]
ExecStart=%s maintenance
Restart=on-failure
RestartSec=2

[Install]
WantedBy=multi-user.target
`, p.Bin("atom-installer"))
	if p.OpenRC {
		unit = fmt.Sprintf(`#!/sbin/openrc-run
description="Atom maintenance"
supervisor=supervise-daemon
command=%s
command_args="maintenance"
respawn_delay=2
respawn_max=0
output_log=%s/atom-maintenance.log
error_log=%s/atom-maintenance.log

depend() {
	need net
}

start_pre() {
	checkpath -d -m 0755 %s
}
`, p.Bin("atom-installer"), OpenRCLogDir, OpenRCLogDir, OpenRCLogDir)
	}
	if err := WriteFileAtomic(p.UnitFile(MaintenanceUnitName), []byte(unit), p.UnitMode()); err != nil {
		return err
	}
	return p.Init().Reload(log)
}

func (p Paths) EnableMaintenance(log Logger) error {
	if p.Container { // the entry process is the maintenance service
		return nil
	}
	if err := p.WriteMaintenanceService(log); err != nil {
		return err
	}
	if err := p.Init().Enable(log, MaintenanceUnitName); err != nil {
		return err
	}
	return p.Init().Restart(log, MaintenanceUnitName)
}

// Staging belongs to one shell invocation. Keep support for the original pkg
// path so older install.sh versions can still bootstrap a maintenance release.
func (p Paths) ManagedPackage(pkg string) bool {
	path, err := filepath.Abs(pkg)
	if err != nil || filepath.Dir(path) != p.Root {
		return false
	}
	ok, _ := filepath.Match("pkg.*", filepath.Base(path))
	return path == p.Pkg() || ok
}

// removeMaintenance takes the maintenance service off: stopped and disabled when disable (the reset has done that
// in stopForReset already, and a second disable is not repeated), then its file removed.
func (p Paths) RemoveMaintenance(log Logger, disable bool) error {
	if p.Container {
		return nil
	}
	unit := p.UnitFile(MaintenanceUnitName)
	if _, err := os.Stat(unit); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if disable {
		if err := p.Init().DisableNow(log, MaintenanceUnitName); err != nil {
			return err
		}
	}
	if err := os.Remove(unit); err != nil {
		return err
	}
	p.Init().Forget(log, MaintenanceUnitName)
	return nil
}
