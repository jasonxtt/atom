package maintenance

import (
	"atom-installer/internal/core"
	"atom-installer/internal/platform"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The gateway topology has no warning or confirmation in the wizard (2026-11-19): what the main router must do
// is in docs/guide/install.md.
func TestNoGatewayConfirmation(t *testing.T) {
	page := func() string {
		b, err := os.ReadFile("../../web/index.html")
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}()
	for _, gone := range []string{"主路由需要把 FakeIP 网段", "accept_gateway", "我知道，继续"} {
		if strings.Contains(page, gone) {
			t.Errorf("the wizard still has %q", gone)
		}
	}
	// an older panel still sends the field: it is ignored, not refused
	var n networkRequest
	r := httptest.NewRequest("POST", "/network", strings.NewReader(`{"topology":"gateway","lan":["eth1"],"wan":"eth0","accept_gateway":false,"panel_port":80,"revision":"x"}`))
	if err := DecodeMaintenance(r, &n); err != nil || n.Topology != "gateway" {
		t.Errorf("%+v %v", n, err)
	}
	// and reads it back ticked for a gateway, so its required checkbox does not ask again
	for topology, want := range map[string]bool{"gateway": true, "bypass": false} {
		p := platform.Paths{Root: t.TempDir()}
		if err := platform.WriteFileAtomic(p.State(), []byte(`{"complete":true,"topology":"`+topology+`","lan":["eth1"],"wan":"eth0"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		(&Service{paths: p}).Handler(w, httptest.NewRequest("GET", "/network", nil))
		var body struct {
			Config map[string]any `json:"config"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Config["accept_gateway"] != want {
			t.Errorf("%s: %d %s", topology, w.Code, w.Body.String())
		}
	}
}

func TestNetworkTrialConfirmation(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	m := Service{
		job:     &platform.MaintenanceJob{ID: "trial", Phase: "awaiting_confirmation", Deadline: &deadline, NewPanel: 8088, NewIPs: []string{"192.0.2.4"}},
		confirm: make(chan struct{}, 1),
	}
	confirmation := m.confirm
	try := func(local string) int {
		r := httptest.NewRequest("POST", "/confirm", strings.NewReader(`{"id":"trial"}`))
		r.Header.Set("X-Atom-Local-Addr", local)
		w := httptest.NewRecorder()
		m.Handler(w, r)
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
	p := platform.Paths{Root: filepath.Join(t.TempDir(), "atom")}
	held, err := platform.OperationLock(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := platform.CLIOperationLock(p); err != platform.ErrMaintenanceBusy {
		t.Fatalf("second operation lock: %v", err)
	}
	held.Close()
	m := Service{paths: p}
	w := httptest.NewRecorder()
	m.Handler(w, httptest.NewRequest("POST", "/check", strings.NewReader("{}")))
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
			p := platform.Paths{Root: filepath.Join(base, "atom"), UnitDir: base, OpenRC: tc.openRC}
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
			installed := platform.InstallState{Version: "1.2.3", Complete: true, Topology: "bypass", PanelPort: server.Listener.Addr().(*net.TCPAddr).Port}
			if err := platform.WriteJSON(p.State(), installed); err != nil {
				t.Fatal(err)
			}
			if err := platform.SaveChanges(p, &platform.Changes{}); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(p.Data(), "config_custom.yaml")
			userData := filepath.Join(p.Data(), "webinfo", "settings.json")
			binary := p.Bin("atomdns")
			before := map[string]string{config: "old panel", userData: "user data", binary: "old program"}
			for path, content := range before {
				if err := platform.WriteFileAtomic(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ins := &core.Installer{Paths: p}
			backup := core.BackupPath(p, installed.Version)
			worker := &Service{paths: p, job: &platform.MaintenanceJob{Kind: tc.kind}}
			if err := worker.begin(ins, backup, nil); err != nil {
				t.Fatal(err)
			}
			trial := installed
			if tc.kind == "network" {
				if err := worker.Change(func(job *platform.MaintenanceJob) { job.Phase = "awaiting_confirmation" }); err != nil {
					t.Fatal(err)
				}
				trial.PanelPort = 8888
			} else {
				trial.Version = "1.2.4"
				if err := platform.WriteFileAtomic(binary, []byte("candidate program"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := platform.WriteJSON(p.State(), trial); err != nil {
				t.Fatal(err)
			}
			if err := platform.WriteFileAtomic(config, []byte("trial panel"), 0o644); err != nil {
				t.Fatal(err)
			}

			restarted := &Service{paths: p}
			if err := restarted.Recover(); err != nil {
				t.Fatal(err)
			}
			job := restarted.Snapshot()
			if !job.Done || job.Blocking || job.Phase != "restored" {
				t.Fatalf("after restart: %+v", job)
			}
			current, err := platform.LoadState(p)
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
		p := platform.Paths{Root: root}
		lock, err := platform.AdoptOperationLock(p, 3)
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

	p := platform.Paths{Root: filepath.Join(t.TempDir(), "atom")}
	lock, err := platform.OperationLock(p)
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
	next, err := platform.OperationLock(p)
	if err != nil {
		t.Fatalf("operation lock leaked to grandchild: %v", err)
	}
	next.Close()
}

func allowTestWizardProcess(t *testing.T) {
	t.Helper()
	old := platform.ProcessMatches
	platform.ProcessMatches = func(cmdline string) bool {
		return old(cmdline) || strings.Contains(cmdline, os.Args[0])
	}
	t.Cleanup(func() { platform.ProcessMatches = old })
}

func TestMaintenanceFollowsTheResetWizard(t *testing.T) {
	allowTestWizardProcess(t)
	p := platform.Paths{Root: filepath.Join(t.TempDir(), "atom")}
	deadline := time.Now().Add(time.Minute)
	m := &Service{paths: p}
	start := func() {
		// the test binary (atom-installer.test) plays the wizard
		if err := m.Save(platform.MaintenanceJob{ID: "job1", Kind: "reset", Phase: "awaiting_browser", Deadline: &deadline,
			WizardPID: os.Getpid(), WizardCode: "012345", WizardPort: 9996}); err != nil {
			t.Fatal(err)
		}
	}
	wizard := func(phase, msg string) {
		li := platform.ListenInfo{Port: 9996, PID: os.Getpid(), Code: "012345", ResetJob: "job1", Reset: phase, ResetError: msg}
		if err := platform.WriteJSON(p.Run("installer.json"), li); err != nil {
			t.Fatal(err)
		}
	}

	start()
	wizard(platform.ResetPurging, "")
	m.watchReset()
	if job := m.Snapshot(); !job.Done || job.Phase != "reset" || job.WizardCode != "" || job.Blocking {
		t.Fatalf("the reset began: %+v", job)
	}

	start()
	wizard(platform.ResetFailed, "无法读取恢复记录。未做任何更改")
	m.watchReset()
	if job := m.Snapshot(); job.Phase != "failed" || !strings.Contains(job.Error, "无法读取恢复记录") {
		t.Fatalf("a refused reset: %+v", job)
	}

	start()
	os.Remove(p.Run("installer.json"))
	m.watchReset()
	if job := m.Snapshot(); job.Phase != "cancelled" || job.Error == "" {
		t.Fatalf("a wizard that closed: %+v", job)
	}

	// a restarted maintenance service follows a wizard that still waits, and ends a reset whose wizard is gone
	start()
	wizard(platform.ResetWaiting, "")
	restarted := &Service{paths: p}
	if err := restarted.Recover(); err != nil {
		t.Fatal(err)
	}
	if job := restarted.Snapshot(); job.Done {
		t.Fatalf("the waiting wizard is followed again: %+v", job)
	}
	wizard(platform.ResetReady, "")
	for i := 0; i < 40 && !restarted.Snapshot().Done; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if job := restarted.Snapshot(); job.Phase != "reset" {
		t.Fatalf("%+v", job)
	}
	start()
	os.Remove(p.Run("installer.json")) // the wizard is gone
	platform.TestWizardStarting = func() bool { return false }
	defer func() { platform.TestWizardStarting = nil }()
	m.Change(func(job *platform.MaintenanceJob) {
		job.WizardPID = 0
		job.Phase = "preparing"
		job.Package = filepath.Join(p.Root, "pkg.reset-x")
	})
	os.MkdirAll(filepath.Join(p.Root, "pkg.reset-x"), 0o755)
	restarted = &Service{paths: p}
	if err := restarted.Recover(); err != nil {
		t.Fatal(err)
	}
	if job := restarted.Snapshot(); job.Phase != "cancelled" {
		t.Fatalf("%+v", job)
	}
	if _, err := os.Stat(filepath.Join(p.Root, "pkg.reset-x")); !os.IsNotExist(err) {
		t.Errorf("the package nobody got is removed: %v", err)
	}
}

func TestResetJobLockAndRequest(t *testing.T) {
	p := platform.Paths{Root: filepath.Join(t.TempDir(), "atom")}
	m := &Service{paths: p}
	if err := m.Save(platform.MaintenanceJob{ID: "job1", Kind: "reset", Phase: "awaiting_browser"}); err != nil {
		t.Fatal(err)
	}
	lock, err := platform.ResetOperationLock(p, "job1")
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if _, err := platform.ResetOperationLock(p, "other"); err == nil {
		t.Error("a wizard for another job must not start")
	}
	m.Finish("cancelled", nil)
	if _, err := platform.ResetOperationLock(p, "job1"); err == nil {
		t.Error("a wizard for a finished job must not start")
	}

	w := httptest.NewRecorder()
	m.Handler(w, httptest.NewRequest("POST", "/reset", strings.NewReader(`{"keep":true}`)))
	if w.Code != 400 {
		t.Errorf("the reset takes no options: %d", w.Code)
	}
	m.job.Done = false
	w = httptest.NewRecorder()
	m.Handler(w, httptest.NewRequest("POST", "/reset", strings.NewReader(`{}`)))
	if w.Code != 409 {
		t.Errorf("a reset already running: %d", w.Code)
	}
	var body map[string]string
	json.Unmarshal(w.Body.Bytes(), &body)
	if body["error"] == "" {
		t.Errorf("%s", w.Body.String())
	}
}

// Review finding: a maintenance service that restarts after it launched the wizard and before it recorded the
// wizard's process must not remove the package the wizard runs from; it follows that wizard instead.
func TestMaintenanceRestartWhileTheResetWizardStarts(t *testing.T) {
	allowTestWizardProcess(t)
	p := platform.Paths{Root: filepath.Join(t.TempDir(), "atom")}
	pkg := filepath.Join(p.Root, "pkg.reset-x")
	defer func() { platform.TestWizardStarting, RecoverWizardWait = nil, 20*time.Second }()
	preparing := func() {
		m := &Service{paths: p}
		if err := m.Save(platform.MaintenanceJob{ID: "job1", Kind: "reset", Phase: "preparing", Package: pkg}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(pkg, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wizard := func(job, phase string) {
		li := platform.ListenInfo{Port: 9996, PID: os.Getpid(), Code: "012345", ResetJob: job, Reset: phase}
		if err := platform.WriteJSON(p.Run("installer.json"), li); err != nil {
			t.Fatal(err)
		}
	}

	// the run file of the job's wizard is there: it is taken over
	preparing()
	wizard("job1", platform.ResetWaiting)
	platform.TestWizardStarting = func() bool { return true }
	m := &Service{paths: p}
	if err := m.Recover(); err != nil {
		t.Fatal(err)
	}
	job := m.Snapshot()
	if job.Done || job.WizardPID != os.Getpid() || job.WizardCode != "012345" || job.Phase != "awaiting_browser" {
		t.Fatalf("the running wizard is followed: %+v", job)
	}
	if _, err := os.Stat(pkg); err != nil {
		t.Fatalf("the wizard's package stays: %v", err)
	}
	wizard("job1", platform.ResetReady)
	for i := 0; i < 40 && !m.Snapshot().Done; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if job := m.Snapshot(); job.Phase != "reset" {
		t.Fatalf("and its reset is recorded: %+v", job)
	}

	// the wizard was launched but has not written its run file yet: the service waits for it
	preparing()
	os.Remove(p.Run("installer.json"))
	RecoverWizardWait = 5 * time.Second
	go func() {
		time.Sleep(300 * time.Millisecond)
		wizard("job1", platform.ResetWaiting)
	}()
	m = &Service{paths: p}
	if err := m.Recover(); err != nil {
		t.Fatal(err)
	}
	if job := m.Snapshot(); job.Done || job.WizardPID != os.Getpid() {
		t.Fatalf("the starting wizard is waited for: %+v", job)
	}
	if _, err := os.Stat(pkg); err != nil {
		t.Fatalf("the wizard's package stays: %v", err)
	}
	wizard("job1", platform.ResetFailed)
	for i := 0; i < 40 && !m.Snapshot().Done; i++ {
		time.Sleep(100 * time.Millisecond)
	}

	// a wizard of another job is not this reset's: no wizard got the package
	preparing()
	wizard("other", platform.ResetWaiting)
	platform.TestWizardStarting = func() bool { return false }
	m = &Service{paths: p}
	if err := m.Recover(); err != nil {
		t.Fatal(err)
	}
	if job := m.Snapshot(); job.Phase != "cancelled" {
		t.Fatalf("%+v", job)
	}
	if _, err := os.Stat(pkg); !os.IsNotExist(err) {
		t.Errorf("the package no wizard got is removed: %v", err)
	}

	// a wizard process that never writes its run file: the service waits, then cancels
	preparing()
	os.Remove(p.Run("installer.json"))
	platform.TestWizardStarting = func() bool { return true }
	RecoverWizardWait = 500 * time.Millisecond
	m = &Service{paths: p}
	if err := m.Recover(); err != nil {
		t.Fatal(err)
	}
	if job := m.Snapshot(); job.Phase != "cancelled" {
		t.Fatalf("%+v", job)
	}
	if _, err := os.Stat(pkg); err != nil {
		t.Errorf("a process that may still run from the package keeps it (it removes it when it exits): %v", err)
	}
}

func TestOverviewVariantAndSameVersionV3Upgrade(t *testing.T) {
	oldArch := HostArch
	oldV3 := HostAMD64V3
	t.Cleanup(func() {
		HostArch = oldArch
		HostAMD64V3 = oldV3
	})

	p := platform.Paths{Root: filepath.Join(t.TempDir(), "atom")}
	if err := platform.WriteJSON(p.State(), platform.InstallState{Version: "0.4.6", Complete: true, Topology: "bypass", PanelPort: 80}); err != nil {
		t.Fatal(err)
	}
	if err := platform.WriteJSON(filepath.Join(p.Shipped(), "manifest.json"), platform.Manifest{Version: "0.4.6", Arch: "amd64", Libc: "glibc"}); err != nil {
		t.Fatal(err)
	}

	m := New(p)
	readOverview := func() map[string]any {
		w := httptest.NewRecorder()
		m.Handler(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != 200 {
			t.Fatalf("overview status %d: %s", w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Baseline install omits "variant".
	if got := readOverview(); got["version"] != "0.4.6" || got["variant"] != nil {
		t.Fatalf("baseline overview: %+v", got)
	}

	// Same-version upgrade rejected when CPU does not support v3.
	HostArch = func() string { return "amd64" }
	HostAMD64V3 = func() bool { return false }
	w := httptest.NewRecorder()
	m.Handler(w, httptest.NewRequest("POST", "/upgrade", strings.NewReader(`{"version":"0.4.6"}`)))
	if w.Code != 409 {
		t.Fatalf("same-version upgrade on v1 CPU: got %d, want 409", w.Code)
	}

	// v3 install reports variant="v3" and rejects same-version upgrade.
	if err := platform.WriteJSON(filepath.Join(p.Shipped(), "manifest.json"), platform.Manifest{Version: "0.4.6", Arch: "amd64", Variant: "v3", Libc: "glibc"}); err != nil {
		t.Fatal(err)
	}
	if got := readOverview(); got["version"] != "0.4.6" || got["variant"] != "v3" {
		t.Fatalf("v3 overview: %+v", got)
	}
	HostAMD64V3 = func() bool { return true }
	w = httptest.NewRecorder()
	m.Handler(w, httptest.NewRequest("POST", "/upgrade", strings.NewReader(`{"version":"0.4.6"}`)))
	if w.Code != 409 {
		t.Fatalf("same-version upgrade already on v3: got %d, want 409", w.Code)
	}
}
