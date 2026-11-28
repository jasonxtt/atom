package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// copyFileAtomic copies through a temporary file next to the target and renames, streaming (the programs are big).
func copyFileAtomic(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if _, err := io.Copy(tmp, in); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, dst); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// productOwned names the shipped files an upgrade overwrites. Existing DNS upstream YAML, webinfo,
// downloaded rules and caches are data and stay.
func productOwned(rel string) bool {
	rel = filepath.ToSlash(rel)
	switch rel {
	case "sub_config/forward_local.yaml", "sub_config/forward_nocn.yaml", "sub_config/forward_nocn_ecs.yaml":
		return false
	}
	return rel == "config_custom.yaml" || strings.HasPrefix(rel, "sub_config/") || rel == "rule/atom_catalog.json"
}

// refreshData lays the shipped configuration tree (pkgConfig) over the configuration root: product files are
// replaced, everything else is copied only when missing. config_custom.yaml gets the panel port; reload, when
// not empty, is the sing-box reload command that atom_rules.yaml gets (OpenRC).
func refreshData(pkgConfig, dataDir string, panelPort int, reload string) error {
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
			out, err := setPanelPort(string(data), panelPort)
			if err != nil {
				return err
			}
			return writeFileAtomic(dst, []byte(out), 0o644)
		}
		if rel == "sub_config/atom_rules.yaml" && reload != "" {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out, err := setReloadCommand(string(data), reload)
			if err != nil {
				return err
			}
			return writeFileAtomic(dst, []byte(out), 0o644)
		}
		if !productOwned(rel) {
			if _, err := os.Lstat(dst); err == nil {
				return nil
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		return copyFileAtomic(path, dst, 0o644)
	})
}

// extractTarGz unpacks a .tar.gz into dir, refusing anything that would land outside it.
func extractTarGz(archive, dir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	root := filepath.Clean(dir) + string(os.PathSeparator)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(dir, h.Name)
		if target != filepath.Clean(dir) && !strings.HasPrefix(target, root) {
			return fmt.Errorf("archive entry %q leaves the target directory", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o755|0o644)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		default:
			// links and devices are not part of a WebUI package
		}
	}
}

const (
	maxPackageExtractedBytes   int64 = 1 << 30 // 1 GiB uncompressed cap for uploaded packages
	maxPackageExtractedEntries       = 4096
)

// extractPackageArchive unpacks an untrusted package .tar.gz with strict entry type, count, and size limits.
func extractPackageArchive(archive, dir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("安装包不是有效的 tar.gz 文件：%w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	root := filepath.Clean(dir) + string(os.PathSeparator)
	var total int64
	entries := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("解包失败：%w", err)
		}
		entries++
		if entries > maxPackageExtractedEntries {
			return fmt.Errorf("安装包包含过多条目")
		}
		target := filepath.Join(dir, h.Name)
		if target != filepath.Clean(dir) && !strings.HasPrefix(target, root) {
			return fmt.Errorf("安装包路径越界：%q", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if h.Size < 0 || total+h.Size > maxPackageExtractedBytes {
				return fmt.Errorf("安装包解压后体积超出限制")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, os.FileMode(h.Mode)&0o755|0o644)
			if err != nil {
				return fmt.Errorf("解包文件 %s 失败：%w", h.Name, err)
			}
			remaining := maxPackageExtractedBytes - total
			n, copyErr := io.Copy(out, io.LimitReader(tr, remaining+1))
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if n > remaining {
				return fmt.Errorf("安装包解压后体积超出限制")
			}
			total += n
		default:
			return fmt.Errorf("安装包包含不支持的文件类型：%q", h.Name)
		}
	}
}

// installWebUI replaces <data>/ui/main with the contents of the WebUI package.
func installWebUI(archive, dataDir string) error {
	ui := filepath.Join(dataDir, "ui")
	if err := os.MkdirAll(ui, 0o755); err != nil {
		return err
	}
	next := filepath.Join(ui, ".main.new")
	os.RemoveAll(next)
	if err := os.MkdirAll(next, 0o755); err != nil {
		return err
	}
	if err := extractTarGz(archive, next); err != nil {
		os.RemoveAll(next)
		return err
	}
	if _, err := os.Stat(filepath.Join(next, "index.html")); err != nil {
		os.RemoveAll(next)
		return fmt.Errorf("the WebUI package has no index.html")
	}
	main := filepath.Join(ui, "main")
	old := filepath.Join(ui, ".main.old")
	os.RemoveAll(old)
	if _, err := os.Lstat(main); err == nil {
		if err := os.Rename(main, old); err != nil {
			return err
		}
	}
	if err := os.Rename(next, main); err != nil {
		os.Rename(old, main)
		return err
	}
	os.RemoveAll(old)
	return nil
}

// copyTree copies dir src to dst (regular files and directories only).
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return copyFileAtomic(path, target, info.Mode().Perm())
	})
}
