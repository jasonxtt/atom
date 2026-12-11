package core

import (
	"atom-installer/internal/platform"
	"atom-installer/internal/release"
	"atom-installer/internal/testutil"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writePackage lays out an unpacked package with the given proxy kernels.
func writePackage(t *testing.T, kernels ...string) string {
	t.Helper()
	pkg := t.TempDir()
	for _, name := range append([]string{"atom-installer", "atomdns"}, kernels...) {
		if err := os.MkdirAll(filepath.Join(pkg, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkg, "bin", name), []byte("new "+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	manifest := `{"version": "2.0.0", "arch": "amd64", "variant": "v3", "libc": "musl"}`
	if err := os.WriteFile(filepath.Join(pkg, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return pkg
}

func TestInstallBinariesFetchesTheKernelInUse(t *testing.T) {
	p := platform.Paths{Root: t.TempDir()}
	for _, name := range []string{"atomdns", "sing-box", "mihomo"} {
		os.MkdirAll(filepath.Dir(p.Bin(name)), 0o755)
		os.WriteFile(p.Bin(name), []byte("old "+name), 0o755)
	}
	var fetched []string
	old := FetchKernel
	defer func() { FetchKernel = old }()
	FetchKernel = func(version, kernel, plat, target string, sources []release.DownloadSource, log platform.Logger, current func(string)) error {
		fetched = append(fetched, version+" "+kernel+" "+plat)
		if len(sources) == 0 || sources[0].Proxy == nil {
			t.Errorf("the download does not go through the mixed port first: %+v", sources)
		}
		return os.WriteFile(target, []byte("fetched "+kernel), 0o755)
	}

	// A lite package: the kernel in use is downloaded for the package's version and platform, the other one goes.
	ins := &Installer{Paths: p, PkgDir: writePackage(t), Version: "2.0.0"}
	if err := ins.InstallBinaries(&testutil.RecLogger{}, false, "mihomo", 7890); err != nil {
		t.Fatal(err)
	}
	if len(fetched) != 1 || fetched[0] != "2.0.0 mihomo amd64-v3-musl" {
		t.Fatalf("fetched %v", fetched)
	}
	if data, _ := os.ReadFile(p.Bin("mihomo")); string(data) != "fetched mihomo" {
		t.Fatalf("mihomo: %q", data)
	}
	if data, _ := os.ReadFile(p.Bin("atomdns")); string(data) != "new atomdns" {
		t.Fatalf("atomdns: %q", data)
	}
	if _, err := os.Stat(p.Bin("sing-box")); !os.IsNotExist(err) {
		t.Fatalf("the old sing-box is still there: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(p.Root, "kernel.*")); len(left) != 0 {
		t.Fatalf("download directory left: %v", left)
	}

	// A failed download replaces nothing.
	FetchKernel = func(version, kernel, plat, target string, sources []release.DownloadSource, log platform.Logger, current func(string)) error {
		return os.ErrDeadlineExceeded
	}
	os.WriteFile(p.Bin("atomdns"), []byte("old atomdns"), 0o755)
	err := ins.InstallBinaries(&testutil.RecLogger{}, false, "sing-box", 0)
	if err == nil || !strings.Contains(err.Error(), "sing-box") {
		t.Fatalf("failed download: %v", err)
	}
	if data, _ := os.ReadFile(p.Bin("atomdns")); string(data) != "old atomdns" {
		t.Fatalf("atomdns replaced after a failed download: %q", data)
	}
	if data, _ := os.ReadFile(p.Bin("mihomo")); string(data) != "fetched mihomo" {
		t.Fatalf("mihomo touched after a failed download: %q", data)
	}

	// A full package: both kernels from the package, nothing downloaded.
	fetched = nil
	ins.PkgDir = writePackage(t, "sing-box", "mihomo")
	if err := ins.InstallBinaries(&testutil.RecLogger{}, false, "sing-box", 0); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sing-box", "mihomo"} {
		if data, _ := os.ReadFile(p.Bin(name)); string(data) != "new "+name {
			t.Fatalf("%s: %q", name, data)
		}
	}
}
