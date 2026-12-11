package container

import (
	"atom-installer/internal/core"
	"atom-installer/internal/maintenance"
	"atom-installer/internal/platform"
	"atom-installer/internal/release"
	"atom-installer/internal/testutil"
	"atom-installer/internal/wizard"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func containerServer(t *testing.T, p platform.Paths, firstRun bool) (*wizard.Server, func(method, path, body string) (int, map[string]any)) {
	t.Helper()
	testutil.FakeCommands(t, map[string]string{"nft": "", "ip": ""}) // the probe looks for them
	ins := &core.Installer{Paths: p, PkgDir: p.Shipped(), Version: "1.2.3", InstallerPort: 4321}
	s := wizard.NewServer(ins, "123456")
	s.FirstRun = firstRun
	env, _ := testutil.FakeProbeEnv("1fffffffff", nil, "", 1, 1)
	s.SetProbe(&platform.ProbeCache{Env: env})
	h := s.Handler()
	do := func(method, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "10.0.0.9:5555"
		req.Host = "10.0.0.201"
		req.Header.Set("X-Atom-Install-Code", "123456")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := &recorder{header: http.Header{}}
		h.ServeHTTP(rec, req)
		var m map[string]any
		json.Unmarshal(rec.body.Bytes(), &m)
		return rec.code, m
	}
	return s, do
}

type recorder struct {
	header http.Header
	body   bytes.Buffer
	code   int
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }

func (r *recorder) WriteHeader(c int) { r.code = c }

func TestContainerStateAndEnvironment(t *testing.T) {
	p := containerPaths(t)
	_, do := containerServer(t, p, true)
	code, m := do("GET", "/api/state", "")
	if code != 200 || m["deployment"] != "container" {
		t.Fatalf("%d %v", code, m)
	}
	c, _ := m["container"].(map[string]any)
	if checks, _ := c["checks"].([]any); len(checks) != 4 {
		t.Errorf("checks %v", c)
	}
	sys, _ := m["system"].(map[string]any)
	if probs, _ := sys["problems"].([]any); len(probs) != 0 {
		t.Errorf("problems %v", probs)
	}
	if p53, _ := m["port53"].([]any); len(p53) != 0 {
		t.Errorf("port 53 is not looked at: %v", p53)
	}
	if code, _ := do("POST", "/api/free", `{"kind":"unit","unit":"x"}`); code != 409 {
		t.Errorf("free: %d", code)
	}
}

func TestContainerEnvironmentProblemsStopTheInstallation(t *testing.T) {
	p := containerPaths(t)
	s, do := containerServer(t, p, true)
	env, _ := testutil.FakeProbeEnv("0", nil, "", 1, 1)
	s.SetProbe(&platform.ProbeCache{Env: env})
	code, m := do("GET", "/api/state", "")
	sys, _ := m["system"].(map[string]any)
	if probs, _ := sys["problems"].([]any); code != 200 || len(probs) != 1 || probs[0] != "缺少 NET_ADMIN" {
		t.Fatalf("%d %v", code, m)
	}
	code, m = do("POST", "/api/install", `{"lan":["eth0"],"panel_port":80,"mixed_port":7890,"backend":"sing-box"}`)
	if code != 400 || !strings.Contains(m["error"].(string), "缺少 NET_ADMIN") {
		t.Errorf("install: %d %v", code, m)
	}
}

func TestContainerValidationIsSingleNIC(t *testing.T) {
	p := containerPaths(t)
	s, _ := containerServer(t, p, true)
	cfg := core.Config{Topology: "gateway", WAN: "eth1", LANGateway: "1.1.1.1", ClientNets: "10.0.0.0/24", LAN: []string{"nope0"},
		PanelPort: 80, MixedPort: 7890, Backend: "sing-box", FakeIPRange: core.DefaultFakeIP, Domestic: core.DefaultDomestic, Foreign: core.DefaultForeign}
	errs := s.ValidateConfig(&cfg)
	if cfg.Topology != "bypass" || cfg.WAN != "" || cfg.ClientNets != "" {
		t.Errorf("not forced to the single NIC: %+v", cfg)
	}
	for _, e := range errs {
		if e.Field == "topology" || e.Field == "wan" || e.Field == "client_nets" || e.Field == "lan_gateway" || e.Field == "panel_port" {
			t.Errorf("unexpected %v", e)
		}
	}
	if len(errs) != 1 || errs[0].Field != "lan" {
		t.Errorf("only the unknown interface is wrong: %v", errs)
	}
	// the first wizard's own port is free for the panel; another wizard's is not
	cfg.LAN = nil
	if ifs := platform.ListInterfaces(); len(ifs) == 1 {
		if errs := s.ValidateConfig(&cfg); len(errs) != 0 || cfg.LAN[0] != ifs[0].Name {
			t.Errorf("the only interface is the LAN: %v %v", errs, cfg.LAN)
		}
	}
	s.Ins().InstallerPort = 80
	cfg.LAN = []string{"nope0"}
	has := func(errs []core.FieldError, field string) bool {
		for _, e := range errs {
			if e.Field == field {
				return true
			}
		}
		return false
	}
	if has(s.ValidateConfig(&cfg), "panel_port") {
		t.Error("the first wizard's port was refused for the panel")
	}
	s.FirstRun = false
	if !has(s.ValidateConfig(&cfg), "panel_port") {
		t.Error("another wizard's port was accepted for the panel")
	}
}

func TestPanelTempOnlyWhenTheWizardHoldsThePort(t *testing.T) {
	p := containerPaths(t)
	s, _ := containerServer(t, p, true)
	s.Ins().InstallerPort = 80
	if port, err := s.PanelTemp(8080); err != nil || port != 0 {
		t.Errorf("another port: %d %v", port, err)
	}
	port, err := s.PanelTemp(80)
	if err != nil || port == 0 || port == 80 {
		t.Errorf("same port: %d %v", port, err)
	}
	s.FirstRun = false
	if port, _ := s.PanelTemp(80); port != 0 {
		t.Errorf("a wizard beside the panel: %d", port)
	}
}

func TestFirstWizardClosesOnlyAfterAnInstallation(t *testing.T) {
	p := containerPaths(t)
	s, _ := containerServer(t, p, true)
	s.SetSeen(time.Now().Add(-24 * time.Hour))
	if s.BusyOrClosing() {
		t.Error("a container wizard has no idle limit")
	}
	if s.RequestClose() || s.IdleClose() {
		t.Error("closed without an installation")
	}
	job := core.NewJob(core.ContainerInstallSteps)
	job.Finish(nil, 80)
	s.SetJob(job)
	if !s.RequestClose() {
		t.Error("an installation is done: it may close")
	}
}

func TestContainerInstallStepsHaveNoDependenciesOrPrograms(t *testing.T) {
	p := containerPaths(t)
	ins := &core.Installer{Paths: p}
	if got := strings.Join(ins.StepNames(), ","); got != "配置,网络,启动,设置,自检" {
		t.Errorf("%s", got)
	}
	if got := len((&core.Installer{Paths: platform.Paths{Root: "/x"}}).StepNames()); got != 7 {
		t.Errorf("%d steps on a machine", got)
	}
}

func TestNetworkStepWritesStateAndLoadsRules(t *testing.T) {
	p := containerPaths(t)
	bin := testutil.FakeCommands(t, map[string]string{"nft": "", "ip": `[ "$1 $2" = "rule show" ] && cat "$D/rules"`})
	os.WriteFile(filepath.Join(bin, "rules"), []byte(core.ReplyRule+"\n"), 0o644) // an earlier installation had the option
	old := platform.SyncNftFn
	var loaded bool
	platform.SyncNftFn = func(_ platform.Paths, _, loadAtom bool, _ string) error { loaded = loadAtom; return nil }
	defer func() { platform.SyncNftFn = old }()
	ins := &core.Installer{Paths: p, Version: "1.2.3"}
	j := core.NewJob(core.ContainerInstallSteps)
	err := ins.StepNetworkContainer(core.Config{LAN: []string{"eth0"}, PanelPort: 8080}, j)
	if err != nil {
		t.Fatal(err)
	}
	st, err := platform.LoadState(p)
	if err != nil || st.Topology != "bypass" || st.LAN[0] != "eth0" || st.PanelPort != 8080 || st.Complete || st.ReplyVia != "" {
		t.Errorf("%+v %v", st, err)
	}
	if !loaded {
		t.Error("the rules were not loaded")
	}
	if _, err := os.Stat(p.Changes()); err == nil {
		t.Error("the container keeps no changes.json")
	}
	calls, _ := os.ReadFile(filepath.Join(bin, "calls"))
	if !strings.Contains(string(calls), "ip rule del fwmark "+platform.ReplyMark) {
		t.Errorf("the reply routing of an earlier installation was not taken away:\n%s", calls)
	}
}

func TestNetworkStepFailsWhereAcceptRedirectsCannotBeWritten(t *testing.T) {
	// /proc/sys is read-only in Docker: the error names the compose line
	p := containerPaths(t)
	testutil.FakeCommands(t, map[string]string{"nft": "", "ip": ""})
	old := platform.SyncNftFn
	platform.SyncNftFn = func(platform.Paths, bool, bool, string) error { return nil }
	defer func() { platform.SyncNftFn = old }()
	ins := &core.Installer{Paths: p, Version: "1.2.3"}
	err := ins.StepNetworkContainer(core.Config{LAN: []string{"no-such-nic0"}, PanelPort: 80, ReplyVia: true, Router: "10.0.0.1"}, core.NewJob(core.ContainerInstallSteps))
	if err == nil || !strings.Contains(err.Error(), "sysctls") || !strings.Contains(err.Error(), "accept_redirects=0") {
		t.Fatalf("%v", err)
	}
}

func TestTeardownRemovesOnlyWhatTheInstallationLoaded(t *testing.T) {
	p := containerPaths(t)
	bin := testutil.FakeCommands(t, map[string]string{"nft": "", "ip": ""})
	s, _ := testSup(t, p, shSpec("atom-sing-box", `exec sleep 30`), shSpec("atom-mihomo", `exec sleep 30`), shSpec("atom-sing-box-ref1nd", `exec sleep 30`), shSpec("atom-dns", `exec sleep 30`))
	closeAll, err := serveContainerSockets(p, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll()
	if err := s.Start(bg, "atom-dns"); err != nil {
		t.Fatal(err)
	}
	core.ContainerTeardown(p, platform.StderrLogger{})
	if st := s.list()[2].State; st != "stopped" {
		t.Errorf("atom-dns %s", st)
	}
	calls, _ := os.ReadFile(filepath.Join(bin, "calls"))
	for _, want := range []string{"nft delete table inet atom", "ip rule del fwmark " + platform.Fwmark + " lookup " + platform.RouteTable, "ip route flush table " + platform.RouteTable} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("missing %q in\n%s", want, calls)
		}
	}
	if strings.Contains(string(calls), "fwmark "+platform.ReplyMark) {
		t.Errorf("a reply rule that is not there was deleted:\n%s", calls)
	}
	if strings.Contains(string(calls), "atom_wan") || strings.Contains(string(calls), "ip_forward") {
		t.Errorf("a gateway's things were touched:\n%s", calls)
	}
}

