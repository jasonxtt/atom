package testutil

import (
	"archive/tar"
	"atom-installer/internal/platform"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func MakeTarGz(t *testing.T, entries map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.tar.gz")
	f, _ := os.Create(path)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range entries {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	f.Close()
	return path
}

type RecLogger struct{ Lines []string }

func (r *RecLogger) Logf(format string, args ...any) {
	r.Lines = append(r.Lines, fmt.Sprintf(format, args...))
}

func (r *RecLogger) Ran(sub string) bool {
	for _, l := range r.Lines {
		if strings.HasPrefix(l, "$ ") && strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

// noHostCommands keeps a test off the machine it runs on: with nothing on PATH, the nft, ip, systemctl and
// rc-service commands it reaches are only logged. Run as root on an installed machine, the real ones would stop
// and disable atom's services and take its routes and nft tables down.
func NoHostCommands(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

type FakeInit struct {
	Stopped []string
	Active  map[string]bool
}

func (f *FakeInit) Reload(platform.Logger) error { return nil }

func (f *FakeInit) Enable(platform.Logger, ...string) error { return nil }

func (f *FakeInit) DisableNow(platform.Logger, ...string) error { return nil }

func (f *FakeInit) Start(platform.Logger, string) error { return nil }

func (f *FakeInit) Restart(platform.Logger, string) error { return nil }

func (f *FakeInit) IsActive(n string) string {
	if f.Active[n] {
		return "active"
	}
	return ""
}

func (f *FakeInit) Logs(string) string { return "" }

func (f *FakeInit) Forget(platform.Logger, ...string) {}

func (f *FakeInit) Stop(_ platform.Logger, n string) error {
	f.Stopped = append(f.Stopped, n)
	return nil
}

func MakeTarGzFromDir(t *testing.T, rootDir, topName string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(rootDir, p)
		if err != nil {
			return err
		}
		tarName := topName
		if rel != "." {
			tarName = topName + "/" + filepath.ToSlash(rel)
		}
		if d.IsDir() {
			return tw.WriteHeader(&tar.Header{Name: tarName + "/", Mode: 0o755, Typeflag: tar.TypeDir})
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:     tarName,
			Mode:     int64(info.Mode().Perm()),
			Size:     int64(len(data)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func SelectKernel(t *testing.T, p platform.Paths, setting string) {
	t.Helper()
	if !strings.HasPrefix(setting, "{") && setting != "null" {
		setting = `{"settings":{"backend":"` + setting + `"}}`
	}
	if err := platform.WriteFileAtomic(filepath.Join(p.Data(), "webinfo", "atom_proxy.json"), []byte(setting), 0o600); err != nil {
		t.Fatal(err)
	}
}

// shippedPackage writes a minimal unpacked package of version.
func ShippedPackage(t *testing.T, version string) string {
	t.Helper()
	pkg := t.TempDir()
	for path, content := range map[string]string{
		"config/config_custom.yaml":         "api:\n  http: \"0.0.0.0:80\"\n",
		"config/sub_config/atom_rules.yaml": "rules: []\n",
		"atom-webui.tar.gz":                 "webui",
		"manifest.json":                     `{"version":"` + version + `","arch":"amd64"}`,
	} {
		if err := platform.WriteFileAtomic(filepath.Join(pkg, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return pkg
}

// fakeCommands puts stand-ins for commands (systemctl, rc-service, nft...) first in PATH. Each records its
// arguments in <dir>/calls; dir is returned so that a test can change the files a stand-in reads.
func FakeCommands(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		script := "#!/bin/sh\nD=\"$(dirname \"$0\")\"\necho \"" + name + " $*\" >> \"$D/calls\"\n" + body + "\nexit 0\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// fakeSystemctl stands in for systemctl, nft and ip: a service named in <dir>/running is active, one named in
// <dir>/stuck cannot be disabled, is-active takes the seconds in <dir>/slow to answer; start and enable fail (a service of others cannot be started again).
func FakeSystemctl(t *testing.T, running string) string {
	t.Helper()
	dir := FakeCommands(t, map[string]string{
		"systemctl": `case "$1" in
is-active) [ -e "$D/slow" ] && sleep "$(cat "$D/slow")"
  if grep -qx "$2" "$D/running" 2>/dev/null; then echo active; exit 0; fi; echo inactive; exit 3;;
disable) for u in "$@"; do if grep -qx "$u" "$D/stuck" 2>/dev/null; then echo "Failed to disable unit $u: Access denied" >&2; exit 1; fi; done;;
start|enable) exit 1;;
esac`,
		"nft": "", "ip": "",
	})
	if err := os.WriteFile(filepath.Join(dir, "running"), []byte(running), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// installedWithServices writes an installation with its service definitions (systemd) under p.
func InstalledWithServices(t *testing.T, p platform.Paths) {
	t.Helper()
	for path, content := range map[string]string{
		"etc/install.json":             `{"version":"1.2.3","complete":true}`,
		"data/.atom-data":              `{"version":"1.2.3"}`,
		"data/webinfo/atom_proxy.json": `{}`,
		"bin/atomdns":                  "x",
	} {
		if err := platform.WriteFileAtomic(filepath.Join(p.Root, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []string{platform.MaintenanceUnitName, platform.DNSUnitName, platform.SingBoxUnitName} {
		if err := platform.WriteFileAtomic(p.UnitFile(u), []byte("[Service]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := platform.SaveChanges(p, &platform.Changes{Network: true}); err != nil {
		t.Fatal(err)
	}
}

// shortStopWait keeps the wait for a service that does not stop short; the queries of the stand-ins fit in it.
func ShortStopWait(t *testing.T) { SetStopWait(t, time.Second) }

func SetStopWait(t *testing.T, d time.Duration) {
	old := platform.ServiceStopWait
	platform.ServiceStopWait = d
	t.Cleanup(func() { platform.ServiceStopWait = old })
}

// openRCMachine stands in for OpenRC as Alpine has it, for an installation under p (the scripts of all five
// services): the default runlevel holds links for the services in inDefault; rc-service fails (1) for a script
// that does not exist, stop marks a service stopped (a second stop exits 1 when <dir>/old-openrc is there), status
// answers the code in <dir>/status-<name>, else 3 once stopped and 0 before; `rc-update del` fails for a service
// that is not in the runlevel, as rc-update does.
func OpenRCMachine(t *testing.T, inDefault ...string) (platform.Paths, string) {
	t.Helper()
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir(), OpenRC: true}
	InstalledWithServices(t, p)
	for _, n := range []string{platform.MihomoUnitName, platform.Ref1ndUnitName} {
		if err := platform.WriteFileAtomic(p.UnitFile(n), []byte("#!/sbin/openrc-run\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	levels, oldLevels, oldLogs := t.TempDir(), platform.RunlevelsDir, platform.OpenRCLogDir
	platform.RunlevelsDir, platform.OpenRCLogDir = levels, filepath.Join(t.TempDir(), "log")
	t.Cleanup(func() { platform.RunlevelsDir, platform.OpenRCLogDir = oldLevels, oldLogs })
	for _, n := range inDefault {
		os.MkdirAll(filepath.Join(levels, "default"), 0o755)
		if err := os.Symlink(p.UnitFile(n), filepath.Join(levels, "default", platform.RcName(n))); err != nil {
			t.Fatal(err)
		}
	}
	stub := FakeCommands(t, map[string]string{
		"rc-service": `[ -e "` + p.UnitDir + `/$1" ] || { echo " * rc-service: service '$1' does not exist" >&2; exit 1; }
case "$2" in
stop) if [ -e "$D/stopped-$1" ]; then echo " * WARNING: $1 is already stopped"; [ -e "$D/old-openrc" ] && exit 1; exit 0; fi
  touch "$D/stopped-$1";;
status) [ -e "$D/slow" ] && sleep "$(cat "$D/slow")"
  [ -e "$D/status-$1" ] && exit "$(cat "$D/status-$1")"
  [ -e "$D/stopped-$1" ] && exit 3; exit 0;;
esac`,
		"rc-update": `[ "$1" = del ] || exit 0
if [ -L "` + levels + `/$3/$2" ]; then rm "` + levels + `/$3/$2"; exit 0; fi
echo " * rc-update: service '$2' is not in the runlevel '$3'" >&2; exit 1`,
		"nft": "", "ip": "",
	})
	return p, stub
}

// calls counts the calls of the stand-ins in dir that are line.
func Calls(dir, line string) int {
	data, _ := os.ReadFile(filepath.Join(dir, "calls"))
	n := 0
	for _, l := range strings.Split(string(data), "\n") {
		if l == line {
			n++
		}
	}
	return n
}

func WaitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout: %s", what)
}

func FakeProbeEnv(capEff string, nft map[string]string, ipErr string, total, withIP int) (platform.ProbeEnv, *[]string) {
	var calls []string
	return platform.ProbeEnv{
		CapEff: func() (string, error) { return capEff, nil },
		Run: func(stdin, name string, args ...string) (string, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			base := filepath.Base(name)
			if base == "nft" && len(args) > 0 && args[len(args)-2] == "-f" {
				for key, msg := range nft {
					if strings.Contains(stdin, key) {
						return msg, errors.New("exit 1")
					}
				}
			}
			if base == "ip" && ipErr != "" && len(args) > 1 && args[1] == "add" {
				return ipErr, errors.New("exit 2")
			}
			return "", nil
		},
		Nics: func() (int, int) { return total, withIP },
	}, &calls
}
