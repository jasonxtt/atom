package core

import (
	"atom-installer/internal/platform"
	"io/fs"
	"os"
	"path/filepath"
)

// refreshData lays the shipped configuration tree (pkgConfig) over the configuration root: product files are
// replaced, everything else is copied only when missing. config_custom.yaml gets the panel port; reload, when
// not empty, is the sing-box reload command that atom_rules.yaml gets (OpenRC).
func RefreshData(pkgConfig, dataDir string, panelPort int, reload string) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(pkgConfig, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(pkgConfig, path)
		if err != nil || rel == "." {
			return err
		}
		dst := filepath.Join(dataDir, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if !d.Type().IsRegular() || rel == "README.md" {
			return nil
		}
		if rel == "config_custom.yaml" {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out, err := SetPanelPort(string(data), panelPort)
			if err != nil {
				return err
			}
			return platform.WriteFileAtomic(dst, []byte(out), 0o644)
		}
		if rel == "sub_config/atom_rules.yaml" && reload != "" {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out, err := SetReloadCommand(string(data), reload)
			if err != nil {
				return err
			}
			return platform.WriteFileAtomic(dst, []byte(out), 0o644)
		}
		if !platform.ProductOwned(rel) {
			if _, err := os.Lstat(dst); err == nil {
				return nil
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		return platform.CopyFileAtomic(path, dst, 0o644)
	})
}