func TestContainerBackupItemsLeaveTheImageAlone(t *testing.T) {
	p := containerPaths(t)
	if err := os.MkdirAll(p.Data()+"/sub_config", 0o755); err != nil {
		t.Fatal(err)
	}
	platform.WriteJSON(p.State(), platform.InstallState{Version: "1.0.0", Complete: true, LAN: []string{"eth0"}})
	os.WriteFile(p.Etc("atom.nft"), []byte("table inet atom\n"), 0o644)
	os.WriteFile(p.Data()+"/sub_config/atom_rules.yaml", []byte("x"), 0o644)
	os.MkdirAll(p.Backup()+"/reset-old/data", 0o755) // an earlier backup must not be copied into this one
	os.WriteFile(p.Backup()+"/reset-old/data/big", []byte("x"), 0o644)
	ins := &core.Installer{Paths: p}
	dir := filepath.Join(p.Backup(), "reconfigure-test")
	if err := ins.MakeBackup(dir); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"etc/install.json", "etc/atom.nft", "data/sub_config/atom_rules.yaml", core.AbsentList} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	for _, f := range []string{"bin", "share", "units", "reset-old"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("%s was backed up", f)
		}
	}
}

func TestEnsurePanelPort(t *testing.T) {
	p := containerPaths(t)
	os.MkdirAll(p.Data(), 0o755)
	cfg := "api:\n  http: \"0.0.0.0:41234\"\n"
	os.WriteFile(p.Data()+"/config_custom.yaml", []byte(cfg), 0o644)
	changed, err := ensurePanelPort(p, &platform.InstallState{PanelPort: 80}, true)
	if err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	data, _ := os.ReadFile(p.Data() + "/config_custom.yaml")
	if !strings.Contains(string(data), `"0.0.0.0:80"`) {
		t.Errorf("%s", data)
	}
	if changed, _ := ensurePanelPort(p, &platform.InstallState{PanelPort: 80}, true); changed {
		t.Error("changed again")
	}
}

