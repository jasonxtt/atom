package platform

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const LogrotateMarker = "# Written by atom-installer.\n"

func (p Paths) LogrotateConfig() string {
	return filepath.Join(filepath.Dir(p.UnitDir), "logrotate.d", "atom-installer")
}

func ConfigureOpenRCLogs(p Paths, log Logger) error {
	path := p.LogrotateConfig()
	if data, err := os.ReadFile(path); err == nil {
		if !strings.HasPrefix(string(data), LogrotateMarker) {
			return fmt.Errorf("%s 已经存在且不是安装器创建的", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, err := exec.LookPath("logrotate"); err != nil {
		ch, err := LoadChanges(p)
		if err != nil {
			return err
		}
		if err := RunCmd(log, 10*time.Minute, "apk", "add", "--no-cache", "logrotate"); err != nil {
			return fmt.Errorf("安装 logrotate 失败；若为纯离线环境请提前安装 logrotate 后重试：%w", err)
		}
		ch.PkgInstalled = append(ch.PkgInstalled, "logrotate")
		if err := SaveChanges(p, ch); err != nil {
			return err
		}
	}
	config := fmt.Sprintf(`%s%s/*.log {
    size 5M
    rotate 3
    missingok
    notifempty
    compress
    copytruncate
}
`, LogrotateMarker, OpenRCLogDir)
	return WriteFileAtomic(path, []byte(config), 0o644)
}

func RemoveOpenRCLogRotation(p Paths) error {
	path := p.LogrotateConfig()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.HasPrefix(string(data), LogrotateMarker) {
		return os.Remove(path)
	}
	return nil
}
