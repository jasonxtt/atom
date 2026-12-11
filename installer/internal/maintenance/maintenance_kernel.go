package maintenance

import (
	"atom-installer/internal/core"
	"atom-installer/internal/platform"
	"atom-installer/internal/release"
	"fmt"
	"os"
	"path/filepath"
)

// runKernel downloads a proxy kernel of the installed version that is not there yet, before the panel switches
// to it. It replaces nothing that runs, so it does not block the panel.
func (m *Service) runKernel(st *platform.InstallState, kernel string) {
	if err := m.installKernel(st, kernel); err != nil {
		m.Failed(err)
		return
	}
	if err := m.Finish("success", nil); err != nil {
		platform.StderrLogger{}.Logf("保存任务结果：%v", err)
	}
}

func (m *Service) installKernel(st *platform.InstallState, kernel string) error {
	p := m.paths
	if _, err := os.Stat(p.Bin(kernel)); err == nil {
		return nil
	}
	var shipped platform.Manifest
	if err := platform.ReadJSON(filepath.Join(p.Shipped(), "manifest.json"), &shipped); err != nil || shipped.Arch == "" || shipped.Libc == "" {
		return fmt.Errorf("读取已安装版本的 manifest.json 失败")
	}
	settings, _ := core.InstalledProxySettings(p, st.PanelPort)
	return core.FetchKernel(st.Version, kernel, release.PackagePlatform(shipped.Arch, shipped.Variant, shipped.Libc), p.Bin(kernel),
		release.UpdateSources(settings.MixedPort), platform.StderrLogger{}, m.currentSource)
}