func installedContainer(t *testing.T, p platform.Paths) {
	t.Helper()
	if err := platform.WriteJSON(p.State(), platform.InstallState{Version: "1.2.3", Complete: true, Topology: "bypass", LAN: []string{"eth0"}, PanelPort: 8080, ReplyVia: "10.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(p.Data()+"/webinfo", 0o755)
	os.WriteFile(p.Data()+"/webinfo/atom_auth.json", []byte(`{"key":"k"}`), 0o600)
	os.WriteFile(p.Data()+"/webinfo/atom_proxy.json", []byte(`{"nodes":[]}`), 0o600)
	os.WriteFile(p.Data()+"/.atom-data", []byte(`{"version":"1.2.3"}`), 0o644)
	os.WriteFile(p.Data()+"/config_custom.yaml", []byte("api:\n  http: \"0.0.0.0:8080\"\n"), 0o644)
}

func TestReconfigureOpensAWizardBesideThePanel(t *testing.T) {
	p := containerPaths(t)
	installedContainer(t, p)
	s, _ := testSup(t, p, shSpec("atom-sing-box", `exec sleep 30`), shSpec("atom-mihomo", `exec sleep 30`), shSpec("atom-sing-box-ref1nd", `exec sleep 30`), shSpec("atom-dns", `exec sleep 30`))
	host := newWizardHost(p, s)
	setWizardHost(host)
	defer setWizardHost(nil)
	closeAll, err := serveContainerSockets(p, s, host)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll()
	c := platform.ContainerInit{Socket: p.Run(platform.ControlSocket)}
	var first, second reconfigureReply
	if err := c.Call(5*time.Second, "POST", "/reconfigure", map[string]bool{}, &first); err != nil {
		t.Fatal(err)
	}
	defer host.cur.server.Stop(false)
	if first.Port == 0 || len(first.Code) != 6 || len(first.URLs) == 0 {
		t.Fatalf("%+v", first)
	}
	if err := c.Call(5*time.Second, "POST", "/reconfigure", map[string]bool{}, &second); err != nil || second.Port != first.Port || second.Code != first.Code {
		t.Errorf("a second run must show the same wizard: %+v %v", second, err)
	}
	// the wizard answers, with the installed network as its current one
	req, _ := http.NewRequest("GET", "http://127.0.0.1:"+strconv.Itoa(first.Port)+"/api/state", nil)
	req.Header.Set("X-Atom-Install-Code", first.Code)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var st struct {
		Deployment  string      `json:"deployment"`
		Reconfigure bool        `json:"reconfigure"`
		Current     core.Config `json:"current"`
	}
	if err := json.Unmarshal(data, &st); err != nil || st.Deployment != "container" || !st.Reconfigure ||
		st.Current.PanelPort != 8080 || !st.Current.ReplyVia || st.Current.Router != "10.0.0.1" || st.Current.LAN[0] != "eth0" {
		t.Errorf("%v %s", err, data)
	}
	// the operation lock is held: a reset cannot start meanwhile
	if _, err := platform.OperationLock(p); !errors.Is(err, platform.ErrMaintenanceBusy) {
		t.Errorf("operation lock: %v", err)
	}
}

func TestReconfigureNeedsAnInstallation(t *testing.T) {
	p := containerPaths(t)
	s, _ := testSup(t, p, shSpec("atom-dns", `exec sleep 30`))
	host := newWizardHost(p, s)
	if _, err := host.reconfigure(); err == nil || !strings.Contains(err.Error(), "没有已完成的安装") {
		t.Errorf("%v", err)
	}
	if _, err := platform.OperationLock(p); err != nil {
		t.Errorf("the lock was kept: %v", err)
	}
}

func TestResetFromThePanelHandsOverToTheContainerWizard(t *testing.T) {
	p := containerPaths(t)
	testutil.FakeCommands(t, map[string]string{"nft": "", "ip": ""})
	installedContainer(t, p)
	os.MkdirAll(p.Data()+"/rule", 0o755)
	os.WriteFile(p.Data()+"/rule/geosite.dat", []byte("big"), 0o644)
	os.MkdirAll(p.Backup()+"/reconfigure-20250101-000000.000000000", 0o755)
	os.WriteFile(p.Backup()+"/reconfigure-20250101-000000.000000000/keep", []byte("x"), 0o644)
	s, _ := testSup(t, p, shSpec("atom-sing-box", `exec sleep 30`), shSpec("atom-mihomo", `exec sleep 30`), shSpec("atom-sing-box-ref1nd", `exec sleep 30`), shSpec("atom-dns", `exec sleep 30`))
	host := newWizardHost(p, s)
	setWizardHost(host)
	defer setWizardHost(nil)
	closeAll, err := serveContainerSockets(p, s, host)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll()
	if err := s.Start(bg, "atom-dns"); err != nil {
		t.Fatal(err)
	}
	maint := &http.Client{Transport: unixTransport(p.Run(platform.MaintenanceSocket))}
	call := func(method, path string) (int, map[string]any) {
		req, _ := http.NewRequest(method, "http://m"+path, strings.NewReader("{}"))
		resp, err := maint.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		var m map[string]any
		json.Unmarshal(data, &m)
		return resp.StatusCode, m
	}
	if code, m := call("POST", "/reset"); code != 202 {
		t.Fatalf("reset: %d %v", code, m)
	}
	// the panel finds the wizard in the job: its port, code and addresses
	var job map[string]any
	testutil.WaitFor(t, "awaiting_browser", func() bool {
		_, m := call("GET", "/")
		job, _ = m["job"].(map[string]any)
		return job != nil && job["phase"] == "awaiting_browser"
	})
	port, code := int(job["wizard_port"].(float64)), job["wizard_code"].(string)
	if port == 0 || len(code) != 6 || job["kind"] != "reset" {
		t.Fatalf("%v", job)
	}
	defer host.cur.server.Stop(false)
	if urls, _ := job["wizard_urls"].([]any); len(urls) == 0 {
		t.Errorf("no addresses: %v", job)
	}
	// a second reset while this one waits is refused
	if c, _ := call("POST", "/reset"); c != 409 {
		t.Errorf("second reset: %d", c)
	}
	// the browser confirms
	wizard := func(method, path string) map[string]any {
		req, _ := http.NewRequest(method, "http://127.0.0.1:"+strconv.Itoa(port)+path, strings.NewReader("{}"))
		req.Header.Set("X-Atom-Install-Code", code)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		var m map[string]any
		json.Unmarshal(data, &m)
		return m
	}
	wizard("POST", "/api/reset")
	testutil.WaitFor(t, "reset ready", func() bool {
		r, _ := wizard("GET", "/api/state")["reset"].(map[string]any)
		return r != nil && r["phase"] == "ready"
	})
	r := wizard("GET", "/api/state")["reset"].(map[string]any)
	backup := r["backup"].(string)
	if !strings.HasPrefix(backup, p.Backup()+"/reset-") {
		t.Errorf("backup %s", backup)
	}
	for _, f := range []string{"data/rule/geosite.dat", "data/webinfo/atom_auth.json", "data/.atom/install.json", "etc/install.json"} {
		if _, err := os.Stat(filepath.Join(backup, f)); err != nil {
			t.Errorf("backup lacks %s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(backup, "data/.atom/backup")); err == nil {
		t.Error("the backup holds the backups")
	}
	// the data is empty but for the backups, and nothing runs
	var left []string
	filepath.Walk(p.Data(), func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && !strings.HasPrefix(path, p.Backup()) {
			left = append(left, path)
		}
		return nil
	})
	if len(left) != 0 {
		t.Errorf("left in the data: %v", left)
	}
	if _, err := os.Stat(p.Backup() + "/reconfigure-20250101-000000.000000000/keep"); err != nil {
		t.Errorf("an old backup went: %v", err)
	}
	for _, sv := range s.list() {
		if sv.State != "stopped" {
			t.Errorf("%s runs", sv.Name)
		}
	}
	// the wizard starts from the network of the installation before
	prev := r["previous"].(map[string]any)
	if prev["panel_port"].(float64) != 8080 || prev["reply_via"] != true || prev["router"] != "10.0.0.1" {
		t.Errorf("previous %v", prev)
	}
	if code, m := call("GET", "/"); code != 503 {
		t.Errorf("overview after the reset: %d %v", code, m) // no installation any more
	}
}

func unixTransport(path string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
}

func TestTeardownReportsWhatItCannotRemoveButNotWhatIsGone(t *testing.T) {
	p := containerPaths(t)
	s, _ := testSup(t, p, shSpec("atom-sing-box", `exec sleep 30`), shSpec("atom-mihomo", `exec sleep 30`), shSpec("atom-sing-box-ref1nd", `exec sleep 30`), shSpec("atom-dns", `exec sleep 30`))
	closeAll, err := serveContainerSockets(p, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll()
	gone := testutil.FakeCommands(t, map[string]string{"nft": `echo "Error: No such file or directory" >&2; exit 1`, "ip": `[ "$1 $2" = "rule show" ] && exit 0; echo "RTNETLINK answers: No such file or directory" >&2; exit 2`})
	if err := core.ContainerTeardown(p, platform.StderrLogger{}); err != nil {
		t.Errorf("what is gone already is not an error: %v", err)
	}
	os.WriteFile(filepath.Join(gone, "nft"), []byte("#!/bin/sh\necho 'Error: Operation not permitted' >&2\nexit 1\n"), 0o755)
	if err := core.ContainerTeardown(p, platform.StderrLogger{}); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Errorf("a table that stays must be reported: %v", err)
	}
}

func TestReplyRoutingIsOnlyRemovedWhenItIsTheInstallers(t *testing.T) {
	dir := testutil.FakeCommands(t, map[string]string{"ip": `[ "$1 $2" = "rule show" ] && cat "$D/rules"`})
	calls := func() string { b, _ := os.ReadFile(filepath.Join(dir, "calls")); return string(b) }
	os.WriteFile(filepath.Join(dir, "rules"), []byte("0:\tfrom all lookup local\n9234:\tfrom all fwmark 0x999 lookup 234\n"), 0o644)
	if err := core.RemoveReplyRouting(); err != nil || strings.Contains(calls(), "rule del") || strings.Contains(calls(), "route") {
		t.Errorf("another rule was touched: %v\n%s", err, calls())
	}
	os.WriteFile(filepath.Join(dir, "rules"), []byte("0:\tfrom all lookup local\n"+core.ReplyRule+"\n"), 0o644)
	if err := core.RemoveReplyRouting(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls(), "ip rule del fwmark "+platform.ReplyMark) || !strings.Contains(calls(), "ip route del default table "+platform.ReplyTable) || strings.Contains(calls(), "flush") {
		t.Errorf("%s", calls())
	}
}

func TestInterruptedResetIsFinishedAtTheNextStart(t *testing.T) {
	p := containerPaths(t)
	installedContainer(t, p)
	os.MkdirAll(p.Data()+"/rule", 0o755)
	os.WriteFile(p.Data()+"/rule/x", []byte("x"), 0o644)
	os.MkdirAll(p.Backup()+"/reset-1/data", 0o755)
	os.WriteFile(p.Backup()+"/reset-1/data/y", []byte("y"), 0o644)
	if err := core.ResumeReset(p, platform.StderrLogger{}); err != nil || !platform.FileExists(p.State()) {
		t.Fatalf("nothing is pending: %v", err)
	}
	os.WriteFile(core.ResetPending(p), []byte("now"), 0o600)
	if err := core.ResumeReset(p, platform.StderrLogger{}); err != nil {
		t.Fatal(err)
	}
	if platform.FileExists(p.State()) || platform.FileExists(p.Data()+"/rule/x") || platform.FileExists(p.Data()+"/.atom-data") || platform.FileExists(core.ResetPending(p)) {
		t.Error("the data was not emptied")
	}
	if !platform.FileExists(p.Backup() + "/reset-1/data/y") {
		t.Error("a backup was deleted")
	}
}

func TestResetBackupKeepsSymlinks(t *testing.T) {
	p := containerPaths(t)
	installedContainer(t, p)
	os.MkdirAll(p.Data()+"/rule", 0o755)
	os.WriteFile(p.Data()+"/rule/real", []byte("x"), 0o644)
	os.Symlink("real", p.Data()+"/rule/link")
	backup, err := core.BackupForReset(p, platform.StderrLogger{})
	if err != nil {
		t.Fatal(err)
	}
	if dest, err := os.Readlink(backup + "/data/rule/link"); err != nil || dest != "real" {
		t.Errorf("the link was not kept: %q %v", dest, err)
	}
}

func TestEnsurePanelPortKeepsTheBindAddress(t *testing.T) {
	p := containerPaths(t)
	os.MkdirAll(p.Data(), 0o755)
	path := p.Data() + "/config_custom.yaml"
	os.WriteFile(path, []byte("api:\n  http: \"127.0.0.1:80\"\n"), 0o644)
	if changed, err := ensurePanelPort(p, &platform.InstallState{PanelPort: 80}, true); err != nil || changed {
		t.Errorf("%v %v", changed, err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "127.0.0.1:80") {
		t.Errorf("%s", data)
	}
	os.WriteFile(path, []byte("no api here\n"), 0o644)
	if _, err := ensurePanelPort(p, &platform.InstallState{PanelPort: 80}, true); err == nil {
		t.Error("the handover of the panel needs an api.http line")
	}
	if changed, err := ensurePanelPort(p, &platform.InstallState{PanelPort: 80}, false); err != nil || changed {
		t.Errorf("an ordinary start leaves a layout it does not know alone: %v %v", changed, err)
	}
}

func TestTheWizardSlotIsHeldUntilWhatFollowsItIsDone(t *testing.T) {
	p := containerPaths(t)
	installedContainer(t, p)
	s, _ := testSup(t, p, shSpec("atom-dns", `exec sleep 30`))
	host := newWizardHost(p, s)
	release := make(chan struct{})
	ran := make(chan struct{})
	w, err := host.Start(wizardFirst, "", func(*containerWizard) error { close(ran); <-release; return nil })
	if err != nil {
		t.Fatal(err)
	}
	w.server.Stop(false)
	<-ran
	if _, err := host.reconfigure(); err == nil || !strings.Contains(err.Error(), "已在运行") {
		t.Errorf("another wizard opened during the handover: %v", err)
	}
	if activeWizard(platform.ListenInfo{Port: w.port, Code: w.code}) {
		setWizardHost(nil)
	}
	close(release)
	<-w.done
	if r, err := host.reconfigure(); err != nil {
		t.Errorf("after it: %v", err)
	} else {
		host.cur.server.Stop(false)
		_ = r
	}
}

func TestWizardAnswersCarryTheirMarkAndOverviewForgetsAStartedReset(t *testing.T) {
	p := containerPaths(t)
	_, do := containerServer(t, p, true)
	req, _ := http.NewRequest("GET", "/api/state", nil)
	req.RemoteAddr, req.Host = "10.0.0.9:1", "10.0.0.201"
	rec := &recorder{header: http.Header{}}
	s, _ := containerServer(t, p, true)
	s.Handler().ServeHTTP(rec, req)
	if rec.header.Get("X-Atom-Wizard") != "1" {
		t.Errorf("headers %v", rec.header)
	}
	_ = do
	// the overview of a panel that comes after a reset
	installedContainer(t, p)
	c := containerMaintenance(p)
	c.SetJob(&platform.MaintenanceJob{ID: "j", Kind: "reset", Phase: "reset", Done: true})
	rec = &recorder{header: http.Header{}}
	c.Overview(rec)
	var m map[string]any
	json.Unmarshal(rec.body.Bytes(), &m)
	if _, ok := m["job"]; ok {
		t.Errorf("a reset that began is shown: %v", m)
	}
	c.SetJob(&platform.MaintenanceJob{ID: "j", Kind: "reset", Phase: "failed", Done: true, Error: "x"})
	rec = &recorder{header: http.Header{}}
	c.Overview(rec)
	json.Unmarshal(rec.body.Bytes(), &m)
	if _, ok := m["job"]; !ok {
		t.Errorf("a failed reset must stay visible: %v", m)
	}
}

func TestRedirectsAreGivenBackAfterAFailedReconfigure(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "accept_redirects")
	os.WriteFile(f, []byte("0\n"), 0o644)
	ins := &core.Installer{RedirectsBefore: map[string]string{f: "1"}}
	ins.UndoRedirects(platform.StderrLogger{})
	if b, _ := os.ReadFile(f); strings.TrimSpace(string(b)) != "1" || ins.RedirectsBefore != nil {
		t.Errorf("%q %v", b, ins.RedirectsBefore)
	}
}

func TestResetRefusesAnAtomDirectoryThatIsALink(t *testing.T) {
	p := containerPaths(t)
	installedContainer(t, p)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o644)
	os.Rename(p.Data()+"/.atom", outside+"/atom-real")
	os.Symlink(outside+"/atom-real", p.Data()+"/.atom")
	if _, err := core.BackupForReset(p, platform.StderrLogger{}); err == nil {
		t.Error("the backup of a linked .atom must be refused")
	}
	if err := core.PurgeData(p, platform.StderrLogger{}); err == nil {
		t.Error("the purge of a linked .atom must be refused")
	}
	if !platform.FileExists(outside + "/atom-real/install.json") {
		t.Error("something outside the data directory was deleted")
	}
}

func TestResetRefusesADataDirectoryThatIsALink(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	os.MkdirAll(real+"/.atom", 0o755)
	os.WriteFile(real+"/.atom/install.json", []byte("{}"), 0o644)
	os.Symlink(real, filepath.Join(root, "data"))
	p := platform.Paths{Root: root, Container: true, RunDir: t.TempDir()}
	if err := core.PurgeData(p, platform.StderrLogger{}); err == nil {
		t.Error("the purge followed a linked data directory")
	}
	if !platform.FileExists(real + "/.atom/install.json") {
		t.Error("what the link points to was deleted")
	}
}

func TestResetBackupSyncDoesNotFollowLinks(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(dir+"/f", []byte("x"), 0o644)
	os.Symlink("/no/such/place", dir+"/dangling")
	if err := platform.SyncBackup(dir); err != nil {
		t.Errorf("a dangling link stopped the backup: %v", err)
	}
}

func TestReplyRoutingRemovalIsRetryable(t *testing.T) {
	// the route goes first: if it cannot be deleted the rule stays, and the next try finds the rule again
	dir := testutil.FakeCommands(t, map[string]string{"ip": `case "$1 $2" in
"rule show") cat "$D/rules";;
"route del") echo "RTNETLINK answers: Operation not permitted" >&2; exit 2;;
esac`})
	os.WriteFile(filepath.Join(dir, "rules"), []byte(core.ReplyRule+"\n"), 0o644)
	if err := core.RemoveReplyRouting(); err == nil {
		t.Fatal("a route that cannot be deleted is an error")
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if !strings.Contains(string(calls), "route del") || strings.Contains(string(calls), "rule del") {
		t.Errorf("the rule must stay while the route could not be deleted:\n%s", calls)
	}
	// `ip rule show` that fails is an error, not "nothing to do"
	os.WriteFile(filepath.Join(dir, "ip"), []byte("#!/bin/sh\necho broken >&2\nexit 1\n"), 0o755)
	if err := core.RemoveReplyRouting(); err == nil {
		t.Error("ip rule show failed and nothing was said")
	}
}

func TestFirstWizardHoldsTheOperationLock(t *testing.T) {
	p := containerPaths(t)
	s, _ := testSup(t, p, shSpec("atom-dns", `exec sleep 30`))
	host := newWizardHost(p, s)
	w, err := host.Start(wizardFirst, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := platform.OperationLock(p); !errors.Is(err, platform.ErrMaintenanceBusy) {
		t.Errorf("a restart through the temporary panel could run: %v", err)
	}
	w.server.Stop(false)
	<-w.done
	if l, err := platform.OperationLock(p); err != nil {
		t.Errorf("the lock was kept: %v", err)
	} else {
		l.Close()
	}
}

func TestResumeResetDoesNotRunAfterAMarkerLookupError(t *testing.T) {
	p := containerPaths(t)
	os.MkdirAll(p.Data(), 0o755)
	os.WriteFile(p.Data()+"/.atom", []byte("a file where the directory should be"), 0o644)
	if err := core.ResumeReset(p, platform.StderrLogger{}); err == nil {
		t.Error("an unreadable marker location is not 'no reset pending'")
	}
}

func TestAServiceThatIsStillStartingIsNotStopped(t *testing.T) {
	// the reset waits for a start whose hook is still running: it has no process, so its state alone says "stopped"
	p := containerPaths(t)
	release := make(chan struct{})
	spec := shSpec("atom-dns", `exec sleep 30`)
	spec.Pre = func() error { <-release; return nil }
	s, _ := testSup(t, p, spec)
	closeAll, err := serveContainerSockets(p, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll()
	go s.Start(bg, "atom-dns")
	testutil.WaitFor(t, "a start under way", func() bool { return s.list()[0].Draining })
	if left := core.ContainerRunning(bg, p); len(left) != 1 || !strings.Contains(left[0], "atom-dns") {
		t.Errorf("a start under way counts as running: %v", left)
	}
	close(release)
	testutil.WaitFor(t, "running", func() bool { return s.list()[0].State == "running" && !s.list()[0].Draining })
	s.Stop(bg, "atom-dns")
	testutil.WaitFor(t, "stopped", func() bool { return len(core.ContainerRunning(bg, p)) == 0 })
}

func TestOfflineUpgradeValidationChecks(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	oldPub := release.UpdatePublicKey()
	oldOS := maintenance.OSReleasePath
	oldArch := maintenance.HostArch
	oldV3 := maintenance.HostAMD64V3
	t.Cleanup(func() {
		release.SetUpdatePublicKey(oldPub)
		maintenance.OSReleasePath = oldOS
		maintenance.HostArch = oldArch
		maintenance.HostAMD64V3 = oldV3
	})
	release.SetUpdatePublicKey(base64.RawStdEncoding.EncodeToString(pub))
	osFile := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(osFile, []byte("ID=debian\nVERSION_ID=\"12\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	maintenance.OSReleasePath = osFile
	maintenance.HostArch = func() string { return "amd64" }
	maintenance.HostAMD64V3 = func() bool { return false }

	buildPkgArchive := func(version, arch, variant, libc string, tamper bool) []byte {
		pkgDir := t.TempDir()
		manifest := fmt.Sprintf(`{"version":%q,"arch":%q,"libc":%q}`, version, arch, libc)
		if variant != "" {
			manifest = fmt.Sprintf(`{"version":%q,"arch":%q,"variant":%q,"libc":%q}`, version, arch, variant, libc)
		}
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
		if err := release.SignPackageDirWithVariant(pkgDir, version, arch, variant, libc, priv); err != nil {
			t.Fatal(err)
		}
		if tamper {
			_ = os.WriteFile(filepath.Join(pkgDir, "bin", "atomdns"), []byte("tampered"), 0o755)
		}
		return testutil.MakeTarGzFromDir(t, pkgDir, "atom-"+version)
	}

	runUpload := func(t *testing.T, body []byte) (int, platform.MaintenanceJob) {
		t.Helper()
		p := platform.Paths{Root: filepath.Join(t.TempDir(), "atom")}
		if err := os.MkdirAll(p.Data(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := platform.WriteJSON(p.State(), platform.InstallState{Version: "0.4.3", Complete: true, Topology: "bypass", PanelPort: 80}); err != nil {
			t.Fatal(err)
		}
		if err := platform.SaveChanges(p, &platform.Changes{}); err != nil {
			t.Fatal(err)
		}
		m := maintenance.New(p)
		req := httptest.NewRequest("POST", "/upgrade/upload", bytes.NewReader(body))
		req.Header.Set("X-Atom-Filename", "atom-test.tar.gz")
		w := httptest.NewRecorder()
		m.Handler(w, req)
		if w.Code != 202 {
			return w.Code, platform.MaintenanceJob{}
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			j := m.Snapshot()
			if j.Done {
				return w.Code, j
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("offline upgrade job did not finish in time")
		return 0, platform.MaintenanceJob{}
	}

	// Empty body rejected synchronously.
	if code, _ := runUpload(t, nil); code != 400 {
		t.Fatalf("empty upload: got %d, want 400", code)
	}

	// Same version rejected.
	if code, job := runUpload(t, buildPkgArchive("0.4.3", "amd64", "", "glibc", false)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "不高于当前版本") {
		t.Fatalf("same version: code=%d job=%+v", code, job)
	}

	// Older version (downgrade) rejected.
	if code, job := runUpload(t, buildPkgArchive("0.4.2", "amd64", "", "glibc", false)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "不高于当前版本") {
		t.Fatalf("downgrade: code=%d job=%+v", code, job)
	}

	// Wrong arch rejected.
	if code, job := runUpload(t, buildPkgArchive("0.4.4", "arm64", "", "glibc", false)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "平台不匹配") {
		t.Fatalf("wrong arch: code=%d job=%+v", code, job)
	}

	// Wrong libc rejected.
	if code, job := runUpload(t, buildPkgArchive("0.4.4", "amd64", "", "musl", false)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "平台不匹配") {
		t.Fatalf("wrong libc: code=%d job=%+v", code, job)
	}

	// v3 package rejected on non-v3 CPU.
	if code, job := runUpload(t, buildPkgArchive("0.4.4", "amd64", "v3", "glibc", false)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "不支持 x86-64-v3") {
		t.Fatalf("v3 on non-v3 cpu: code=%d job=%+v", code, job)
	}

	// Tampered package rejected before running atomdns check.
	if code, job := runUpload(t, buildPkgArchive("0.4.4", "amd64", "", "glibc", true)); code != 202 || job.Phase != "failed" || !strings.Contains(job.Error, "校验失败") {
		t.Fatalf("tampered package: code=%d job=%+v", code, job)
	}

	// Valid newer signed package passes verification and proceeds to candidate atomdns check.
	if code, job := runUpload(t, buildPkgArchive("0.4.4", "amd64", "", "glibc", false)); code != 202 || job.Version != "0.4.4" || job.Phase != "failed" || !strings.Contains(job.Error, "候选版本无法读取现有配置") {
		t.Fatalf("valid signed package should reach atomdns check: code=%d job=%+v", code, job)
	}

	// On a v3-capable CPU, same-version v1 -> v3 upgrade is allowed and sets job.Variant = "v3".
	maintenance.HostAMD64V3 = func() bool { return true }
	if code, job := runUpload(t, buildPkgArchive("0.4.3", "amd64", "v3", "glibc", false)); code != 202 || job.Version != "0.4.3" || job.Variant != "v3" || job.Phase != "failed" || !strings.Contains(job.Error, "候选版本无法读取现有配置") {
		t.Fatalf("same-version v1->v3 should reach atomdns check: code=%d job=%+v", code, job)
	}

	// Container deployment refuses offline upload.
	cm := containerMaintenance(platform.Paths{Root: t.TempDir(), Container: true})
	cw := httptest.NewRecorder()
	cm.Handler(cw, httptest.NewRequest("POST", "/upgrade/upload", bytes.NewReader([]byte("x"))))
	if cw.Code != 400 {
		t.Fatalf("container upload: got %d, want 400", cw.Code)
	}
}
