package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSignedAtomRelease(t *testing.T) {
	dir := t.TempDir()
	version := "1.2.3"
	for _, platform := range packagePlatforms {
		path := filepath.Join(dir, releasePackageName(version, platform))
		if err := os.WriteFile(path, []byte(platform), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := signUpdateRelease(dir, version, key); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, updateManifestName))
	if err != nil {
		t.Fatal(err)
	}
	release, err := verifyRelease(raw, public)
	if err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		for _, distro := range []string{"debian", "ubuntu", "alpine"} {
			platform, err := updatePlatform(arch, distro)
			want := arch
			if distro == "alpine" {
				want += "-musl"
			}
			if err != nil || platform != want || release.Assets[platform].Size != int64(len(want)) {
				t.Fatalf("%s/%s: %s %v", arch, distro, platform, err)
			}
		}
	}
	var signed signedRelease
	if err := json.Unmarshal(raw, &signed); err != nil {
		t.Fatal(err)
	}
	signed.Payload = bytes.Replace(signed.Payload, []byte("1.2.3"), []byte("9.9.9"), 1)
	modified, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyRelease(modified, public); err == nil {
		t.Fatal("accepted tampered manifest")
	}
}

func TestVerifiedPackageLeavesNoBadFile(t *testing.T) {
	data := "atom candidate"
	asset := releaseAsset{Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	target := filepath.Join(t.TempDir(), "asset.tar.gz")
	for _, invalid := range []string{"short", data + " extra", strings.Repeat("a", len(data))} {
		err := storeUpdatePackage(target, asset, strings.NewReader(invalid))
		if _, statErr := os.Stat(target); err == nil || !os.IsNotExist(statErr) {
			t.Fatalf("corrupt file result: %v; stat %v", err, statErr)
		}
	}
	if err := storeUpdatePackage(target, asset, strings.NewReader(data)); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateSourceFallbackOrder(t *testing.T) {
	sources := updateSources(18762)
	var used []string
	err := trySources(sources, &recLogger{}, func(current string) { used = append(used, current) }, func(source downloadSource) error {
		if source.prefix == updateMirrors[0] {
			return nil
		}
		return fmt.Errorf("offline or invalid package")
	})
	want := []string{"本机 mixed · 127.0.0.1:18762", "GitHub 直连", "gh-proxy.com"}
	if err != nil || !reflect.DeepEqual(used, want) {
		t.Fatalf("got %v (%v), want %v", used, err, want)
	}
}

func TestMixedSourceUsesSOCKSRemoteResolution(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	proxyResult := make(chan error, 1)
	go func() { proxyResult <- answerSOCKS(listener) }()
	port := listener.Addr().(*net.TCPAddr).Port
	err = updateSources(port)[0].fetch("http://release.invalid/asset", 2*time.Second, func(r io.Reader) error {
		body, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if string(body) != "mock release" {
			return fmt.Errorf("unexpected body %q", body)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-proxyResult; err != nil {
		t.Fatal(err)
	}
}

func answerSOCKS(listener net.Listener) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	var greeting [3]byte
	if _, err := io.ReadFull(reader, greeting[:]); err != nil {
		return err
	}
	if greeting != [3]byte{5, 1, 0} {
		return fmt.Errorf("unexpected greeting %v", greeting)
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return err
	}
	var request [5]byte
	if _, err := io.ReadFull(reader, request[:]); err != nil {
		return err
	}
	if request[3] != 3 {
		return fmt.Errorf("SOCKS did not forward a domain: %v", request)
	}
	address := make([]byte, int(request[4])+2)
	if _, err := io.ReadFull(reader, address); err != nil {
		return err
	}
	if string(address[:len(address)-2]) != "release.invalid" {
		return fmt.Errorf("unexpected SOCKS target %q", address)
	}
	if _, err := conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 80}); err != nil {
		return err
	}
	r, err := http.ReadRequest(reader)
	if err != nil || r.URL.Path != "/asset" {
		return fmt.Errorf("unexpected proxied request: %v %v", r, err)
	}
	_, err = io.WriteString(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 12\r\n\r\nmock release")
	return err
}

func TestNetworkTrialConfirmation(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	m := maintenance{
		job:     &maintenanceJob{ID: "trial", Phase: "awaiting_confirmation", Deadline: &deadline, NewPanel: 8088, NewIPs: []string{"192.0.2.4"}},
		confirm: make(chan struct{}, 1),
	}
	confirmation := m.confirm
	try := func(local string) int {
		r := httptest.NewRequest("POST", "/confirm", strings.NewReader(`{"id":"trial"}`))
		r.Header.Set("X-Atom-Local-Addr", local)
		w := httptest.NewRecorder()
		m.handler(w, r)
		return w.Code
	}
	for _, addr := range []string{"192.0.2.4:80", "192.0.2.5:8088", "127.0.0.1:8088"} {
		if code := try(addr); code != 409 {
			t.Fatalf("%s: got %d, want 409", addr, code)
		}
	}
	if code := try("192.0.2.4:" + strconv.Itoa(m.job.NewPanel)); code != 202 {
		t.Fatalf("new LAN endpoint: got %d, want 202", code)
	}
	select {
	case <-confirmation:
	default:
		t.Fatal("confirmation did not reach worker")
	}
	if code := try("192.0.2.4:8088"); code != 409 {
		t.Fatalf("duplicate confirmation got %d", code)
	}
}

func TestShellAndPanelShareMaintenanceLock(t *testing.T) {
	p := Paths{Root: filepath.Join(t.TempDir(), "atom")}
	held, err := operationLock(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cliOperationLock(p); err != errMaintenanceBusy {
		t.Fatalf("second operation lock: %v", err)
	}
	held.Close()
	m := maintenance{paths: p}
	w := httptest.NewRecorder()
	m.handler(w, httptest.NewRequest("POST", "/check", strings.NewReader("{}")))
	if w.Code != 503 {
		t.Fatalf("expected no installation, got %d", w.Code)
	}
}

func TestRestartRecoversUncommittedMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		openRC     bool
	}{
		{"systemd/network", "network", false},
		{"openrc/network", "network", true},
		{"systemd/upgrade", "upgrade", false},
		{"openrc/upgrade", "upgrade", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/atom/status":
					io.WriteString(w, `{"singbox":{"running":true,"in_sync":true}}`)
				case "/api/v1/system/health":
					io.WriteString(w, `{"ready":true}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			base := t.TempDir()
			p := Paths{Root: filepath.Join(base, "atom"), UnitDir: base, OpenRC: tc.openRC}
			tools := filepath.Join(base, "tools")
			if err := os.Mkdir(tools, 0o755); err != nil {
				t.Fatal(err)
			}
			for tool, script := range map[string]string{
				"systemctl":  "echo active",
				"rc-service": "exit 0",
				"nft":        "exit 1",
				"sync":       "exit 0",
				"ss": `echo 'tcp LISTEN 0 128 0.0.0.0:53 0.0.0.0:* users:(("atomdns",pid=123,fd=3))'
echo 'udp UNCONN 0 0 0.0.0.0:53 0.0.0.0:* users:(("atomdns",pid=123,fd=4))'`,
			} {
				if err := os.WriteFile(filepath.Join(tools, tool), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
			installed := InstallState{Version: "1.2.3", Complete: true, Topology: "bypass", PanelPort: server.Listener.Addr().(*net.TCPAddr).Port}
			if err := writeJSON(p.State(), installed); err != nil {
				t.Fatal(err)
			}
			if err := saveChanges(p, &Changes{}); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(p.Data(), "config_custom.yaml")
			userData := filepath.Join(p.Data(), "webinfo", "settings.json")
			binary := p.Bin("atomdns")
			before := map[string]string{config: "old panel", userData: "user data", binary: "old program"}
			for path, content := range before {
				if err := writeFileAtomic(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ins := &Installer{Paths: p}
			backup := backupPath(p, installed.Version)
			worker := &maintenance{paths: p, job: &maintenanceJob{Kind: tc.kind}}
			if err := worker.begin(ins, backup, nil); err != nil {
				t.Fatal(err)
			}
			trial := installed
			if tc.kind == "network" {
				if err := worker.change(func(job *maintenanceJob) { job.Phase = "awaiting_confirmation" }); err != nil {
					t.Fatal(err)
				}
				trial.PanelPort = 8888
			} else {
				trial.Version = "1.2.4"
				if err := writeFileAtomic(binary, []byte("candidate program"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeJSON(p.State(), trial); err != nil {
				t.Fatal(err)
			}
			if err := writeFileAtomic(config, []byte("trial panel"), 0o644); err != nil {
				t.Fatal(err)
			}

			restarted := &maintenance{paths: p}
			if err := restarted.recover(); err != nil {
				t.Fatal(err)
			}
			job := restarted.snapshot()
			if !job.Done || job.Blocking || job.Phase != "restored" {
				t.Fatalf("after restart: %+v", job)
			}
			current, err := loadState(p)
			if err != nil || current.PanelPort != installed.PanelPort || current.Version != installed.Version {
				t.Fatalf("restored state: %+v %v", current, err)
			}
			for path, expected := range before {
				if actual, err := os.ReadFile(path); err != nil || string(actual) != expected {
					t.Fatalf("%s: %q %v", path, actual, err)
				}
			}
		})
	}
}

func TestAdoptOperationLockSetsCloseOnExec(t *testing.T) {
	if root := os.Getenv("ATOM_TEST_ADOPT_LOCK_ROOT"); root != "" {
		p := Paths{Root: root}
		lock, err := adoptOperationLock(p, 3)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		grandchild := exec.Command("sleep", "30")
		if err := grandchild.Start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv("ATOM_TEST_ADOPT_LOCK_PID"), []byte(strconv.Itoa(grandchild.Process.Pid)), 0o600); err != nil {
			_ = grandchild.Process.Kill()
			t.Fatal(err)
		}
		return
	}

	p := Paths{Root: filepath.Join(t.TempDir(), "atom")}
	lock, err := operationLock(p)
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestAdoptOperationLockSetsCloseOnExec$")
	cmd.Env = append(os.Environ(), "ATOM_TEST_ADOPT_LOCK_ROOT="+p.Root, "ATOM_TEST_ADOPT_LOCK_PID="+pidFile)
	cmd.ExtraFiles = []*os.File{lock}
	out, err := cmd.CombinedOutput()
	if err != nil {
		lock.Close()
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	// Once the parent releases its copy, a surviving grandchild must not still hold the flock.
	lock.Close()
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("expected grandchild %d to still be running: %v", pid, err)
	}
	next, err := operationLock(p)
	if err != nil {
		t.Fatalf("operation lock leaked to grandchild: %v", err)
	}
	next.Close()
}

func makeTarGzFromDir(t *testing.T, rootDir, topName string) []byte {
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

func TestSignedPackageDirVerification(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for rel, content := range map[string]string{
		"manifest.json":       `{"version":"1.2.3","arch":"amd64","libc":"glibc"}`,
		"bin/atom-installer":  "installer",
		"bin/atomdns":         "atomdns",
		"config/config.yaml":  "port: 80\n",
		"install.sh":          "#!/usr/bin/env bash\n",
	} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := signPackageDir(dir, "1.2.3", "amd64", "glibc", priv); err != nil {
		t.Fatal(err)
	}
	got, err := verifyPackageDir(dir, pub)
	if err != nil || got.Version != "1.2.3" || got.Arch != "amd64" || got.Libc != "glibc" {
		t.Fatalf("verify valid package: %+v %v", got, err)
	}

	// Extra unsigned file must be rejected.
	extra := filepath.Join(dir, "evil.sh")
	if err := os.WriteFile(extra, []byte("evil"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyPackageDir(dir, pub); err == nil {
		t.Fatal("accepted package with extra unsigned file")
	}
	_ = os.Remove(extra)

	// Tampered file must be rejected.
	if err := os.WriteFile(filepath.Join(dir, "bin", "atomdns"), []byte("tampered"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyPackageDir(dir, pub); err == nil {
		t.Fatal("accepted package with tampered binary")
	}

	// Wrong public key must be rejected.
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := os.WriteFile(filepath.Join(dir, "bin", "atomdns"), []byte("atomdns"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyPackageDir(dir, otherPub); err == nil {
		t.Fatal("accepted package with wrong public key")
	}
}

func TestExtractPackageArchiveRejectsSymlinkAndTraversal(t *testing.T) {
	makeArchive := func(h *tar.Header, body string) string {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if body != "" {
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		_ = tw.Close()
		_ = gz.Close()
		p := filepath.Join(t.TempDir(), "bad.tar.gz")
		if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sym := makeArchive(&tar.Header{Name: "atom-1.0.0/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, "")
	if err := extractPackageArchive(sym, t.TempDir()); err == nil {
		t.Fatal("accepted symlink in package archive")
	}
	trav := makeArchive(&tar.Header{Name: "../escape", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}, "x")
	if err := extractPackageArchive(trav, t.TempDir()); err == nil {
		t.Fatal("accepted path traversal in package archive")
	}
}

func TestOfflineUpgradeValidationChecks(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	oldPub := updatePublicKey
	oldOS := osReleasePath
	oldArch := hostArch
	t.Cleanup(func() {
		updatePublicKey = oldPub
		osReleasePath = oldOS
		hostArch = oldArch
	})
	updatePublicKey = base64.RawStdEncoding.EncodeToString(pub)
	osFile := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(osFile, []byte("ID=debian\nVERSION_ID=\"12\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	osReleasePath = osFile
	hostArch = func() string { return "amd64" }

	buildPkgArchive := func(version, arch, libc string, tamper bool) []byte {
		pkgDir := t.TempDir()
		manifest := fmt.Sprintf(`{"version":%q,"arch":%q,"libc":%q}`, version, arch, libc)
		for rel, content := range map[string]string{
			"manifest.json":             manifest,
			"bin/atom-installer":        "#!/bin/sh\nexit 0\n",
			"bin/atomdns":               "#!/bin/sh\nexit 1\n",
			"config/config_custom.yaml": "api:\n  http: \"0.0.0.0:80\"\n",
		} {
			full := filepath.Join(pkgDir, filepath.FromSlash(rel))
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			_ = os.WriteFile(full, []byte(content), 0o755)
		}
		if err := signPackageDir(pkgDir, version, arch, libc, priv); err != nil {
			t.Fatal(err)
		}
		if tamper {
			_ = os.WriteFile(filepath.Join(pkgDir, "bin", "atomdns"), []byte("tampered"), 0o755)
		}
		return makeTarGzFromDir(t, pkgDir, "atom-"+version)
	}

	runUpload := func(t *testing.T, body []byte) (int, maintenanceJob) {
		t.Helper()
		p := Paths{Root: filepath.Join(t.TempDir(), "atom")}
		if err := os.MkdirAll(p.Data(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(p.State(), InstallState{Version: "0.4.3", Complete: true, Topology: "bypass", PanelPort: 80}); err != nil {
			t.Fatal(err)
		}
		if err := saveChanges(p, &Changes{}); err != nil {
			t.Fatal(err)
		}
		m := &maintenance{paths: p, reload: make(chan struct{}, 1)}
		req := httptest.NewRequest("POST", "/upgrade/upload", bytes.NewReader(body))
		req.Header.Set("X-Atom-Filename", "atom-test.tar.gz")
		w := httptest.NewRecorder()
		m.handler(w, req)
		if w.Code != 202 {
			return w.Code, maintenanceJob{}
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			j := m.snapshot()
			if j.Done {
				return w.Code, j
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("offline upgrade job did not finish in time")
		return 0, maintenanceJob{}
	}

	// Empty body rejected synchronously.
	if code, _ := runUpload(t, nil); code != 400 {
		t.Fatalf("empty upload: got %d, want 400", code)
	}

	// Same version rejected.
	if code, job := runUpload(t, buildPkgArchive("0.4.3", "amd64", "glibc", false)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "不高于当前版本") {
		t.Fatalf("same version: code=%d job=%+v", code, job)
	}

	// Older version (downgrade) rejected.
	if code, job := runUpload(t, buildPkgArchive("0.4.2", "amd64", "glibc", false)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "不高于当前版本") {
		t.Fatalf("downgrade: code=%d job=%+v", code, job)
	}

	// Wrong arch rejected.
	if code, job := runUpload(t, buildPkgArchive("0.4.4", "arm64", "glibc", false)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "平台不匹配") {
		t.Fatalf("wrong arch: code=%d job=%+v", code, job)
	}

	// Wrong libc rejected.
	if code, job := runUpload(t, buildPkgArchive("0.4.4", "amd64", "musl", false)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "平台不匹配") {
		t.Fatalf("wrong libc: code=%d job=%+v", code, job)
	}

	// Tampered package rejected before running atomdns check.
	if code, job := runUpload(t, buildPkgArchive("0.4.4", "amd64", "glibc", true)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "校验失败") {
		t.Fatalf("tampered package: code=%d job=%+v", code, job)
	}

	// Valid newer signed package passes verification and proceeds to candidate atomdns check.
	if code, job := runUpload(t, buildPkgArchive("0.4.4", "amd64", "glibc", false)); code != 202 || job.Version != "0.4.4" || job.Phase != "failed" || !strings.Contains(job.Error, "候选版本无法读取现有配置") {
		t.Fatalf("valid signed package should reach atomdns check: code=%d job=%+v", code, job)
	}

	// Container deployment refuses offline upload.
	cm := containerMaintenance(Paths{Root: t.TempDir(), Container: true})
	cw := httptest.NewRecorder()
	cm.handler(cw, httptest.NewRequest("POST", "/upgrade/upload", bytes.NewReader([]byte("x"))))
	if cw.Code != 400 {
		t.Fatalf("container upload: got %d, want 400", cw.Code)
	}
}
