package container

// The data migration of a new image (docs/container.md 8): the same steps as the upgrade of the Linux version
// (check, backup, overlay the shipped files, verify), done by the entry process before and after it starts the
// services. The programs are in the image, so there is nothing to install.

import (
	"atom-installer/internal/core"
	"atom-installer/internal/platform"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// migration is the record of one that is not finished. It is written once the backup is complete and removed
// when the new version is verified or the backup is put back, so that a stop (or a crash) in between is seen at
// the next start.
type migration struct {
	From, To string
	Backup   string // the name in the backup directory
}

func migrationRecord(p platform.Paths) string { return p.Etc("migrating.json") }

// recoverMigration puts the backup of a migration back that did not finish; the migration then starts again.
func recoverMigration(p platform.Paths, log platform.Logger) error {
	var m migration
	if err := platform.ReadJSON(migrationRecord(p), &m); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读不到迁移记录 %s：%w", migrationRecord(p), err)
	}
	log.Logf("上一次数据迁移（%s → %s）没有完成，恢复备份 %s", m.From, m.To, m.Backup)
	return rollbackMigration(p, &m, log)
}

func rollbackMigration(p platform.Paths, m *migration, log platform.Logger) error {
	dir := filepath.Join(p.Backup(), m.Backup)
	if _, err := os.Stat(filepath.Join(dir, core.AbsentList)); err != nil { // makeBackup writes it last
		return fmt.Errorf("备份 %s 不完整：%w", dir, err)
	}
	if err := newContainerInstaller(p).RestoreBackupFiles(dir); err != nil {
		return fmt.Errorf("恢复备份 %s 失败：%w", m.Backup, err)
	}
	if err := os.Remove(migrationRecord(p)); err != nil {
		return err
	}
	log.Logf("已恢复到 %s", m.From)
	core.PruneBackups(p.Backup(), 3) // a container that restarts and fails again does not fill the disk
	return nil
}

// migrateData is what runs before the network is loaded: the new version has to read the data, then the
// shipped files go over the data after a backup. st gets the new version.
func migrateData(p platform.Paths, st *platform.InstallState, log platform.Logger) (*migration, error) {
	ins := newContainerInstaller(p)
	ins.Version = platform.Version // the one the entry process compared
	if err := core.CheckLegacyTor(p); err != nil {
		return nil, err
	}
	if err := ins.CheckUpgradeConfig(st.PanelPort, log); err != nil {
		return nil, err
	}
	backup := core.BackupPath(p, st.Version)
	log.Logf("备份到 %s", backup)
	if err := ins.MakeBackup(backup); err != nil {
		return nil, fmt.Errorf("备份: %w", err)
	}
	m := &migration{From: st.Version, To: platform.Version, Backup: filepath.Base(backup)}
	if err := platform.WriteJSON(migrationRecord(p), m); err != nil {
		return nil, fmt.Errorf("记录迁移失败: %w", err)
	}
	err := ins.InstallData(st.PanelPort, log)
	if err == nil {
		err = ins.WriteNetworkFiles(st, log)
	}
	if err == nil {
		next := *st
		next.Version, next.UpdatedAt = platform.Version, time.Now()
		if err = platform.WriteJSON(p.State(), &next); err != nil {
			err = fmt.Errorf("记录新版本失败: %w", err)
		} else {
			*st = next
		}
	}
	if err != nil {
		log.Logf("数据迁移失败：%v", err)
		if rerr := rollbackMigration(p, m, log); rerr != nil {
			return nil, fmt.Errorf("%w（%v）", err, rerr)
		}
		return nil, err
	}
	return m, nil
}

// finishMigration runs after the services have started: atomdns answers and the kernel runs the latest
// configuration, as after the upgrade of the Linux version. Then the migration is done.
func finishMigration(p platform.Paths, st *platform.InstallState, m *migration) error {
	api := core.NewAPIClient(st.PanelPort, p.Data())
	if _, err := api.WaitStatus(60*time.Second, func(*core.APIStatus) bool { return true }); err != nil {
		return fmt.Errorf("atomdns 的管理接口没有起来: %w", err)
	}
	if _, err := api.WaitStatus(90*time.Second, func(s *core.APIStatus) bool { return s.SingBox.Running && s.SingBox.InSync }); err != nil {
		return fmt.Errorf("升级后 sing-box 没有处于最新配置: %w", err)
	}
	if err := os.Remove(migrationRecord(p)); err != nil {
		return err
	}
	core.PruneBackups(p.Backup(), 3)
	return nil
}
