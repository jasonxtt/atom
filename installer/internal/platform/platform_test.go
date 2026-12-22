package platform_test

import (
	"archive/tar"
	"atom-installer/internal/platform"
	"atom-installer/internal/testutil"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const ssSample = `udp   UNCONN 0      0                            127.0.0.54:53        0.0.0.0:*    users:(("systemd-resolve",pid=278,fd=19))
udp   UNCONN 0      0                         127.0.0.53%lo:53        0.0.0.0:*    users:(("systemd-resolve",pid=278,fd=17))
tcp   LISTEN 0      4096                         127.0.0.54:53        0.0.0.0:*    users:(("systemd-resolve",pid=278,fd=20))
tcp   LISTEN 0      128                             0.0.0.0:22        0.0.0.0:*    users:(("sshd",pid=495,fd=6))
tcp   LISTEN 0      1024                                  *:53               *:*    users:(("atomdns",pid=900,fd=11))
udp   UNCONN 0      0      [fe80::be24:11ff:fe4d:d4cb]%eth0:546          [::]:*
tcp   LISTEN 0      128                                [::]:22           [::]:*    users:(("sshd",pid=495,fd=7))
`

func TestCheckFakeIPRange(t *testing.T) {
	for _, ok := range []string{"28.0.0.0/8", "198.18.0.0/15", "10.9.0.0/24"} {
		if err := platform.CheckFakeIPRange(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "28.0.0.1/8", "28.0.0.0/7", "28.0.0.0/25", "127.0.0.0/8", "fd00::/8", "abc"} {
		if platform.CheckFakeIPRange(bad) == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestParseSSAndOccupants(t *testing.T) {
	ls := platform.ParseSS(ssSample)
	if len(ls) != 7 {
		t.Fatalf("%d listeners: %+v", len(ls), ls)
	}
	if ls[1].Addr != "127.0.0.53%lo" || ls[1].Port != 53 || ls[1].Proc != "systemd-resolve" || ls[1].PID != 278 || ls[1].Proto != "udp" {
		t.Errorf("%+v", ls[1])
	}
	if ls[4].Addr != "*" || ls[4].Port != 53 {
		t.Errorf("wildcard: %+v", ls[4])
	}
	if ls[6].Addr != "::" || ls[6].Port != 22 {
		t.Errorf("v6: %+v", ls[6])
	}
	if ls[5].PID != 0 || ls[5].Port != 546 {
		t.Errorf("no process: %+v", ls[5])
	}
	unit := func(pid int) string {
		switch pid {
		case 278:
			return "systemd-resolved.service"
		case 900:
			return platform.DNSUnitName
		}
		return "ssh.service"
	}
	occ := platform.OccupantsOf(ls, 53, unit, false)
	if len(occ) != 1 || occ[0].Kind != "resolved" || occ[0].PID != 278 || len(occ[0].Addrs) != 3 {
		t.Errorf("port 53 (atom's own listener does not count): %+v", occ)
	}
	occ = platform.OccupantsOf(ls, 22, unit, false)
	if len(occ) != 1 || occ[0].Kind != "unit" || occ[0].Unit != "ssh.service" {
		t.Errorf("port 22: %+v", occ)
	}
	if occ := platform.OccupantsOf(ls, 80, unit, false); len(occ) != 0 {
		t.Errorf("port 80: %+v", occ)
	}
	if occ := platform.OccupantsOf(ls, 546, unit, false); len(occ) != 1 || occ[0].Kind != "" {
		t.Errorf("a socket without a process cannot be handled: %+v", occ)
	}
}

func TestOSAndRoutes(t *testing.T) {
	deb13 := platform.ParseOSRelease("PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nID=debian\nVERSION_ID=\"13\"\n")
	if p := platform.CheckOS(deb13); p != "" {
		t.Error(p)
	}
	for _, bad := range []string{"ID=debian\nVERSION_ID=\"11\"", "ID=ubuntu\nVERSION_ID=\"20.04\"", "ID=fedora\nVERSION_ID=\"40\""} {
		if platform.CheckOS(platform.ParseOSRelease(bad)) == "" {
			t.Errorf("%q must be refused", bad)
		}
	}
	if platform.CheckOS(platform.ParseOSRelease("ID=ubuntu\nVERSION_ID=\"22.04\"")) != "" {
		t.Error("Ubuntu 22.04 is supported")
	}
	routes := "Iface\tDestination\tGateway\tFlags\nens18\t00000000\t0100000A\t0003\nens18\t0000000A\t00000000\t0001\ndocker0\t000011AC\t00000000\t0001\n"
	def := platform.ParseDefaultRoutes(routes)
	if !def["ens18"] || def["docker0"] || len(def) != 1 {
		t.Errorf("%v", def)
	}
	for name, virt := range map[string]bool{"ens18": false, "eth0": false, "docker0": true, "veth1234": true, "br-ab12": true, "tailscale0": true, "wg0": true} {
		if platform.IsVirtualName(name) != virt {
			t.Errorf("%s: virtual=%v", name, !virt)
		}
	}
}

func TestInstallWebUI(t *testing.T) {
	data := t.TempDir()
	if err := platform.InstallWebUI(testutil.MakeTarGz(t, map[string]string{"index.html": "v1", "assets/app.js": "js1"}), data); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(data, "ui/main/index.html")); string(b) != "v1" {
		t.Errorf("%q", b)
	}
	if err := platform.InstallWebUI(testutil.MakeTarGz(t, map[string]string{"index.html": "v2"}), data); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(data, "ui/main/index.html")); string(b) != "v2" {
		t.Errorf("%q", b)
	}
	if _, err := os.Stat(filepath.Join(data, "ui/main/assets")); err == nil {
		t.Error("the old files must be gone")
	}
	if err := platform.InstallWebUI(testutil.MakeTarGz(t, map[string]string{"other.txt": "x"}), data); err == nil {
		t.Error("a package without index.html must be refused")
	}
	if b, _ := os.ReadFile(filepath.Join(data, "ui/main/index.html")); string(b) != "v2" {
		t.Error("a refused package leaves the installed UI alone")
	}
	if err := platform.ExtractPackageArchive(testutil.MakeTarGz(t, map[string]string{"../evil": "x"}), t.TempDir()); err == nil {
		t.Error("a path that leaves the directory must be refused")
	}
}

func TestCopyTreeKeepsLinksAndSkips(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "copy")
	for name, body := range map[string]string{"a/b.txt": "x", "kept/c.txt": "y"} {
		if err := platform.WriteFileAtomic(filepath.Join(src, name), []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("b.txt", filepath.Join(src, "a/link")); err != nil {
		t.Fatal(err)
	}
	if err := platform.CopyTree(src, dst); err != nil {
		t.Fatal(err)
	}
	if to, err := os.Readlink(filepath.Join(dst, "a/link")); err != nil || to != "b.txt" {
		t.Errorf("link: %q %v", to, err)
	}
	if info, err := os.Stat(filepath.Join(dst, "a/b.txt")); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("file: %v %v", info, err)
	}
	part := filepath.Join(t.TempDir(), "part")
	if err := platform.CopyTreeExcept(src, part, filepath.Join(src, "kept")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(part, "kept")); !os.IsNotExist(err) {
		t.Errorf("the skipped path was copied: %v", err)
	}
}

func TestStateAndChangesRoundTrip(t *testing.T) {
	p := platform.Paths{Root: t.TempDir()}
	if _, err := platform.LoadState(p); err == nil {
		t.Error("no state yet")
	}
	st := &platform.InstallState{Version: "0.1.0", Complete: true, Topology: "gateway", LAN: []string{"a"}, WAN: "b", PanelPort: 80}
	if err := platform.WriteJSON(p.State(), st); err != nil {
		t.Fatal(err)
	}
	got, err := platform.LoadState(p)
	if err != nil || got.Version != "0.1.0" || !got.Complete || got.WAN != "b" {
		t.Errorf("%+v %v", got, err)
	}
	ch := &platform.Changes{IPForwardBefore: "0"}
	if err := platform.SaveChanges(p, ch); err != nil {
		t.Fatal(err)
	}
	if ch, err := platform.LoadChanges(p); err != nil || ch.IPForwardBefore != "0" {
		t.Error("changes not kept")
	}
}

func TestCheckArch(t *testing.T) {
	for _, a := range []string{"amd64", "arm64"} {
		if p := platform.CheckArch(a); p != "" {
			t.Errorf("%s refused: %s", a, p)
		}
	}
	for _, a := range []string{"arm", "386", "riscv64"} {
		if platform.CheckArch(a) == "" {
			t.Errorf("%s accepted", a)
		}
	}
}

func TestOpenRCServiceOfPID(t *testing.T) {
	testutil.NoHostCommands(t)
	root := t.TempDir()
	daemons, proc := filepath.Join(root, "daemons"), filepath.Join(root, "proc")
	pidfile := func(name string, pid int) {
		os.MkdirAll(filepath.Join(daemons, name), 0o755)
		pf := filepath.Join(root, name+".pid")
		os.WriteFile(pf, []byte(fmt.Sprintf("%d\n", pid)), 0o644)
		os.WriteFile(filepath.Join(daemons, name, "001"), []byte("exec=/x\nargv_0=/x\npidfile="+pf+"\n"), 0o644)
	}
	stat := func(pid, ppid int, comm string) {
		os.MkdirAll(filepath.Join(proc, fmt.Sprint(pid)), 0o755)
		os.WriteFile(filepath.Join(proc, fmt.Sprint(pid), "stat"), []byte(fmt.Sprintf("%d (%s) S %d 1 1 0\n", pid, comm, ppid)), 0o644)
	}
	pidfile("atomdns", 500)    // the pidfile holds the process itself
	pidfile("supervised", 600) // the pidfile holds a supervisor, the listener is its child
	stat(500, 1, "atomdns")
	stat(600, 1, "supervise-daemon")
	stat(601, 600, "a (b) c") // comm with spaces and parentheses
	stat(602, 601, "worker")
	stat(700, 1, "stray")
	for pid, want := range map[int]string{500: "atomdns", 602: "supervised", 601: "supervised", 700: "", 999: ""} {
		if got := platform.OpenRCServiceOf(daemons, proc, pid); got != want {
			t.Errorf("pid %d: %q, want %q", pid, got, want)
		}
	}
	// the Kind of such an occupant is openrc; our own services do not count
	ls := []platform.Listener{{Proto: "udp", Addr: "0.0.0.0:53", Port: 53, PID: 500, Proc: "atomdns"}, {Proto: "udp", Addr: "*:53", Port: 53, PID: 602, Proc: "x"}}
	occ := platform.OccupantsOf(ls, 53, func(pid int) string { return platform.OpenRCServiceOf(daemons, proc, pid) }, true)
	if len(occ) != 2 || occ[0].Kind != "openrc" || occ[0].Unit != "atomdns" {
		t.Errorf("%+v", occ)
	}
	occ = platform.OccupantsOf(ls, 53, func(pid int) string { return "atom-dns" }, true)
	if len(occ) != 0 {
		t.Errorf("our own service is not an occupant: %+v", occ)
	}
}

func TestResolvConfAndRunlevels(t *testing.T) {
	for text, want := range map[string]bool{
		"nameserver 127.0.0.1\n":                       true,
		"# c\nnameserver ::1\nnameserver 127.0.0.53\n": true,
		"nameserver 127.0.0.1\nnameserver 10.0.0.3\n":  false,
		"nameserver 10.0.0.3\n":                        false,
		"search lan\n":                                 false,
		"":                                             false,
	} {
		if platform.LoopbackOnly(text) != want {
			t.Errorf("%q: loopbackOnly = %v", text, !want)
		}
	}
	rl := t.TempDir()
	for _, d := range []string{"default/atomdns", "boot/atomdns", "default/crond", "sysinit/dev"} {
		os.MkdirAll(filepath.Dir(filepath.Join(rl, d)), 0o755)
		os.Symlink("/etc/init.d/x", filepath.Join(rl, d))
	}
	if got := platform.RunlevelsOf(rl, "atomdns"); strings.Join(got, ",") != "boot,default" {
		t.Errorf("%v", got)
	}
	if got := platform.RunlevelsOf(rl, "nothing"); len(got) != 0 {
		t.Errorf("%v", got)
	}
}

func TestFreeOpenRCServiceAndResolvConfRestore(t *testing.T) {
	root, conf := t.TempDir(), filepath.Join(t.TempDir(), "resolv.conf")
	platform.ResolvConfPath = conf
	defer func() { platform.ResolvConfPath = "/etc/resolv.conf" }()
	p := platform.Paths{Root: root, OpenRC: true}
	if err := platform.FreeOpenRCService(p, "atom-dns", &testutil.RecLogger{}); err == nil {
		t.Error("our own service must not be freed")
	}
	if err := platform.FreeOpenRCService(p, "a/b", &testutil.RecLogger{}); err == nil {
		t.Error("a path is not a service name")
	}
	// the saved resolv.conf comes back, and the backup goes
	if err := platform.WriteFileAtomic(p.Etc("resolv.conf.orig"), []byte("nameserver 127.0.0.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(conf, []byte("nameserver 10.0.0.1\n"), 0o644)
	ch := &platform.Changes{ResolvConfSaved: true}
	if err := platform.RestoreResolvConf(p, ch, &testutil.RecLogger{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(conf); string(got) != "nameserver 127.0.0.1\n" || ch.ResolvConfSaved {
		t.Errorf("resolv.conf %q, saved=%v", got, ch.ResolvConfSaved)
	}
	if _, err := os.Stat(p.Etc("resolv.conf.orig")); err == nil {
		t.Error("the backup is removed once restored")
	}
	if err := platform.RestoreResolvConf(p, ch, &testutil.RecLogger{}); err != nil {
		t.Errorf("nothing saved, nothing to do: %v", err)
	}
}

func TestMissingDeps(t *testing.T) {
	has := func(names ...string) func(string) bool {
		return func(n string) bool {
			for _, x := range names {
				if x == n {
					return true
				}
			}
			return false
		}
	}
	if got := platform.MissingDeps(true, false, has("ip"), has()); strings.Join(got, ",") != "nftables,iproute2" {
		t.Errorf("Alpine: the busybox ip does not count: %v", got)
	}
	if got := platform.MissingDeps(true, true, has("nft"), has("iproute2")); len(got) != 0 {
		t.Errorf("Alpine with everything: %v", got)
	}
	if got := platform.MissingDeps(false, true, has(), has()); strings.Join(got, ",") != "nftables,iproute2,procps" {
		t.Errorf("Debian: %v", got)
	}
	if got := platform.MissingDeps(false, false, has("nft", "ip"), has()); len(got) != 0 {
		t.Errorf("Debian: %v", got)
	}
}

func TestOldChangesFileStillReads(t *testing.T) {
	p := platform.Paths{Root: t.TempDir()}
	os.MkdirAll(p.Etc(""), 0o755)
	os.WriteFile(p.Changes(), []byte(`{"apt_installed": ["nftables"], "pkg_installed": ["iproute2"]}`), 0o644)
	ch, err := platform.LoadChanges(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ch.PkgInstalled, ",") != "nftables,iproute2" || len(ch.AptInstalled) != 0 {
		t.Errorf("%+v", ch)
	}
	platform.SaveChanges(p, ch)
	data, _ := os.ReadFile(p.Changes())
	if strings.Contains(string(data), "apt_installed") {
		t.Errorf("the old field is not written again: %s", data)
	}
}

func TestAlpineAndContainer(t *testing.T) {
	for _, v := range []string{"3.19.0", "3.23.5", "4.0"} {
		if p := platform.CheckOS(platform.ParseOSRelease("ID=alpine\nVERSION_ID=" + v)); p != "" {
			t.Errorf("Alpine %s: %s", v, p)
		}
	}
	for _, v := range []string{"3.18.9", "3.9", "2.7"} {
		if platform.CheckOS(platform.ParseOSRelease("ID=alpine\nVERSION_ID="+v)) == "" {
			t.Errorf("Alpine %s must be refused", v)
		}
	}
	dir := t.TempDir()
	dockerMarker := filepath.Join(dir, ".dockerenv")
	podmanMarker := filepath.Join(dir, ".containerenv")
	markers := []string{dockerMarker, podmanMarker}
	if k := platform.ContainerKind(markers, []byte("PATH=/bin\x00HOME=/root\x00")); k != "" {
		t.Errorf("not a container: %q", k)
	}
	for _, env := range []string{"PATH=/bin\x00container=lxc\x00", "PATH=/bin\x00container=lxc-libvirt\x00"} {
		if k := platform.ContainerKind(markers, []byte(env)); k != "lxc" {
			t.Errorf("%q → %q, want lxc", env, k)
		}
	}
	if k := platform.ContainerKind(markers, []byte("PATH=/bin\x00container=docker\x00")); k != "docker" {
		t.Errorf("container=docker → %q", k)
	}
	os.WriteFile(podmanMarker, nil, 0o644)
	if k := platform.ContainerKind(markers, nil); k != "podman" {
		t.Errorf("podman marker → %q", k)
	}
	os.WriteFile(dockerMarker, nil, 0o644)
	if k := platform.ContainerKind(markers, nil); k != "docker" {
		t.Errorf("docker marker → %q", k)
	}
}

func TestOpenRCLogRotationConfig(t *testing.T) {
	root := t.TempDir()
	p := platform.Paths{Root: root, UnitDir: filepath.Join(root, "init.d"), OpenRC: true}
	if err := platform.WriteFileAtomic(p.Bin("logrotate"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", p.Bin("")+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := platform.ConfigureOpenRCLogs(p, &testutil.RecLogger{}); err != nil {
		t.Fatal(err)
	}
	policy, err := os.ReadFile(p.LogrotateConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, directive := range []string{platform.LogrotateMarker, platform.OpenRCLogDir + "/*.log", "size 5M", "rotate 3", "copytruncate"} {
		if !strings.Contains(string(policy), directive) {
			t.Errorf("missing %q in %s", directive, policy)
		}
	}
	if err := platform.RemoveOpenRCLogRotation(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.LogrotateConfig()); !os.IsNotExist(err) {
		t.Fatalf("Atom's rotation policy should be removed: %v", err)
	}
}

func TestDefaultGatewayByMetric(t *testing.T) {
	text := "default via 10.0.0.9 dev eth1 metric 300\ndefault via 10.0.0.1 dev eth0 metric 202\ndefault via 10.0.0.2 dev eth2 metric 1000\n"
	if gw, err := platform.DefaultGateway(text); err != nil || gw != "10.0.0.1" {
		t.Errorf("%q %v: the lowest metric wins, not the first or the smallest string", gw, err)
	}
	if gw, _ := platform.DefaultGateway("default via 10.0.0.9 dev eth1\ndefault via 10.0.0.1 dev eth0 metric 5\n"); gw != "10.0.0.9" {
		t.Errorf("no metric is 0: %q", gw)
	}
	if gw, _ := platform.DefaultGateway("default via 10.0.0.7 dev a\ndefault via 10.0.0.3 dev b\n"); gw != "10.0.0.7" {
		t.Errorf("equal metrics: the first, not the smaller string: %q", gw)
	}
	if _, err := platform.DefaultGateway("10.0.0.0/24 dev eth0 scope link\ndefault dev ppp0\n"); err == nil {
		t.Error("no gateway")
	}
}

func TestProbeDNSFailsWithoutAnAnswer(t *testing.T) {
	// a UDP port nobody listens on, and a socket that never answers
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	addr := conn.LocalAddr().String()
	defer conn.Close()
	start := time.Now()
	if err := platform.ProbeDNS(addr); err == nil {
		t.Error("a server that does not answer must fail the probe")
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("the probe took %v", time.Since(start))
	}
}

func TestOpenRCServicesThatAreNeededGetNoButton(t *testing.T) {
	ls := []platform.Listener{{Proto: "udp", Addr: "*:53", Port: 53, PID: 10, Proc: "dnsmasq"}, {Proto: "udp", Addr: "*:53", Port: 53, PID: 11, Proc: "plain"}}
	old := platform.OpenRCNeeders
	defer func() { platform.OpenRCNeeders = old }()
	platform.OpenRCNeeders = func(svc string) []string {
		if svc == "dnsmasq" {
			return []string{"nfs"}
		}
		return nil
	}
	occ := platform.OccupantsOf(ls, 53, func(pid int) string { return map[int]string{10: "dnsmasq", 11: "plain"}[pid] }, true)
	if len(occ) != 2 || occ[0].Kind != "" || occ[1].Kind != "openrc" {
		t.Errorf("%+v", occ)
	}
	dry := " * stop: nfs dnsmasq\n"
	if got := platform.ParseDryRunStop(dry, "dnsmasq"); strings.Join(got, ",") != "nfs" {
		t.Errorf("%v", got)
	}
	if got := platform.ParseDryRunStop(" * stop: plain\n", "plain"); len(got) != 0 {
		t.Errorf("%v", got)
	}
	tree := "depinfo_5_service='dnsmasq'\ndepinfo_5_needsme_0='nfs'\ndepinfo_5_needsme_1='atom-dns'\ndepinfo_5_usesme_0='x'\ndepinfo_6_service='net'\ndepinfo_6_needsme_0='dnsmasq'\n"
	if got := platform.DeptreeNeedsMe(tree, "dnsmasq"); strings.Join(got, ",") != "nfs" {
		t.Errorf("%v: needsme of this service only, not usesme, not our own", got)
	}
	if got := platform.DeptreeNeedsMe(tree, "nothing"); got != nil {
		t.Errorf("%v", got)
	}
}

func TestResolvConfLinkIsPutBack(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "resolv.conf")
	platform.ResolvConfPath = conf
	defer func() { platform.ResolvConfPath = "/etc/resolv.conf" }()
	p := platform.Paths{Root: t.TempDir(), OpenRC: true}
	os.Symlink("/run/resolvconf/resolv.conf", conf)
	// the installer replaced the link with a file
	os.Remove(conf)
	os.WriteFile(conf, []byte("nameserver 10.0.0.1\n"), 0o644)
	platform.WriteFileAtomic(p.Etc("resolv.conf.orig"), []byte("nameserver 127.0.0.1\n"), 0o644)
	ch := &platform.Changes{ResolvConfSaved: true, ResolvConfSavedLink: "/run/resolvconf/resolv.conf"}
	if err := platform.RestoreResolvConf(p, ch, &testutil.RecLogger{}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(conf); err != nil || got != "/run/resolvconf/resolv.conf" {
		t.Errorf("link %q %v", got, err)
	}
	if ch.ResolvConfSaved || ch.ResolvConfSavedLink != "" {
		t.Errorf("%+v", ch)
	}
	if _, err := os.Stat(p.Etc("resolv.conf.orig")); err == nil {
		t.Error("the copy goes")
	}
	platform.SaveChanges(p, &platform.Changes{ResolvConfSaved: true, ResolvConfSavedLink: "x"})
	if ch, err := platform.LoadChanges(p); err != nil || ch.ResolvConfSavedLink != "x" {
		t.Error("recorded in changes.json")
	}
}

func TestProbeDNSNeedsARealAnswer(t *testing.T) {
	serve := func(reply func(q []byte) []byte) string {
		conn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Skip(err)
		}
		t.Cleanup(func() { conn.Close() })
		go func() {
			buf := make([]byte, 1500)
			for {
				n, from, err := conn.ReadFrom(buf)
				if err != nil {
					return
				}
				if r := reply(append([]byte{}, buf[:n]...)); r != nil {
					conn.WriteTo(r, from)
				}
			}
		}()
		return conn.LocalAddr().String()
	}
	answer := func(q []byte) []byte { // header with QR, one answer count
		r := append([]byte{}, q...)
		r[2], r[3], r[6], r[7] = 0x81, 0x80, 0, 1
		return r
	}
	if err := platform.ProbeDNS(serve(answer)); err != nil {
		t.Errorf("a good answer: %v", err)
	}
	if err := platform.ProbeDNS(serve(func(q []byte) []byte { r := answer(q); r[0] ^= 0xff; return r })); err == nil {
		t.Error("an answer to another question")
	}
	if err := platform.ProbeDNS(serve(func(q []byte) []byte { r := answer(q); r[3] = 0x83; return r })); err == nil {
		t.Error("NXDOMAIN is no answer")
	}
	if err := platform.ProbeDNS(serve(func(q []byte) []byte { r := answer(q); r[7] = 0; return r })); err == nil {
		t.Error("an answer without records")
	}
}

func TestDeptreeNeedsMeThroughVirtualsAndChains(t *testing.T) {
	tree := "depinfo_1_service='dnsmasq'\n" +
		"depinfo_2_service='dns'\ndepinfo_2_providedby_0='dnsmasq'\ndepinfo_2_needsme_0='squid'\n" +
		"depinfo_3_service='squid'\ndepinfo_3_needsme_0='proxyapp'\n" +
		"depinfo_4_service='proxyapp'\ndepinfo_5_service='other'\ndepinfo_5_needsme_0='proxyapp2'\n"
	got := platform.DeptreeNeedsMe(tree, "dnsmasq")
	if strings.Join(got, ",") != "dns,proxyapp,squid" {
		t.Errorf("%v", got)
	}
	if got := platform.DeptreeNeedsMe(tree, "other"); strings.Join(got, ",") != "proxyapp2" {
		t.Errorf("%v", got)
	}
}

func TestRequireServicesActiveChecksOnlyTheSelectedBackend(t *testing.T) {
	for _, tc := range []struct {
		backend, other string
		unit           string
	}{{"sing-box", platform.MihomoUnitName, platform.SingBoxUnitName}, {"mihomo", platform.SingBoxUnitName, platform.MihomoUnitName}} {
		p := platform.Paths{Root: t.TempDir()}
		if err := os.MkdirAll(filepath.Join(p.Data(), "webinfo"), 0o755); err != nil {
			t.Fatal(err)
		}
		state := `{"settings":{"backend":"` + tc.backend + `"}}`
		if err := os.WriteFile(filepath.Join(p.Data(), "webinfo", "atom_proxy.json"), []byte(state), 0o644); err != nil {
			t.Fatal(err)
		}
		f := &testutil.FakeInit{Active: map[string]bool{platform.DNSUnitName: true, tc.unit: true}}
		if err := platform.RequireServicesActive(f, p); err != nil {
			t.Errorf("%s: the other backend being stopped is fine: %v", tc.backend, err)
		}
		f = &testutil.FakeInit{Active: map[string]bool{platform.DNSUnitName: true, tc.other: true}}
		if err := platform.RequireServicesActive(f, p); err == nil || !strings.Contains(err.Error(), tc.unit) {
			t.Errorf("%s: the selected backend is down: %v", tc.backend, err)
		}
		f = &testutil.FakeInit{Active: map[string]bool{tc.unit: true}}
		if err := platform.RequireServicesActive(f, p); err == nil {
			t.Errorf("%s: atom-dns is down", tc.backend)
		}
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
	if err := platform.ExtractPackageArchive(sym, t.TempDir()); err == nil {
		t.Fatal("accepted symlink in package archive")
	}
	trav := makeArchive(&tar.Header{Name: "../escape", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}, "x")
	if err := platform.ExtractPackageArchive(trav, t.TempDir()); err == nil {
		t.Fatal("accepted path traversal in package archive")
	}
}

// Review finding (round 3, P2): only the exit codes of openrc-run status that mean stopped count as stopped; 1 is
// a service rc-service does not know, stopped only when its script is really gone; any other code is an error.
func TestOpenRCStatusCodes(t *testing.T) {
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir(), OpenRC: true}
	stub := testutil.FakeCommands(t, map[string]string{"rc-service": `exit "$(cat "$D/code")"`})
	for _, c := range []struct {
		code    string
		script  bool
		running bool
		err     bool
	}{
		{"0", true, true, false}, {"4", true, true, false}, {"8", true, true, false},
		{"3", true, false, false}, {"16", true, false, false}, {"32", true, false, false},
		{"1", true, false, true}, {"2", true, false, true}, {"5", true, false, true}, {"127", true, false, true},
		{"1", false, false, false}, {"3", false, false, false}, {"2", false, false, true},
	} {
		os.WriteFile(filepath.Join(stub, "code"), []byte(c.code), 0o644)
		os.Remove(p.UnitFile(platform.DNSUnitName))
		if c.script {
			platform.WriteFileAtomic(p.UnitFile(platform.DNSUnitName), []byte("#!/sbin/openrc-run\n"), 0o755)
		}
		running, err := platform.ServiceRunning(context.Background(), p, platform.DNSUnitName)
		if running != c.running || (err != nil) != c.err {
			t.Errorf("exit %s (script there: %v): running %v, error %v", c.code, c.script, running, err)
		}
	}
}

func TestParseCPUInfoAMD64V3(t *testing.T) {
	v3 := "processor\t: 0\nflags\t\t: fpu sse sse2 pni ssse3 fma cx16 sse4_1 sse4_2 movbe popcnt xsave avx f16c lahf_lm abm bmi1 avx2 bmi2\n"
	if !platform.ParseCPUInfoAMD64V3(v3) {
		t.Fatal("expected v3 cpuinfo to pass")
	}
	// Missing avx2 (e.g. Celeron J4125 / N5105 or QEMU x86-64-v2-AES)
	v2 := "processor\t: 0\nflags\t\t: fpu sse sse2 pni ssse3 cx16 sse4_1 sse4_2 popcnt xsave lahf_lm\n"
	if platform.ParseCPUInfoAMD64V3(v2) {
		t.Fatal("expected v2 cpuinfo to fail")
	}
	// Missing abm/lzcnt
	noABM := "processor\t: 0\nflags\t\t: pni ssse3 fma cx16 sse4_1 sse4_2 movbe popcnt xsave avx f16c lahf_lm bmi1 avx2 bmi2\n"
	if platform.ParseCPUInfoAMD64V3(noABM) {
		t.Fatal("expected cpuinfo without abm to fail")
	}
	// Heterogeneous: core 0 has v3, core 1 lacks bmi2
	mixed := v3 + "\nprocessor\t: 1\nflags\t\t: pni ssse3 fma cx16 sse4_1 sse4_2 movbe popcnt xsave avx f16c lahf_lm abm bmi1 avx2\n"
	if platform.ParseCPUInfoAMD64V3(mixed) {
		t.Fatal("expected mixed cpuinfo where one core lacks bmi2 to fail")
	}
	if platform.ParseCPUInfoAMD64V3("Features\t: fp asimd aes\n") {
		t.Fatal("expected arm64 cpuinfo without x86 flags to fail")
	}
}
