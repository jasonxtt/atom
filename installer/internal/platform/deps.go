package platform

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// dataMarker is written when an installation completes: the data directory then holds settings, rules and
// nodes that a later installation over it keeps.
func DataMarker(p Paths) string { return filepath.Join(p.Data(), ".atom-data") }

func HasData(p Paths) bool {
	_, err := os.Stat(DataMarker(p))
	return err == nil
}

func IsAlpine() bool {
	_, err := os.Stat("/etc/alpine-release")
	return err == nil
}

// missingDeps lists the packages to install. On Alpine iproute2 is always wanted: the busybox ip may lack
// policy routing and there is no ss.
func MissingDeps(alpine, needSysctl bool, haveBin func(string) bool, havePkg func(string) bool) []string {
	var need []string
	if !haveBin("nft") {
		need = append(need, "nftables")
	}
	if alpine {
		if !havePkg("iproute2") {
			need = append(need, "iproute2")
		}
		return need
	}
	if !haveBin("ip") {
		need = append(need, "iproute2")
	}
	if needSysctl && !haveBin("sysctl") {
		need = append(need, "procps")
	}
	return need
}

// ensureDeps installs what is missing and records it, so that it is known what the installer brought.
func EnsureDeps(p Paths, needSysctl bool, j Logger) error {
	ch, err := LoadChanges(p)
	if err != nil {
		return err
	}
	alpine := IsAlpine()
	need := MissingDeps(alpine, needSysctl,
		func(n string) bool { _, err := exec.LookPath(n); return err == nil },
		func(n string) bool { _, err := QuietCmd("apk", "info", "-e", n); return err == nil })
	if len(need) == 0 {
		j.Logf("依赖都在")
		return nil
	}
	if alpine {
		if err := RunCmd(j, 5*time.Minute, "apk", "update"); err != nil {
			return fmt.Errorf("更新 apk 索引以安装系统依赖（%s）失败；若为纯离线环境请提前安装这些包后重试：%w", strings.Join(need, " "), err)
		}
		if err := RunCmd(j, 10*time.Minute, "apk", append([]string{"add"}, need...)...); err != nil {
			return fmt.Errorf("安装系统依赖（%s）失败；若为纯离线环境请提前安装这些包后重试：%w", strings.Join(need, " "), err)
		}
	} else {
		if err := RunCmd(j, 5*time.Minute, "apt-get", "update"); err != nil {
			return fmt.Errorf("更新 apt 索引以安装系统依赖（%s）失败；若为纯离线环境请提前安装这些包后重试：%w", strings.Join(need, " "), err)
		}
		if err := RunCmd(j, 10*time.Minute, "apt-get", append([]string{"install", "-y", "--no-install-recommends"}, need...)...); err != nil {
			return fmt.Errorf("安装系统依赖（%s）失败；若为纯离线环境请提前安装这些包后重试：%w", strings.Join(need, " "), err)
		}
	}
	for _, n := range need {
		if !slices.Contains(ch.PkgInstalled, n) {
			ch.PkgInstalled = append(ch.PkgInstalled, n)
		}
	}
	return SaveChanges(p, ch)
}
