package wizard

import (
	"atom-installer/internal/core"
	"atom-installer/internal/platform"
	"atom-installer/internal/testutil"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func resetServer(t *testing.T) *Server {
	t.Helper()
	p := platform.Paths{Root: t.TempDir()}
	if err := platform.WriteJSON(p.State(), &platform.InstallState{Version: "1.2.3", Complete: true, Topology: "bypass", LAN: []string{"eth0"}, PanelPort: 80}); err != nil {
		t.Fatal(err)
	}
	r, err := NewResetRun(p, "job1", platform.ListenInfo{Port: 9996, PID: os.Getpid(), Code: "012345"}, p.Run("installer.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(&core.Installer{Paths: p}, "012345")
	s.Reset = r
	testutil.FakeSystemctl(t, "") // the removal asks whether atom's services still run; none does
	return s
}

// installedForReset gives the reset server an installation with data, its marker and the install record.
func installedForReset(t *testing.T, s *Server) {
	t.Helper()
	p := s.ins.Paths
	for path, content := range map[string]string{
		"data/webinfo/atom_proxy.json": `{"settings":{"backend":"sing-box"}}`,
		"data/.atom-data":              `{"version":"1.2.3"}`,
		"bin/atomdns":                  "x",
	} {
		if err := platform.WriteFileAtomic(filepath.Join(p.Root, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := platform.SaveChanges(p, &platform.Changes{}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.Reset.phase = platform.ResetBackingUp
	s.mu.Unlock()
}

func waitResetPhase(t *testing.T, s *Server, want string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if s.State().Reset.Phase == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("phase %q, want %q", s.State().Reset.Phase, want)
}

func TestPrivateRemote(t *testing.T) {
	for addr, want := range map[string]bool{
		"192.168.1.5:5000": true, "10.0.0.86:1": true, "172.16.3.4:1": true, "127.0.0.1:1": true, "[::1]:1": true, "[fd00::1]:1": true,
		"[::ffff:192.168.1.5]:1": true, "8.8.8.8:1": false, "172.32.0.1:1": false, "[2001:db8::1]:1": false, "garbage": false,
	} {
		if got := isPrivateRemote(addr); got != want {
			t.Errorf("%s: %v, want %v", addr, got, want)
		}
	}
}

func TestStateJSONHasNoNulls(t *testing.T) {
	s := NewServer(&core.Installer{Paths: platform.Paths{Root: t.TempDir()}}, "012345")
	data, err := json.Marshal(s.State())
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"problems", "ifaces", "addrs", "port53"} {
		if strings.Contains(string(data), `"`+field+`":null`) {
			t.Errorf("%s is null: the wizard page calls array methods on it", field)
		}
	}
}

func TestWizardRefusesOtherPagesAndHosts(t *testing.T) {
	s := NewServer(&core.Installer{Paths: platform.Paths{Root: t.TempDir()}}, "012345")
	h := s.Handler()
	host, _ := os.Hostname()
	do := func(method, target, ctype, origin, hostHeader string) int {
		var body io.Reader
		if method == "POST" {
			body = strings.NewReader("{}")
		}
		req := httptest.NewRequest(method, target, body)
		req.RemoteAddr = "192.168.1.5:4000"
		req.Header.Set("X-Atom-Install-Code", "012345")
		if hostHeader != "" {
			req.Host = hostHeader
		}
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := do("GET", "/api/state", "", "", "192.168.1.9:9996"); c != 200 {
		t.Errorf("a plain GET by address: %d", c)
	}
	if c := do("GET", "/", "", "http://192.168.1.9:9996", "192.168.1.9:9996"); c != 200 {
		t.Errorf("the page's own origin: %d", c)
	}
	if c := do("GET", "/api/state", "", "", "evil.example:9996"); c != 403 {
		t.Errorf("a rebinding host name: %d", c)
	}
	if host != "" {
		if c := do("GET", "/api/state", "", "", host+":9996"); c != 200 {
			t.Errorf("this machine's own name: %d", c)
		}
	}
	if c := do("POST", "/api/validate", "text/plain", "", "192.168.1.9:9996"); c != 403 {
		t.Errorf("a POST that is not JSON (a cross-site form or no-cors fetch): %d", c)
	}
	if c := do("POST", "/api/validate", "application/json", "https://evil.example", "192.168.1.9:9996"); c != 403 {
		t.Errorf("a POST from another origin: %d", c)
	}
	if c := do("POST", "/api/validate", "application/json", "http://192.168.1.9:9996", "192.168.1.9:9996"); c != 200 {
		t.Errorf("the page's own POST: %d", c)
	}
}

func TestWizardInstallationCode(t *testing.T) {
	s := NewServer(&core.Installer{}, "012345")
	h := s.Handler()
	get := func(path, code string) int {
		r := httptest.NewRequest("GET", "http://127.0.0.1"+path, nil)
		r.RemoteAddr = "127.0.0.1:8888"
		r.Header.Set("X-Atom-Install-Code", code)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if got := get("/", ""); got != 200 {
		t.Fatalf("open the code prompt: %d", got)
	}
	if got := get("/api/job", ""); got != 401 {
		t.Fatalf("missing code: %d", got)
	}
	if got := get("/api/job", "555555"); got != 401 {
		t.Fatalf("wrong code: %d", got)
	}
	if got := get("/api/job", "555556"); got != 429 {
		t.Fatalf("rapid guess: %d", got)
	}
	s.nextGuess = time.Time{}
	if got := get("/api/job", "012345"); got != 200 {
		t.Fatalf("valid code: %d", got)
	}
	s.seen = time.Now().Add(-2 * IdleLimit)
	get("/api/job", "012345")
	if !s.busyOrClosing() || !s.IdleClose() {
		t.Fatal("an authenticated poll must not extend the deadline")
	}
}

func TestFinishAndInstallDoNotRace(t *testing.T) {
	s := NewServer(&core.Installer{Paths: platform.Paths{Root: t.TempDir()}}, "012345")
	h := s.Handler()
	post := func(path string) int {
		req := httptest.NewRequest("POST", path, strings.NewReader("{}"))
		req.RemoteAddr = "127.0.0.1:5000"
		req.Host = "127.0.0.1:9996"
		req.Header.Set("X-Atom-Install-Code", "012345")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	s.job = core.NewJob([]string{"a"}) // a running installation
	if c := post("/api/finish"); c != 409 {
		t.Errorf("finish while an installation runs: %d", c)
	}
	if c := post("/api/free"); c != 409 {
		t.Errorf("a free action while an installation runs: %d", c)
	}
	s.job.Finish(nil, 80)
	if c := post("/api/finish"); c != 200 {
		t.Errorf("finish after the job: %d", c)
	}
	if c := post("/api/install"); c != 409 {
		t.Errorf("an installation after finish was accepted: %d", c)
	}
	if c := post("/api/free"); c != 409 {
		t.Errorf("a free action after finish was accepted: %d", c)
	}
}

func TestOneWayToClose(t *testing.T) {
	s := NewServer(&core.Installer{Paths: platform.Paths{Root: t.TempDir()}}, "012345")
	s.job = core.NewJob([]string{"a"})
	if s.RequestClose() {
		t.Error("a running installation refuses to close")
	}
	s.mu.Lock()
	s.seen = time.Now().Add(-2 * IdleLimit)
	s.mu.Unlock()
	if s.IdleClose() {
		t.Error("the idle timer must not end a running installation")
	}
	s.job.Finish(nil, 80)
	s.job.SetFinishedAt(time.Now().Add(-2 * afterDoneLimit))
	if !s.IdleClose() {
		t.Error("a finished installation that nobody uses closes")
	}
	if !s.closing {
		t.Error("closing must be set before the wizard exits")
	}
	if !s.busyOrClosing() {
		t.Error("nothing is accepted once closing")
	}

	s2 := NewServer(&core.Installer{Paths: platform.Paths{Root: t.TempDir()}}, "012345")
	if s2.IdleClose() {
		t.Error("a wizard that was just used does not close")
	}
	s2.mu.Lock()
	s2.seen = time.Now().Add(-2 * IdleLimit)
	s2.mu.Unlock()
	if !s2.IdleClose() {
		t.Error("an unused wizard closes after the idle limit")
	}
}

func TestResetWizardWaitsThenHoldsUntilInstalled(t *testing.T) {
	s := resetServer(t)
	if !s.busyOrClosing() {
		t.Error("nothing installs before the reset")
	}
	if v := s.State().Reset; v == nil || v.Phase != platform.ResetWaiting || v.Previous.LAN[0] != "eth0" || v.PanelPort != 80 {
		t.Fatalf("the page sees the waiting reset: %+v", v)
	}
	// the code alone does not reset: only the reset request does
	post := func(path string) int {
		r := httptest.NewRequest("POST", "http://127.0.0.1"+path, strings.NewReader("{}"))
		r.RemoteAddr = "127.0.0.1:8888"
		r.Header.Set("X-Atom-Install-Code", "012345")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code
	}
	s.mu.Lock()
	s.Reset.deadline = time.Now().Add(-time.Second)
	s.mu.Unlock()
	if code := post("/api/reset"); code != 409 {
		t.Fatalf("a reset asked for too late: %d", code)
	}
	if s.State().Reset.Phase != platform.ResetWaiting {
		t.Fatal("a late request changes nothing")
	}
	if !s.IdleClose() || !s.closing {
		t.Fatal("a reset nobody opened in time ends the wizard")
	}

	s = resetServer(t)
	s.mu.Lock()
	s.Reset.phase = platform.ResetPurging
	s.mu.Unlock()
	if s.RequestClose() {
		t.Fatal("the wizard cannot be closed while it resets")
	}
	s.setResetPhase(platform.ResetReady, "")
	var li platform.ListenInfo
	if err := platform.ReadJSON(s.Reset.runFile, &li); err != nil || li.Reset != platform.ResetReady || li.ResetJob != "job1" || li.Code != "012345" {
		t.Fatalf("the maintenance service reads the phase from the run file: %+v %v", li, err)
	}
	s.mu.Lock()
	s.seen = time.Now().Add(-2 * IdleLimit)
	s.mu.Unlock()
	if s.busyOrClosing() {
		t.Error("after the reset the wizard takes an installation whenever it comes")
	}
	if s.RequestClose() || post("/api/finish") != 409 {
		t.Error("without a successful installation the machine has no DNS: the wizard stays")
	}
	if v := s.State().Reset; v.AutoInstall == nil || v.AutoInstall.Sub(time.Now()) < IdleLimit-time.Minute {
		t.Errorf("the default installation is due idleLimit after the reset: %+v", v.AutoInstall)
	}
	// a failed installation moves the default installation idleLimit after it
	s.job = core.NewJob([]string{"a"})
	s.job.Finish(os.ErrNotExist, 0)
	s.mu.Lock()
	at, due := s.autoInstallAt()
	s.mu.Unlock()
	if !due || at.Before(time.Now().Add(IdleLimit-time.Minute)) {
		t.Errorf("after a failed installation: %v %v", at, due)
	}
	s.job = core.NewJob([]string{"a"})
	s.job.Finish(nil, 80)
	if !s.RequestClose() {
		t.Error("an installed machine lets the wizard go")
	}
}

func TestResetRefusedBeforeAnyChangeEndsTheWizard(t *testing.T) {
	s := resetServer(t)
	// changes.json that cannot be read: the reset must stop before the backup
	if err := os.WriteFile(s.ins.Paths.Changes(), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.Reset.phase = platform.ResetBackingUp
	s.mu.Unlock()
	s.runReset()
	v := s.State().Reset
	if v.Phase != platform.ResetFailed || !strings.Contains(v.Error, "未做任何更改") {
		t.Fatalf("%+v", v)
	}
	if _, err := os.Stat(s.ins.Paths.State()); err != nil {
		t.Fatalf("nothing was removed: %v", err)
	}
	if _, err := os.Stat(s.ins.Paths.Backup()); !os.IsNotExist(err) {
		t.Fatalf("no backup either: %v", err)
	}
}

// Review finding: every write of the run file (it holds the code) is 0600, not only the first one.
func TestResetRunFileAndLogStayPrivate(t *testing.T) {
	s := resetServer(t)
	runFile := s.Reset.runFile
	// a run file that somehow has a wider mode is narrowed by the next phase
	if err := os.MkdirAll(filepath.Dir(runFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runFile, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{platform.ResetBackingUp, platform.ResetPurging, platform.ResetPurgeFailed, platform.ResetReady, platform.ResetFailed} {
		s.setResetPhase(phase, "")
		info, err := os.Stat(runFile)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: the run file with the code is root only: %v %v", phase, info.Mode(), err)
		}
		var li platform.ListenInfo
		if err := platform.ReadJSON(runFile, &li); err != nil || li.Code != "012345" || li.Reset != phase {
			t.Fatalf("%s: %+v %v", phase, li, err)
		}
	}
	// the OpenRC wizard log, where the reset wizard prints its code
	log := filepath.Join(t.TempDir(), "run", "installer.log")
	if err := platform.PrivateLog(log); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(log); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("a new log is root only: %v %v", info, err)
	}
	os.Chmod(log, 0o644)
	os.WriteFile(log, []byte("安装码  111111\n"), 0o644)
	if err := platform.PrivateLog(log); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(log); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("an existing log is narrowed: %v %v", info, err)
	}
	if got, _ := os.ReadFile(log); string(got) != "安装码  111111\n" {
		t.Errorf("the log is appended to, not truncated: %q", got)
	}
	script, err := os.ReadFile("../../scripts/install.sh.in")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), `chmod 600 "$ROOT/run/installer.log"`) {
		t.Error("install.sh creates the OpenRC wizard log root only as well")
	}
}

// Review finding: a removal that failed (or left the data) must not end in ready, where the default
// installation would take the old data over; the page can try the removal again.
func TestResetRemovalFailureIsRetryableAndNeverKeepsData(t *testing.T) {
	s := resetServer(t)
	p := s.ins.Paths
	installedForReset(t, s)
	defer func() { ResetUninstall = core.UninstallForReset }()

	calls := 0
	ResetUninstall = func(platform.Paths, []string, platform.Logger) (string, error) {
		calls++
		return "", os.ErrPermission // e.g. stopping the maintenance service failed: nothing was removed
	}
	s.runReset()
	v := s.State().Reset
	if v.Phase != platform.ResetPurgeFailed || !strings.Contains(v.Error, "移除旧的安装没有完成") || v.Backup == "" {
		t.Fatalf("a failed removal is reported, not ready: %+v", v)
	}
	if v.Job.Steps[1].Status != "fail" {
		t.Errorf("the removal step failed: %+v", v.Job.Steps)
	}
	var li platform.ListenInfo
	if platform.ReadJSON(s.Reset.runFile, &li); li.Reset != platform.ResetPurgeFailed {
		t.Errorf("the maintenance service sees it too: %+v", li)
	}
	if !platform.HasData(p) {
		t.Fatal("the test expects the old data to be there")
	}
	if !s.busyOrClosing() || s.RequestClose() {
		t.Error("no installation and no closing while the old installation is still there")
	}
	s.mu.Lock()
	s.seen = time.Now().Add(-2 * IdleLimit)
	s.mu.Unlock()
	if closed, hold := s.resetIdle(); closed || !hold || s.job != nil {
		t.Errorf("the idle timer neither closes nor installs: %v %v %v", closed, hold, s.job)
	}
	if s.State().Reset.AutoInstall != nil {
		t.Error("no default installation is announced")
	}

	// a removal that reports success but leaves the data is not a reset either
	ResetUninstall = func(platform.Paths, []string, platform.Logger) (string, error) { calls++; return "", nil }
	post := func() int {
		r := httptest.NewRequest("POST", "http://127.0.0.1/api/reset", strings.NewReader("{}"))
		r.RemoteAddr = "127.0.0.1:8888"
		r.Header.Set("X-Atom-Install-Code", "012345")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code
	}
	if code := post(); code != 202 {
		t.Fatalf("the page retries the removal: %d", code)
	}
	waitResetPhase(t, s, platform.ResetPurgeFailed)
	if e := s.State().Reset.Error; !strings.Contains(e, p.Data()) {
		t.Errorf("the leftover is named: %q", e)
	}

	// the retry that removes everything reaches ready; the backup is not taken again
	backup := s.State().Reset.Backup
	ResetUninstall = func(p platform.Paths, keep []string, log platform.Logger) (string, error) {
		calls++
		for _, d := range []string{"data", "bin", "etc"} {
			os.RemoveAll(filepath.Join(p.Root, d))
		}
		return "", nil
	}
	if code := post(); code != 202 {
		t.Fatalf("retry: %d", code)
	}
	waitResetPhase(t, s, platform.ResetReady)
	if v := s.State().Reset; v.Backup != backup || v.AutoInstall == nil || v.Job.Steps[1].Status != "ok" {
		t.Errorf("after the retry: %+v", v)
	}
	if calls != 3 {
		t.Errorf("removal attempts: %d", calls)
	}
	// even with a data marker back (a failed installation, say), a reset installation never keeps data
	platform.WriteFileAtomic(platform.DataMarker(p), []byte("{}"), 0o600)
	if s.keepExistingData() {
		t.Error("after a reset the installation starts from the default settings")
	}
	if code := post(); code != 200 {
		t.Errorf("once ready, the reset request only reports: %d", code)
	}
}

// Review finding: the panel's writes are drained before the backup and refused until the old installation is gone.
func TestResetHoldsPanelWritesFromBackupToRemoval(t *testing.T) {
	s := resetServer(t)
	p := s.ins.Paths
	installedForReset(t, s)
	defer func() { ResetUninstall = core.UninstallForReset }()

	// a panel write in progress: it holds the shared lock and finishes after the reset asked for the backup
	if err := os.MkdirAll(p.Run(""), 0o755); err != nil {
		t.Fatal(err)
	}
	panel, err := os.OpenFile(p.Run(platform.PanelWriteLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer panel.Close()
	if err := syscall.Flock(int(panel.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	refused := 0
	ResetUninstall = func(p platform.Paths, keep []string, log platform.Logger) (string, error) {
		// a new panel write between the backup and the removal is refused
		f, err := os.Open(p.Run(platform.PanelWriteLock))
		if err != nil {
			t.Error(err)
			return "", err
		}
		defer f.Close()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
			refused++
		}
		for _, d := range []string{"data", "bin", "etc"} {
			os.RemoveAll(filepath.Join(p.Root, d))
		}
		return "", nil
	}
	done := make(chan struct{})
	go func() { s.runReset(); close(done) }()
	time.Sleep(300 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("the reset waited for the write in progress")
	default:
	}
	if err := os.WriteFile(filepath.Join(p.Data(), "webinfo", "late.json"), []byte("late"), 0o600); err != nil {
		t.Fatal(err)
	}
	syscall.Flock(int(panel.Fd()), syscall.LOCK_UN)
	<-done
	v := s.State().Reset
	if v.Phase != platform.ResetReady {
		t.Fatalf("%+v", v)
	}
	if got, err := os.ReadFile(filepath.Join(v.Backup, "data", "webinfo", "late.json")); err != nil || string(got) != "late" {
		t.Errorf("the write that was in progress is in the backup: %q %v", got, err)
	}
	if refused != 1 {
		t.Error("panel writes are refused until the old installation is gone")
	}
	if s.Reset.writes != nil {
		t.Error("the lock is let go once the old installation is gone")
	}
}

// Review finding (round 2): a DNS service that cannot be stopped (`systemctl disable --now` fails, it keeps
// running) stops the reset before anything is deleted: reset_failed with the data and the backup there and the
// panel's writes still held; the retry, once the service stops, reaches ready.
func TestResetStopsWhileTheOldDNSServiceRuns(t *testing.T) {
	s := resetServer(t)
	s.ins.Paths.UnitDir = t.TempDir()
	p := s.ins.Paths
	installedForReset(t, s)
	testutil.InstalledWithServices(t, p)
	testutil.ShortStopWait(t)
	stub := testutil.FakeSystemctl(t, platform.DNSUnitName)
	os.WriteFile(filepath.Join(stub, "stuck"), []byte(platform.DNSUnitName), 0o644)

	s.runReset()
	v := s.State().Reset
	if v.Phase != platform.ResetPurgeFailed || !strings.Contains(v.Error, platform.DNSUnitName) || v.Backup == "" {
		t.Fatalf("a DNS service that did not stop is not ready: %+v", v)
	}
	if !platform.HasData(p) || !platform.FileExists(p.State()) || !platform.FileExists(p.DNSUnit()) || !platform.FileExists(p.Bin("atomdns")) {
		t.Fatal("nothing is deleted while the old service runs")
	}
	if _, err := os.Stat(filepath.Join(v.Backup, "data", ".atom-data")); err != nil {
		t.Errorf("the backup is kept: %v", err)
	}
	if s.Reset.writes == nil {
		t.Error("the panel's writes stay held")
	}

	// a stop that reports success while the service still runs is not enough either
	os.Remove(filepath.Join(stub, "stuck"))
	if _, err := core.UninstallForReset(p, []string{"backup"}, &testutil.RecLogger{}); err == nil || !strings.Contains(err.Error(), "仍在运行") || !platform.HasData(p) {
		t.Fatalf("a service still active after its stop: %v (data kept: %v)", err, platform.HasData(p))
	}

	os.WriteFile(filepath.Join(stub, "running"), nil, 0o644)
	r := httptest.NewRequest("POST", "http://127.0.0.1/api/reset", strings.NewReader("{}"))
	r.RemoteAddr = "127.0.0.1:8888"
	r.Header.Set("X-Atom-Install-Code", "012345")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 202 {
		t.Fatalf("retry: %d", w.Code)
	}
	waitResetPhase(t, s, platform.ResetReady)
	if err := core.VerifyPurged(p); err != nil || s.Reset.writes != nil {
		t.Errorf("after the retry: %v %v", err, s.Reset.writes)
	}
	// the check before ready also asks: an old service still running is not a removal
	os.WriteFile(filepath.Join(stub, "running"), []byte(platform.DNSUnitName), 0o644)
	if err := core.VerifyPurged(p); err == nil || !strings.Contains(err.Error(), platform.DNSUnitName) {
		t.Errorf("a service still running: %v", err)
	}
}

// Review finding (round 4, P2): a status query that times out once after the data is gone leaves the reset in
// reset_failed; with nobody at the page, the idle timer tries the removal again and reaches ready, from which
// the default installation is due.
func TestResetRetriesARemovalThatDidNotComplete(t *testing.T) {
	s := resetServer(t)
	p := s.ins.Paths
	installedForReset(t, s)
	defer func() { ResetUninstall = core.UninstallForReset }()
	ResetUninstall = func(p platform.Paths, keep []string, log platform.Logger) (string, error) {
		for _, d := range []string{"data", "bin", "etc"} {
			os.RemoveAll(filepath.Join(p.Root, d))
		}
		return "", nil
	}
	stub := testutil.FakeSystemctl(t, "")
	os.WriteFile(filepath.Join(stub, "slow"), []byte("0.5"), 0o644)
	testutil.SetStopWait(t, 100*time.Millisecond)
	s.runReset()
	if v := s.State().Reset; v.Phase != platform.ResetPurgeFailed || platform.HasData(p) || v.AutoInstall != nil {
		t.Fatalf("the data is gone but the check timed out: %+v", v)
	}

	// before resetRetryEvery the timer waits; after it, it tries again
	if _, hold := s.resetIdle(); !hold || s.State().Reset.Phase != platform.ResetPurgeFailed {
		t.Fatal("no retry right after the failure")
	}
	os.Remove(filepath.Join(stub, "slow"))
	s.mu.Lock()
	s.Reset.failedAt = time.Now().Add(-ResetRetryEvery)
	s.mu.Unlock()
	if closed, hold := s.resetIdle(); closed || !hold {
		t.Fatalf("the wizard stays: %v %v", closed, hold)
	}
	waitResetPhase(t, s, platform.ResetReady)
	if v := s.State().Reset; v.AutoInstall == nil || v.Job.Steps[1].Status != "ok" {
		t.Errorf("the default installation is due after the retry: %+v", v)
	}
}
