package core

import (
	"atom-installer/internal/platform"
	"atom-installer/internal/testutil"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRenderNft(t *testing.T) {
	got, err := RenderNft([]string{"ens34", "ens35"}, false)
	if err != nil {
		t.Fatal(err)
	}
	// Every IPv4 TCP and UDP from the LAN, not for this machine, goes to sing-box: no sets to pick from.
	for _, want := range []string{
		`iifname != { "ens34", "ens35" } return`,
		"fib daddr type { local, broadcast, multicast } return",
		"meta nfproto ipv4 meta l4proto tcp redirect to :7892\n",
		"fib daddr type { local, broadcast, multicast } return\n\t\tip daddr @quic_fakeip4 udp dport 443 redirect to :1\n",
		"ct direction reply return\n\t\tip daddr @quic_fakeip4 udp dport 443 ct state new return\n\t\tmeta nfproto ipv4 meta l4proto udp tproxy ip to :7893 meta mark set 0x233 accept\n",
		"delete table inet atom",
		`iifname "lo" meta mark 0x233 ip daddr @output_fakeip4 meta l4proto udp ct direction original counter tproxy ip to :7893 accept`,
		"ip daddr @output_fakeip4 meta l4proto tcp ct direction original counter redirect to :7892",
		"ip daddr @output_fakeip4 meta l4proto udp ct direction original counter meta mark set 0x233",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("nft rules lack %q", want)
		}
	}
	for _, unwanted := range []string{"set fakeip4", "set iprule4", "@fakeip4", "@iprule4"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("nft rules still pick destinations: %q", unwanted)
		}
	}
	if _, err := RenderNft([]string{`eth0" }; flush ruleset; #`}, false); err == nil {
		t.Error("an interface name that is not a plain name must be refused")
	}
	if _, err := RenderNft(nil, false); err == nil {
		t.Error("no interface must be refused")
	}
}

func TestRenderGatewayNft(t *testing.T) {
	got, err := RenderGatewayNft([]string{"ens34"}, "ens33")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `iifname { "ens34" } oifname "ens33" masquerade`) {
		t.Errorf("unexpected NAT rule:\n%s", got)
	}
	wan, err := RenderWANNft("ens33", 80)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{`add table inet atom_wan`, `iifname "ens33" tcp dport { 53, 80 } drop`, `iifname "ens33" udp dport 53 drop`, `tcp dport @tcp_proxy_ports drop`, `udp dport @udp_proxy_ports drop`} {
		if !strings.Contains(wan, rule) {
			t.Errorf("missing WAN rule %q in:\n%s", rule, wan)
		}
	}
	if _, err := RenderGatewayNft([]string{"ens34"}, `a" b`); err == nil {
		t.Error("a bad WAN name must be refused")
	}
}

func TestRenderUnits(t *testing.T) {
	p := platform.Paths{Root: "/opt/atom", UnitDir: "/etc/systemd/system"}
	bypass := RenderDNSUnit(p, "/usr/sbin/nft", "/usr/sbin/sysctl", false, "")
	if strings.Contains(bypass, "atom-gateway.nft") || strings.Contains(bypass, "ip_forward") {
		t.Errorf("the single-NIC unit must not touch NAT or ip_forward:\n%s", bypass)
	}
	for _, want := range []string{`ExecStartPre=/opt/atom/bin/atom-installer sync-nft --root "/opt/atom" --load-atom`, "ExecStartPre=/opt/atom/lib/policy-route.sh", "ExecStart=/opt/atom/bin/atomdns start -d /opt/atom/data -c config_custom.yaml"} {
		if !strings.Contains(bypass, want) {
			t.Errorf("DNS unit lacks %q", want)
		}
	}
	gw := RenderDNSUnit(p, "/usr/sbin/nft", "/usr/sbin/sysctl", true, "")
	for _, want := range []string{"nft -f /opt/atom/etc/atom-gateway.nft", "sysctl -w net.ipv4.ip_forward=1"} {
		if !strings.Contains(gw, want) {
			t.Errorf("gateway unit lacks %q", want)
		}
	}
	if strings.Index(gw, "--load-atom") > strings.Index(gw, "policy-route.sh") {
		t.Error("rules are loaded before the policy routing")
	}
	sb := RenderSingBoxUnit(p)
	for _, want := range []string{"ExecReload=/bin/kill -HUP $MAINPID", "Restart=on-failure", "ConditionPathExists=/opt/atom/data/sing-box/config.json", "/opt/atom/bin/sing-box run -D /opt/atom/data/sing-box"} {
		if !strings.Contains(sb, want) {
			t.Errorf("sing-box unit lacks %q", want)
		}
	}
}

func TestSetPanelPort(t *testing.T) {
	in := "log:\n  level: warn\n\n#comment\napi:\n  http: \"0.0.0.0:9099\"\n\ninclude:\n  - \"a.yaml\"\n"
	out, err := SetPanelPort(in, 80)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `http: "0.0.0.0:80"`) || strings.Contains(out, "9099") || !strings.Contains(out, "include:") {
		t.Errorf("unexpected result:\n%s", out)
	}
	if _, err := SetPanelPort("log:\n  level: warn\n", 80); err == nil {
		t.Error("a configuration without api.HTTP must be refused")
	}
	// the shipped configuration, when this checkout has it
	if data, err := os.ReadFile("../../../atomdns/config/config_custom.yaml"); err == nil {
		if _, err := SetPanelPort(string(data), 8080); err != nil {
			t.Errorf("the shipped config_custom.yaml: %v", err)
		}
	}
}

func TestParseUpstreams(t *testing.T) {
	ups, err := ParseUpstreams("# c\n223.5.5.5\nhttps://dns.alidns.com/dns-query 223.5.5.5\n\ntcp://1.1.1.1\ntls://dns.google 8.8.8.8", false, "d")
	if err != nil {
		t.Fatal(err)
	}
	if len(ups) != 4 {
		t.Fatalf("%d upstreams", len(ups))
	}
	if ups[0].Addr != "udp://223.5.5.5" || ups[0].Protocol != "udp" || ups[0].Tag != "d1" {
		t.Errorf("bare IP: %+v", ups[0])
	}
	if ups[1].Protocol != "https" || ups[1].DialAddr != "223.5.5.5" {
		t.Errorf("DoH: %+v", ups[1])
	}
	if ups[2].Protocol != "tcp" || ups[3].Protocol != "tls" || ups[0].UseProxy || ups[1].UseProxy {
		t.Errorf("domestic upstreams must not use the proxy: %+v", ups)
	}
	fo, err := ParseUpstreams(DefaultForeign+"\n8.8.4.4", true, "f")
	if err != nil {
		t.Fatal(err)
	}
	if !fo[0].UseProxy || !fo[1].UseProxy || fo[2].UseProxy {
		t.Errorf("foreign non-UDP upstreams go through the proxy, UDP cannot: %+v", fo)
	}
	for _, bad := range []string{"quic://1.1.1.1", "https://a b c", "https://x 1.1.1", "udp://"} {
		if _, err := ParseUpstreams(bad, false, "d"); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if d, _ := ParseUpstreams(DefaultDomestic, false, "d"); len(d) != 2 {
		t.Errorf("the default domestic list: %+v", d)
	}
}

func TestDefaultUpstreamsMatchShippedConfig(t *testing.T) {
	for file, want := range map[string][]string{
		"../../../atomdns/config/sub_config/forward_local.yaml": {"223.5.5.5", "dns.alidns.com/dns-query"},
		"../../../atomdns/config/sub_config/forward_nocn.yaml":  {"dns.google/dns-query", "1.1.1.1/dns-query"},
	} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Skip("no atomdns checkout next to the installer")
		}
		for _, w := range want {
			if !strings.Contains(string(data), w) {
				t.Errorf("%s no longer lists %s: update the wizard's default upstreams", file, w)
			}
		}
	}
}

func TestValidatePanelLogin(t *testing.T) {
	ifs := []platform.Iface{{Name: "eth0"}}
	free := func(int) string { return "" }
	base := Config{Topology: "bypass", LAN: []string{"eth0"}, PanelPort: 80, Domestic: DefaultDomestic, Foreign: DefaultForeign, FakeIPRange: DefaultFakeIP, MixedPort: 7890, Backend: "sing-box"}
	for _, tc := range []struct {
		user, password, field string
	}{
		{"", "", ""},
		{"admin", "pw", ""},
		{" ", "pw", "panel_user"},
		{"admin", "", "panel_password"},
		{"a\tb", "pw", "panel_user"},
		{strings.Repeat("u", 65), "pw", "panel_user"},
		{"admin", strings.Repeat("p", 257), "panel_password"},
	} {
		c := base
		c.PanelUser, c.PanelPassword = tc.user, tc.password
		errs := c.Validate(ifs, 9996, free)
		got := ""
		if len(errs) > 0 {
			got = errs[0].Field
		}
		if len(errs) > 1 || got != tc.field {
			t.Errorf("%q/%q: %+v, want %q", tc.user, tc.password, errs, tc.field)
		}
	}
}

func TestAPIClientSendsTheLoginKey(t *testing.T) {
	data := t.TempDir()
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	api := NewAPIClient(0, data)
	api.Base = srv.URL
	if err := api.Call("GET", "/status", nil, nil); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(data, "webinfo"), 0o755)
	os.WriteFile(filepath.Join(data, "webinfo", "atom_auth.json"), []byte(`{"username":"u","salt":"s","hash":"h","key":"K1"}`), 0o600)
	if err := api.Call("GET", "/status", nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "" || got[1] != "Bearer K1" {
		t.Errorf("headers: %q", got)
	}
}

func TestValidate(t *testing.T) {
	ifs := []platform.Iface{{Name: "eth0"}, {Name: "eth1"}}
	free := func(int) string { return "" }
	base := Config{Topology: "bypass", LAN: []string{"eth0"}, PanelPort: 80, Domestic: DefaultDomestic, Foreign: DefaultForeign, FakeIPRange: DefaultFakeIP, MixedPort: 7890, Backend: "sing-box"}
	if errs := base.Validate(ifs, 9996, free); len(errs) != 0 {
		t.Fatalf("a good configuration: %+v", errs)
	}
	fields := func(c Config, busy func(int) string) map[string]bool {
		out := map[string]bool{}
		for _, e := range c.Validate(ifs, 9996, busy) {
			out[e.Field] = true
		}
		return out
	}
	c := base
	c.Topology = "gateway"
	if f := fields(c, free); !f["wan"] || len(f) != 1 {
		t.Errorf("a gateway needs a WAN, no confirmation: %v", f)
	}
	c.WAN = "eth1"
	if f := fields(c, free); len(f) != 0 {
		t.Errorf("a good gateway: %v", f)
	}
	c.WAN = "eth0"
	if f := fields(c, free); !f["wan"] {
		t.Errorf("the WAN cannot be a LAN: %v", f)
	}
	c = base
	c.LAN = []string{"nope"}
	if f := fields(c, free); !f["lan"] {
		t.Errorf("an unknown NIC: %v", f)
	}
	c = base
	c.PanelPort = 53
	if f := fields(c, free); !f["panel_port"] {
		t.Errorf("port 53: %v", f)
	}
	c = base
	c.PanelPort = 9996
	if f := fields(c, free); !f["panel_port"] {
		t.Errorf("the installer's own port: %v", f)
	}
	c = base
	c.MixedPort = 80
	if f := fields(c, free); !f["panel_port"] {
		t.Errorf("the same port twice: %v", f)
	}
	c = base
	if f := fields(c, func(p int) string {
		if p == 80 {
			return "nginx"
		}
		return ""
	}); !f["panel_port"] {
		t.Errorf("a busy panel port: %v", f)
	}
	c = base
	c.Domestic, c.FakeIPRange = "gopher://x", "1.2.3.4/8"
	if f := fields(c, free); !f["domestic"] || !f["fakeip_range"] {
		t.Errorf("bad upstreams and range: %v", f)
	}
}

func TestNodeFormat(t *testing.T) {
	for in, want := range map[string]string{
		"vless://a@b:1?x=y#n":               "link",
		"ss://abc#n\ntrojan://x@y:1":        "link",
		"{\"type\":\"socks\"}":              "json",
		"[{\"type\":\"socks\"}]":            "json",
		"proxies:\n  - name: a":             "yaml",
		"port: 7890\nproxies:\n  - name: a": "yaml",
		"- name: a\n  type: ss":             "yaml",
	} {
		if got := NodeFormat(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"0.1.0", "0.1.0", 0}, {"0.2.0", "0.1.9", 1}, {"0.1.0", "0.1.1", -1}, {"v1.0.0", "0.9.9", 1}, {"0.10.0", "0.9.0", 1}, {"0.1.0-rc1", "0.1.0", 0}} {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("%s vs %s: %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestRefreshData(t *testing.T) {
	pkg, data := t.TempDir(), t.TempDir()
	write := func(root, rel, content string) {
		t.Helper()
		path := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(root, rel string) string {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return "<missing>"
		}
		return string(b)
	}
	write(pkg, "config_custom.yaml", "api:\n  http: \"0.0.0.0:9099\"\n")
	write(pkg, "sub_config/a.yaml", "new-a")
	write(pkg, "rule/atom_catalog.json", "new-catalog")
	write(pkg, "rule/geosite_cn.txt", "shipped-geosite")
	write(pkg, "webinfo/audit_settings.json", "shipped-audit")
	upstreamFiles := []string{
		"sub_config/forward_local.yaml",
		"sub_config/forward_nocn.yaml",
		"sub_config/forward_nocn_ecs.yaml",
	}
	for _, rel := range upstreamFiles {
		write(pkg, rel, "default "+rel)
	}
	const settings = "webinfo/settings.json"
	write(pkg, settings, `{"upstreams":{}}`)
	write(pkg, "README.md", "doc")
	write(pkg, "cache/.gitkeep", "")

	if err := RefreshData(pkg, data, 80, ""); err != nil {
		t.Fatal(err)
	}
	if got := read(data, "config_custom.yaml"); !strings.Contains(got, "0.0.0.0:80") {
		t.Errorf("port not set: %s", got)
	}
	if read(data, "README.md") != "<missing>" {
		t.Error("the configuration's README is not installed")
	}
	if _, err := os.Stat(filepath.Join(data, "cache")); err != nil {
		t.Error("empty directories are created")
	}
	for _, rel := range upstreamFiles {
		if got := read(data, rel); got != "default "+rel {
			t.Errorf("fresh install of %s: %q", rel, got)
		}
		write(data, rel, "custom "+rel)
		write(pkg, rel, "new default "+rel)
	}

	// the user changed things, a daily update replaced a list; then the package is applied again
	const userSettings = `{"upstreams":{"domestic":[{"tag":"lan","addr":"udp://192.168.1.53"}]}}`
	write(data, settings, userSettings)
	write(data, "webinfo/audit_settings.json", "user-audit")
	write(data, "webinfo/atom_rules.json", "user-rules")
	write(data, "rule/geosite_cn.txt", "updated-geosite")
	write(data, "sub_config/a.yaml", "old-a")
	write(data, "sub_config/stale.yaml", "stale")
	write(pkg, "sub_config/a.yaml", "newer-a")
	write(pkg, "rule/atom_catalog.json", "newer-catalog")
	write(pkg, "rule/new_list.txt", "brand-new")
	if err := RefreshData(pkg, data, 8080, ""); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{
		"sub_config/a.yaml": "newer-a", "rule/atom_catalog.json": "newer-catalog", // product files: replaced
		"webinfo/audit_settings.json": "user-audit", "webinfo/atom_rules.json": "user-rules", "rule/geosite_cn.txt": "updated-geosite", // data: kept
		"rule/new_list.txt": "brand-new", // new data files arrive
		settings:            userSettings,
	} {
		if got := read(data, rel); got != want {
			t.Errorf("%s: %q, want %q", rel, got, want)
		}
	}
	for _, rel := range upstreamFiles {
		if got := read(data, rel); got != "custom "+rel {
			t.Errorf("upgrade overwrote %s: %q", rel, got)
		}
	}
	if got := read(data, "config_custom.yaml"); !strings.Contains(got, "0.0.0.0:8080") {
		t.Errorf("port not updated: %s", got)
	}
}

func TestJobView(t *testing.T) {
	j := NewJob([]string{"a", "b"})
	j.Logf("one")
	j.Logf("two")
	j.SetStep(0, "ok")
	j.Warn("careful")
	v := j.View(0)
	if len(v.Log) != 3 || v.Next != 3 || v.Steps[0].Status != "ok" || len(v.Warnings) != 1 || v.Done {
		t.Errorf("%+v", v)
	}
	if v := j.View(2); len(v.Log) != 1 || v.Log[0] != "! careful" {
		t.Errorf("%+v", v)
	}
	j.Finish(nil, 80)
	if v := j.View(3); !v.Done || !v.OK || v.PanelPort != 80 || len(v.Log) != 0 {
		t.Errorf("%+v", v)
	}
}

func TestPruneBackups(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"0.1.9-20261115-100000", "0.1.10-20261115-120000", "reconfigure-20261115-110000", "reconfigure-20261115-130000.000000001", "mine"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	PruneBackups(dir, 3)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	want := []string{"0.1.10-20261115-120000", "mine", "reconfigure-20261115-110000", "reconfigure-20261115-130000.000000001"}
	if !slices.Equal(names, want) {
		t.Errorf("remaining backups %v, want %v", names, want)
	}
}

func TestNftTracksFakeIPRangeAndMixedPortChanges(t *testing.T) {
	p := platform.Paths{Root: t.TempDir()}
	nft := p.Bin("nft")
	batchFile := p.Run("batch")
	t.Setenv("ATOM_TEST_NFT_BATCH", batchFile)
	if err := os.MkdirAll(p.Run(""), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := platform.WriteFileAtomic(nft, []byte("#!/bin/sh\ncat > \"$ATOM_TEST_NFT_BATCH\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := platform.WriteJSON(p.State(), platform.InstallState{Topology: "gateway", NftBin: nft}); err != nil {
		t.Fatal(err)
	}
	rules, err := RenderWANNft("wan0", 80)
	if err != nil {
		t.Fatal(err)
	}
	if err := platform.WriteFileAtomic(p.Etc("atom-wan.nft"), []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, starting := range []bool{true, false} {
		port := 7890
		pool := "28.0.0.0/8"
		if !starting {
			port = 9876
			pool = "198.18.0.0/18"
		}
		path := filepath.Join(p.Data(), "sing-box", "config.json")
		config := fmt.Sprintf(`{"dns":{"servers":[{"type":"fakeip","inet4_range":"%s"}]},"inbounds":[{"type":"mixed","listen_port":%d},{"type":"redirect","listen_port":7892},{"type":"tproxy","listen_port":7893}]}`, pool, port)
		if err := platform.WriteFileAtomic(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := platform.SyncNft(p, starting, false, ""); err != nil {
			t.Fatal(err)
		}
		batch, err := os.ReadFile(batchFile)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{fmt.Sprintf("tcp_proxy_ports { %d }", port), fmt.Sprintf("udp_proxy_ports { %d }", port), "tcp_proxy_ports { 7892 }", "udp_proxy_ports { 7893 }"} {
			if !strings.Contains(string(batch), want) {
				t.Errorf("missing %q in %s", want, batch)
			}
		}
		if !strings.Contains(string(batch), "flush set inet atom output_fakeip4\nflush set inet atom quic_fakeip4\nadd element inet atom output_fakeip4 { "+pool+" }\n") {
			t.Errorf("expected atomic replacement of the FakeIP range: %s", batch)
		}
		if strings.Contains(string(batch), "flush set inet atom_wan") != starting {
			t.Errorf("live reload must retain previously protected ports: %s", batch)
		}
	}
}

func TestNftFollowsTheQUICSwitch(t *testing.T) {
	p := platform.Paths{Root: t.TempDir()}
	batchFile := p.Run("batch")
	t.Setenv("ATOM_TEST_NFT_BATCH", batchFile)
	nft := p.Bin("nft")
	if err := platform.WriteFileAtomic(nft, []byte("#!/bin/sh\ncat > \"$ATOM_TEST_NFT_BATCH\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := platform.WriteJSON(p.State(), platform.InstallState{Topology: "bypass", NftBin: nft}); err != nil {
		t.Fatal(err)
	}
	config := `{"dns":{"servers":[{"type":"fakeip","inet4_range":"28.0.0.0/8"}]}}`
	if err := platform.WriteFileAtomic(filepath.Join(p.Data(), "sing-box", "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		state string
		on    bool
	}{
		{`{"settings":{"block_quic":true}}`, true},
		{`{"settings":{}}`, false},
		{`{broken`, false},
	} {
		if err := platform.WriteFileAtomic(filepath.Join(p.Data(), "webinfo", "atom_proxy.json"), []byte(c.state), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := platform.SyncNft(p, false, false, ""); err != nil {
			t.Fatal(err)
		}
		batch, err := os.ReadFile(batchFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(batch), "flush set inet atom quic_fakeip4\n") {
			t.Errorf("%s: the old range must go: %s", c.state, batch)
		}
		if strings.Contains(string(batch), "add element inet atom quic_fakeip4 { 28.0.0.0/8 }\n") != c.on {
			t.Errorf("%s: want blocked %v: %s", c.state, c.on, batch)
		}
	}
}

func TestMihomoHookUsesItsCandidateBeforeBackendIsSaved(t *testing.T) {
	p := platform.Paths{Root: t.TempDir()}
	batchFile := p.Run("test-batch")
	t.Setenv("ATOM_TEST_NFT_BATCH", batchFile)
	nft := p.Bin("test-nft")
	if err := platform.WriteFileAtomic(nft, []byte("#!/bin/sh\ncat > \"$ATOM_TEST_NFT_BATCH\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := platform.WriteJSON(p.State(), platform.InstallState{Topology: "gateway", NftBin: nft}); err != nil {
		t.Fatal(err)
	}
	rules, err := RenderWANNft("wan0", 80)
	if err != nil {
		t.Fatal(err)
	}
	if err := platform.WriteFileAtomic(p.Etc("atom-wan.nft"), []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(p.Data(), "mihomo", "config.yaml")
	value := []byte(`{"mixed-port":8123,"redir-port":7892,"tproxy-port":7893,"listeners":[{"name":"atom-mixed-10808","type":"mixed","listen":"0.0.0.0","port":10808,"udp":true,"proxy":"g-default"},{"name":"atom-mixed-10809","type":"mixed","listen":"0.0.0.0","port":"10809","udp":true,"proxy":"DIRECT"}],"dns":{"fake-ip-range":"198.18.0.0/16"}}`)
	if err := platform.WriteFileAtomic(path, value, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := platform.SyncNft(p, true, false, "mihomo"); err != nil {
		t.Fatal(err)
	}
	batch, err := os.ReadFile(batchFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"output_fakeip4 { 198.18.0.0/16 }",
		"tcp_proxy_ports { 8123 }",
		"udp_proxy_ports { 8123 }",
		"udp_proxy_ports { 7892 }",
		"tcp_proxy_ports { 7893 }",
		"tcp_proxy_ports { 10808 }",
		"udp_proxy_ports { 10808 }",
		"tcp_proxy_ports { 10809 }",
		"udp_proxy_ports { 10809 }",
	} {
		if !strings.Contains(string(batch), want) {
			t.Errorf("missing %q in %s", want, batch)
		}
	}
}

func TestUpgradeChecksCandidateBeforeChanges(t *testing.T) {
	p := platform.Paths{Root: t.TempDir()}
	pkg := t.TempDir()
	st := platform.InstallState{Version: "0.1.9", Complete: true, PanelPort: 8080}
	for _, item := range []struct {
		path, body string
		mode       os.FileMode
	}{
		{p.Bin("atomdns"), "live binary", 0o755},
		{filepath.Join(p.Data(), "webinfo", "atom_rules.json"), `{"future_field":1}`, 0o600},
		{filepath.Join(p.Data(), "config_custom.yaml"), "live config", 0o644},
		{filepath.Join(pkg, "config", "config_custom.yaml"), "api:\n  http: \"0.0.0.0:80\"\n", 0o644},
		{filepath.Join(pkg, "bin", "atomdns"), `#!/bin/sh
set -eu
test "$1" = check && grep -q future_field "$3/webinfo/atom_rules.json" && grep -q 8080 "$3/config_custom.yaml" || exit 11
echo 'unknown field future_field'
exit 12
`, 0o755},
	} {
		if err := platform.WriteFileAtomic(item.path, []byte(item.body), item.mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := platform.WriteJSON(p.State(), st); err != nil {
		t.Fatal(err)
	}
	if err := platform.SaveChanges(p, &platform.Changes{}); err != nil {
		t.Fatal(err)
	}
	log := &testutil.RecLogger{}
	ins := Installer{Paths: p, PkgDir: pkg, Version: "0.1.8"}
	if err := ins.Upgrade(&st, log); err == nil || !strings.Contains(strings.Join(log.Lines, "\n"), "unknown field future_field") {
		t.Fatalf("candidate should see existing state and packaged configuration: %v, %v", err, log.Lines)
	}
	if _, err := os.Stat(p.Backup()); !os.IsNotExist(err) {
		t.Fatalf("preflight failure must precede backup and service changes: %v", err)
	}
	for path, want := range map[string]string{p.Bin("atomdns"): "live binary", filepath.Join(p.Data(), "config_custom.yaml"): "live config"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("live file %s changed: %q, %v", path, got, err)
		}
	}
}

func TestUninstallRefusesLostRecoveryRecords(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
		if err := platform.WriteJSON(p.State(), platform.InstallState{Complete: true}); err != nil {
			t.Fatal(err)
		}
		if corrupt {
			if err := os.WriteFile(p.Changes(), []byte(`{"network":true,`), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(p.DNSUnit(), []byte("existing unit"), 0o644); err != nil {
			t.Fatal(err)
		}
		log := &testutil.RecLogger{}
		if err := Uninstall(p, true, log); err == nil || !strings.Contains(err.Error(), p.Changes()) || len(log.Lines) != 0 {
			t.Fatalf("uninstall must stop before cleanup: %v, %v", err, log.Lines)
		}
		if _, err := os.Stat(p.DNSUnit()); err != nil {
			t.Fatalf("uninstall removed the unit: %v", err)
		}
	}
}

func TestLegacyTorRefusedBeforeStartup(t *testing.T) {
	for file, data := range map[string]string{
		"webinfo/atom_proxy.json": `{"nodes":[{"id":"n-oldtor","outbound":{"type":"tor"}}]}`,
		"sing-box/config.json":    `{"outbounds":[{"tag":"n-oldtor","type":"tor"}]}`,
	} {
		p := platform.Paths{Root: t.TempDir()}
		if err := platform.WriteFileAtomic(filepath.Join(p.Data(), file), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := CheckLegacyTor(p); err == nil || !strings.Contains(err.Error(), "n-oldtor") {
			t.Fatalf("%s: %v", file, err)
		}
	}
}

func TestRouteConflict(t *testing.T) {
	ours := "9233:\tfrom all fwmark 0x233 lookup 233\n"
	if c := routeConflict("0:\tfrom all lookup local\n32766:\tfrom all lookup main\n", ""); c != "" {
		t.Errorf("an empty table is free: %q", c)
	}
	if c := routeConflict("0:\tfrom all lookup local\n"+ours, "local default dev lo scope host \n"); c != "" {
		t.Errorf("what an earlier try left is not a conflict: %q", c)
	}
	if c := routeConflict("100:\tfrom 10.9.0.0/16 lookup 233\n", ""); c == "" {
		t.Error("another rule that uses table 233 is a conflict")
	}
	if c := routeConflict("", "default via 10.0.0.1 dev eth1\n"); c == "" {
		t.Error("another route in table 233 is a conflict")
	}
	if r := tableRoutes("Error: ipv4: FIB table does not exist.\nDump terminated", errors.New("exit status 2")); routeConflict("", r) != "" {
		t.Errorf("a table that was never created is free: %q", r)
	}
}

func TestFinalize(t *testing.T) {
	ins := &Installer{Paths: platform.Paths{Root: t.TempDir()}, Version: "0.1.0"}
	if err := ins.finalize(); err == nil {
		t.Error("nothing was installed: finalize must fail")
	}
	if platform.HasData(ins.Paths) {
		t.Error("a failed finalize leaves no data marker")
	}
	if err := platform.WriteJSON(ins.Paths.State(), &platform.InstallState{Version: "0.1.0"}); err != nil {
		t.Fatal(err)
	}
	if err := ins.finalize(); err != nil {
		t.Fatal(err)
	}
	st, _ := platform.LoadState(ins.Paths)
	if !st.Complete || !platform.HasData(ins.Paths) {
		t.Errorf("complete=%v data=%v", st.Complete, platform.HasData(ins.Paths))
	}
}

func TestMakeBackupCoversEverythingTheUpgradeOverwrites(t *testing.T) {
	root := t.TempDir()
	unitDir := t.TempDir()
	p := platform.Paths{Root: root, UnitDir: unitDir}
	ins := &Installer{Paths: p}
	files := map[string]string{
		filepath.Join(root, "bin/atomdns"):                  "bin",
		filepath.Join(root, "etc/install.json"):             "state",
		filepath.Join(root, "lib/policy-route.sh"):          "route",
		filepath.Join(root, "data/sub_config/a.yaml"):       "sub",
		filepath.Join(root, "data/ui/main/index.html"):      "ui",
		filepath.Join(root, "data/config_custom.yaml"):      "cfg",
		filepath.Join(root, "data/rule/atom_catalog.json"):  "catalog",
		filepath.Join(unitDir, platform.DNSUnitName):        "unit1",
		filepath.Join(unitDir, platform.SingBoxUnitName):    "unit2",
		filepath.Join(root, "data/webinfo/atom_rules.json"): "user data",
	}
	for path, content := range files {
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte(content), 0o644)
	}
	dir := filepath.Join(root, "backup/x")
	if err := ins.MakeBackup(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bin/atomdns", "etc/install.json", "lib/policy-route.sh", "data/sub_config/a.yaml", "data/ui/main/index.html", "data/config_custom.yaml", "data/rule/atom_catalog.json", "units/" + platform.DNSUnitName, "units/" + platform.SingBoxUnitName} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s is not in the backup", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "data/webinfo")); err == nil {
		t.Error("the user's data is not part of the backup")
	}
}

func TestUninstallFollowsTheOwnershipRecord(t *testing.T) {
	testutil.NoHostCommands(t)
	newPaths := func() platform.Paths { return platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()} }

	// the network part was rolled back (or never installed): table 233 and the nft tables are not touched
	p := newPaths()
	if err := platform.WriteJSON(p.State(), &platform.InstallState{Version: "0.1.0"}); err != nil {
		t.Fatal(err)
	}
	if err := platform.SaveChanges(p, &platform.Changes{Network: false}); err != nil {
		t.Fatal(err)
	}
	log := &testutil.RecLogger{}
	if err := Uninstall(p, false, log); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"nft", "ip route flush", "ip rule", "disable --now"} {
		if log.Ran(sub) {
			t.Errorf("a rolled back install must not run %q on uninstall: %v", sub, log.Lines)
		}
	}

	// the network part is the installer's: it is torn down, and then no longer claimed
	p = newPaths()
	platform.WriteJSON(p.State(), &platform.InstallState{Version: "0.1.0"})
	platform.SaveChanges(p, &platform.Changes{Network: true})
	log = &testutil.RecLogger{}
	Uninstall(p, true, log)
	for _, sub := range []string{"nft delete table inet atom", "ip route flush table 233", "ip rule del fwmark 0x233"} {
		if !log.Ran(sub) {
			t.Errorf("an owned network must be torn down with %q: %v", sub, log.Lines)
		}
	}

	// only changes.json (a service was stopped, the install never got to write install.json): nothing of the
	// network is touched and the service is restored
	p = newPaths()
	platform.SaveChanges(p, &platform.Changes{DisabledUnits: []platform.UnitState{{Unit: "x-test.service"}}})
	if !HasRecords(p) {
		t.Fatal("changes.json alone is a record")
	}
	log = &testutil.RecLogger{}
	if err := Uninstall(p, false, log); err != nil {
		t.Fatal(err)
	}
	if log.Ran("nft") || log.Ran("ip route") || log.Ran("daemon-reload") {
		t.Errorf("without install.json the network and the units are left alone: %v", log.Lines)
	}
	if HasRecords(newPaths()) {
		t.Error("no records, no uninstall")
	}
}

func TestTeardownClearsOwnership(t *testing.T) {
	testutil.NoHostCommands(t)
	p := platform.Paths{Root: t.TempDir()}
	platform.SaveChanges(p, &platform.Changes{Network: true, IPForwardBefore: ""})
	ins := Installer{Paths: p}
	ins.rollbackNetwork(&testutil.RecLogger{})
	if ch, err := platform.LoadChanges(p); err != nil || ch.Network {
		t.Error("after a teardown the network is no longer the installer's")
	}
	log := &testutil.RecLogger{}
	ins.rollbackNetwork(log) // a second teardown must not touch anything
	if log.Ran("nft") || log.Ran("ip ") {
		t.Errorf("%v", log.Lines)
	}
}

func TestClientRoutes(t *testing.T) {
	ifaces := []platform.Iface{{Name: "ens33", Addrs: []string{"10.0.2.4/24"}}, {Name: "ens34", Addrs: []string{"10.0.3.4/24"}, Default: true}}
	lan := []string{"ens33"}
	if r, errs := ClientRoutes(lan, "", "", "28.0.0.0/8", ifaces); r != nil || errs != nil {
		t.Errorf("both empty: clients on the LAN, no routes: %v %v", r, errs)
	}
	r, errs := ClientRoutes(lan, "10.0.2.2", "10.0.0.0/24\n# a comment\n10.0.1.0/24\n10.0.0.0/24", "28.0.0.0/8", ifaces)
	if errs != nil || len(r) != 2 || r[0] != (platform.ClientRoute{Net: "10.0.0.0/24", Via: "10.0.2.2", Dev: "ens33"}) || r[1].Net != "10.0.1.0/24" {
		t.Errorf("routes: %v %v", r, errs)
	}
	field := func(errs []FieldError, f string) string {
		for _, e := range errs {
			if e.Field == f {
				return e.Msg
			}
		}
		return ""
	}
	for _, c := range []struct{ gw, nets, field string }{
		{"10.0.2.2", "", "client_nets"},            // a gateway without networks
		{"", "10.0.0.0/24", "lan_gateway"},         // networks without a gateway
		{"10.0.3.1", "10.0.0.0/24", "lan_gateway"}, // the gateway is on the WAN side
		{"fe80::1", "10.0.0.0/24", "lan_gateway"},
		{"10.0.2.2", "10.0.2.0/24", "client_nets"}, // already on the LAN
		{"10.0.2.2", "10.0.0.5/24", "client_nets"}, // host bits
		{"10.0.2.2", "0.0.0.0/0", "client_nets"},
		{"10.0.2.2", "28.1.0.0/16", "client_nets"}, // inside the FakeIP range
		{"10.0.2.2", "10.0.0.0/24 10.1.0.0/16 foo", "client_nets"},
	} {
		if _, errs := ClientRoutes(lan, c.gw, c.nets, "28.0.0.0/8", ifaces); field(errs, c.field) == "" {
			t.Errorf("%q %q: want an error on %s, got %v", c.gw, c.nets, c.field, errs)
		}
	}
	cfg := Config{Topology: "gateway", LAN: lan, WAN: "ens34", LANGateway: "10.0.3.1", ClientNets: "10.0.0.0/24", PanelPort: 80, Domestic: DefaultDomestic, Foreign: DefaultForeign, FakeIPRange: DefaultFakeIP, MixedPort: 7890, Backend: "sing-box"}
	if field(cfg.Validate(ifaces, 9996, func(int) string { return "" }), "lan_gateway") == "" {
		t.Error("Validate must check the client routes of a gateway")
	}
	cfg.Topology, cfg.LAN = "bypass", []string{"ens33"}
	if errs := cfg.Validate(ifaces, 9996, func(int) string { return "" }); len(errs) != 0 {
		t.Errorf("a bypass installation ignores them: %v", errs)
	}
}

func TestParseViaRoutes(t *testing.T) {
	text := "default via 10.0.3.1 dev ens34 onlink \n10.0.0.0/24 via 10.0.2.2 dev ens33 src 10.0.2.4 \n10.0.2.0/24 dev ens33 proto kernel scope link src 10.0.2.4 \n10.9.9.9 via 10.0.2.2 dev ens33\n"
	got := platform.ParseViaRoutes(text)
	if len(got) != 1 || got[0] != (platform.ClientRoute{Net: "10.0.0.0/24", Via: "10.0.2.2", Dev: "ens33"}) {
		t.Errorf("%v", got)
	}
}

func TestPolicyRouteWithClientRoutes(t *testing.T) {
	s, err := RenderPolicyRoute([]platform.ClientRoute{{Net: "10.0.0.0/24", Via: "10.0.2.2", Dev: "ens33"}}, nil)
	if err != nil || !strings.Contains(s, "ip route replace 10.0.0.0/24 via 10.0.2.2 dev ens33\n") || !strings.Contains(s, "lookup "+platform.RouteTable) {
		t.Errorf("%v\n%s", err, s)
	}
	for _, bad := range []platform.ClientRoute{
		{Net: "10.0.0.0/24; reboot", Via: "10.0.2.2", Dev: "ens33"},
		{Net: "10.0.0.1/24", Via: "10.0.2.2", Dev: "ens33"},
		{Net: "10.0.0.0/24", Via: "x", Dev: "ens33"},
		{Net: "10.0.0.0/24", Via: "10.0.2.2", Dev: "ens33 && x"},
	} {
		if _, err := RenderPolicyRoute([]platform.ClientRoute{bad}, nil); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}

func TestOwnRoutes(t *testing.T) {
	a := platform.ClientRoute{Net: "10.0.0.0/24", Via: "10.0.2.2", Dev: "ens33"}
	b := platform.ClientRoute{Net: "10.0.1.0/24", Via: "10.0.2.2", Dev: "ens33"}
	table := map[string]string{}
	existing := func(r platform.ClientRoute) string { return table[r.Net] }
	log := &testutil.RecLogger{}
	// the machine already has a: it stays the machine's; b is new and the installer's
	table[a.Net] = "10.0.0.0/24 via 10.0.2.2 dev ens33 src 10.0.2.4 "
	got, err := OwnRoutes(nil, []platform.ClientRoute{a, b}, existing, log)
	if err != nil || len(got) != 1 || got[0] != b {
		t.Errorf("%v %v", got, err)
	}
	// b, added by the installer before, is in the table now and still the installer's
	table[b.Net] = "10.0.1.0/24 via 10.0.2.2 dev ens33 "
	if got, err := OwnRoutes([]platform.ClientRoute{b}, []platform.ClientRoute{a, b}, existing, log); err != nil || len(got) != 1 || got[0] != b {
		t.Errorf("%v %v", got, err)
	}
	// a route for the network through another gateway is a conflict
	table[a.Net] = "10.0.0.0/24 via 10.0.2.9 dev ens33 "
	if _, err := OwnRoutes(nil, []platform.ClientRoute{a}, existing, log); err == nil {
		t.Error("another gateway for the same network must be refused")
	}
}

func TestReplyViaRouter(t *testing.T) {
	off, _ := RenderNft([]string{"eth0"}, false)
	if strings.Contains(off, "ct mark") || strings.Contains(off, "output_reply") {
		t.Errorf("without the option nothing is marked:\n%s", off)
	}
	on, err := RenderNft([]string{"eth0"}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"meta l4proto tcp ct mark set 0x234 redirect to :7892\n",
		"meta l4proto udp ct mark set 0x234 tproxy ip to :7893 meta mark set 0x233 accept\n",
		"type route hook output priority mangle; policy accept;\n\t\tct direction reply ct mark 0x234 meta mark set 0x234\n",
	} {
		if !strings.Contains(on, want) {
			t.Errorf("nft rules lack %q:\n%s", want, on)
		}
	}
	pr, err := RenderPolicyRoute(nil, &platform.ClientRoute{Net: "0.0.0.0/0", Via: "192.168.1.1", Dev: "eth0"})
	if err != nil || !strings.Contains(pr, "ip rule add fwmark 0x234 lookup 234 priority 9234\n") || !strings.Contains(pr, "ip route replace default via 192.168.1.1 dev eth0 table 234\n") {
		t.Errorf("%v\n%s", err, pr)
	}
	if _, err := RenderPolicyRoute(nil, &platform.ClientRoute{Net: "0.0.0.0/0", Via: "192.168.1.1; reboot", Dev: "eth0"}); err == nil {
		t.Error("a bad router must be refused")
	}
	p := platform.Paths{Root: "/opt/atom", UnitDir: "/etc/systemd/system"}
	u := RenderDNSUnit(p, "/usr/sbin/nft", "/usr/sbin/sysctl", false, "eth0.10")
	if !strings.Contains(u, "ExecStartPre=/usr/sbin/sysctl -w net/ipv4/conf/all/accept_redirects=0 net/ipv4/conf/eth0.10/accept_redirects=0\n") {
		t.Errorf("redirects must be off:\n%s", u)
	}

	ifs := []platform.Iface{{Name: "eth0", Addrs: []string{"192.168.1.2/24"}}}
	for router, ok := range map[string]bool{"192.168.1.1": true, "192.168.1.2": false, "10.0.0.1": false, "": false, "x": false, "fe80::1": false} {
		if got := checkRouter(router, "eth0", ifs) == ""; got != ok {
			t.Errorf("router %q: ok=%v", router, got)
		}
	}
	c := Config{Topology: "bypass", LAN: []string{"eth0"}, PanelPort: 80, Domestic: DefaultDomestic, Foreign: DefaultForeign, FakeIPRange: DefaultFakeIP, MixedPort: 7890, Backend: "sing-box", ReplyVia: true}
	hasRouter := false
	for _, e := range c.Validate(ifs, 9996, func(int) string { return "" }) {
		hasRouter = hasRouter || e.Field == "router"
	}
	if !hasRouter {
		t.Error("the option needs the router")
	}
	c.Router = "192.168.1.1"
	if errs := c.Validate(ifs, 9996, func(int) string { return "" }); len(errs) != 0 {
		t.Errorf("%v", errs)
	}

	if c := replyConflict("9234:\tfrom all fwmark 0x234 lookup 234\n", "", false); c != "" {
		t.Errorf("our own rule is no conflict: %s", c)
	}
	for _, other := range []string{"100:\tfrom 10.9.0.0/16 lookup 234\n", "9234:\tfrom 10.0.0.0/8 fwmark 0x234 lookup 234\n", "200:\tfrom all fwmark 0x234 lookup main\n"} {
		if c := replyConflict(other, "", false); c == "" {
			t.Errorf("%q is a conflict", other)
		}
	}
	if replyConflict("", "10.0.0.0/24 via 10.0.0.1 dev eth1\n", true) == "" {
		t.Error("a route the installer did not add is a conflict")
	}
	if replyConflict("", "default via 10.0.0.1 dev eth1\n", false) == "" || replyConflict("", "default via 10.0.0.1 dev eth1\n", true) != "" {
		t.Error("routes in table 234 are a conflict unless the installer added them")
	}
	if got := platform.ParseDefaultVia("default via 192.168.1.1 dev eth0 proto dhcp \n10.0.0.0/24 via 10.0.2.2 dev ens33\n"); got["eth0"] != "192.168.1.1" || len(got) != 1 {
		t.Errorf("%v", got)
	}
}

func TestRenderOpenRCServices(t *testing.T) {
	p := platform.Paths{Root: "/opt/atom", OpenRC: true}
	dns := RenderDNSInit(p, "/usr/sbin/nft", "/sbin/sysctl", false, "")
	for _, want := range []string{"#!/sbin/openrc-run", "supervisor=supervise-daemon", "respawn_max=0", `rc_ulimit="-n 1048576"`, "ulimit -Hn", "command=/opt/atom/bin/atomdns",
		`command_args="start -d /opt/atom/data -c config_custom.yaml"`, "need net", "/var/log/atom/atom-dns.log", "start_pre()",
		`/opt/atom/bin/atom-installer sync-nft --root "/opt/atom" --load-atom || return 1`, "/opt/atom/lib/policy-route.sh || return 1"} {
		if !strings.Contains(dns, want) {
			t.Errorf("DNS init script lacks %q:\n%s", want, dns)
		}
	}
	if strings.Contains(dns, "ip_forward") || strings.Contains(dns, "atom-gateway.nft") {
		t.Error("single NIC script must not touch NAT or ip_forward")
	}
	gw := RenderDNSInit(p, "/usr/sbin/nft", "/sbin/sysctl", true, "eth0")
	if !strings.Contains(gw, "/sbin/sysctl -w net.ipv4.ip_forward=1") || !strings.Contains(gw, "atom-gateway.nft") || !strings.Contains(gw, "conf/eth0/accept_redirects=0") {
		t.Errorf("gateway script:\n%s", gw)
	}
	if strings.Index(gw, "--load-atom") > strings.Index(gw, "policy-route.sh") {
		t.Error("rules are loaded before the policy routing")
	}
	sb := RenderSingBoxInit(p)
	for _, want := range []string{`extra_started_commands="reload"`, "--signal HUP", "supervise-daemon", "/opt/atom/data/sing-box/config.json ] ||", "run -D /opt/atom/data/sing-box -c /opt/atom/data/sing-box/config.json"} {
		if !strings.Contains(sb, want) {
			t.Errorf("sing-box init script lacks %q:\n%s", want, sb)
		}
	}
	if p.DNSUnit() != "/etc/init.d/atom-dns" && (platform.Paths{UnitDir: "/etc/init.d", OpenRC: true}).DNSUnit() != "/etc/init.d/atom-dns" {
		t.Error("OpenRC script name")
	}
	if (platform.Paths{UnitDir: "/u"}).SingBoxUnit() != "/u/atom-sing-box.service" {
		t.Error("systemd unit name")
	}
}

func TestCheckSysctlWritable(t *testing.T) {
	dir := t.TempDir()
	writable := filepath.Join(dir, "sysctl_ok")
	os.WriteFile(writable, []byte("0\n"), 0o644)
	if err := checkSysctlWritable(writable); err != nil {
		t.Errorf("writable sysctl failed: %v", err)
	}
	if err := checkSysctlWritable(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing sysctl must fail")
	}
	readonly := filepath.Join(dir, "sysctl_ro")
	os.WriteFile(readonly, []byte("0\n"), 0o444)
	if os.Geteuid() != 0 {
		if err := checkSysctlWritable(readonly); err == nil {
			t.Error("read-only sysctl must fail")
		}
	}
}

func TestSetReloadCommand(t *testing.T) {
	in := "# reload: [x]\nsingbox:\n    enabled: true\n        reload: [systemctl, reload-or-restart, atom-sing-box.service]\n        other: [a]\n"
	out, err := SetReloadCommand(in, "/opt/atom/lib/reload-sing-box.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "        reload: [/opt/atom/lib/reload-sing-box.sh]\n") || !strings.Contains(out, "# reload: [x]") || !strings.Contains(out, "other: [a]") {
		t.Errorf("%s", out)
	}
	if _, err := SetReloadCommand("nothing: 1\n", "x"); err == nil {
		t.Error("a file without a reload line must fail")
	}
	shipped, err := os.ReadFile("../../../atomdns/config/sub_config/atom_rules.yaml")
	if err == nil {
		if _, err := SetReloadCommand(string(shipped), "/x"); err != nil {
			t.Errorf("the shipped atom_rules.yaml: %v", err)
		}
	}
	// refreshData applies it to atom_rules.yaml only, and only when asked
	pkg, data := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(pkg, "sub_config"), 0o755)
	os.WriteFile(filepath.Join(pkg, "sub_config", "atom_rules.yaml"), []byte(in), 0o644)
	os.WriteFile(filepath.Join(pkg, "config_custom.yaml"), []byte("api:\n  http: \"0.0.0.0:80\"\n"), 0o644)
	if err := RefreshData(pkg, data, 80, "/r.sh"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(data, "sub_config", "atom_rules.yaml"))
	if !strings.Contains(string(got), "reload: [/r.sh]") {
		t.Errorf("%s", got)
	}
	if err := RefreshData(pkg, data, 80, ""); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(filepath.Join(data, "sub_config", "atom_rules.yaml"))
	if !strings.Contains(string(got), "systemctl, reload-or-restart") {
		t.Errorf("without a reload command the file is copied as it is: %s", got)
	}
}

func TestUninstallRemovesOpenRCLogs(t *testing.T) {
	logs := filepath.Join(t.TempDir(), "atom")
	platform.OpenRCLogDir = logs
	defer func() { platform.OpenRCLogDir = "/var/log/atom" }()
	for _, purge := range []bool{false, true} {
		os.MkdirAll(logs, 0o755)
		os.WriteFile(filepath.Join(logs, "atom-dns.log"), []byte("x"), 0o644)
		p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir(), OpenRC: true}
		platform.WriteJSON(p.State(), &platform.InstallState{Version: "0.1.0"})
		platform.SaveChanges(p, &platform.Changes{})
		if err := Uninstall(p, purge, &testutil.RecLogger{}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(logs); err == nil {
			t.Errorf("purge=%v: the log directory stays", purge)
		}
	}
}

func TestConfigFromState(t *testing.T) {
	st := &platform.InstallState{Topology: "gateway", LAN: []string{"eth1"}, WAN: "eth0", PanelPort: 8080,
		ClientRoutes: []platform.ClientRoute{{Net: "10.1.0.0/24", Via: "192.168.1.2", Dev: "eth1"}, {Net: "10.2.0.0/24", Via: "192.168.1.2", Dev: "eth1"}}}
	c := ConfigFromState(st)
	if c.Topology != "gateway" || c.WAN != "eth0" || c.PanelPort != 8080 || c.LANGateway != "192.168.1.2" || c.ClientNets != "10.1.0.0/24\n10.2.0.0/24" {
		t.Errorf("%+v", c)
	}
	c = ConfigFromState(&platform.InstallState{Topology: "bypass", LAN: []string{"eth0"}, ReplyVia: "10.0.0.1", PanelPort: 80})
	if !c.ReplyVia || c.Router != "10.0.0.1" || c.LANGateway != "" {
		t.Errorf("%+v", c)
	}
	if c := ConfigFromState(&platform.InstallState{Topology: "bypass"}); c.LAN == nil {
		t.Error("LAN must not be null in JSON")
	}
}

func TestReconfigureLoginValidation(t *testing.T) {
	ifs := []platform.Iface{{Name: "eth0", Addrs: []string{"10.0.0.5/24"}}}
	base := func() Config {
		return Config{Topology: "bypass", LAN: []string{"eth0"}, PanelPort: 8081, KeepData: true, CurrentUser: "admin"}
	}
	has := func(c Config, field string) bool {
		for _, e := range c.Validate(ifs, 9996, func(int) string { return "" }) {
			if e.Field == field {
				return true
			}
		}
		return false
	}
	c := base()
	c.PanelUser = "admin"
	if has(c, "panel_password") {
		t.Error("the same user without a password changes nothing")
	}
	c.PanelUser = "root"
	if !has(c, "panel_password") {
		t.Error("a new user needs a password")
	}
	c = base()
	c.PanelLoginOff = true
	c.PanelUser = "x"
	if has(c, "panel_password") || has(c, "panel_user") {
		t.Error("turning the login off ignores the fields")
	}
	c = base()
	c.CurrentUser = ""
	c.PanelUser = "admin"
	if !has(c, "panel_password") {
		t.Error("without a login a user needs a password")
	}
}

func TestSetLogin(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	api := &APIClient{Base: srv.URL + "/api/v1/atom", HTTP: srv.Client(), AuthFile: filepath.Join(t.TempDir(), "none")}
	j := NewJob(nil)
	for _, c := range []struct {
		cfg  Config
		want string
	}{
		{Config{PanelLoginOff: true}, "DELETE /api/v1/atom/auth"},
		{Config{PanelUser: "a", PanelPassword: "b"}, "PUT /api/v1/atom/auth"},
		{Config{PanelUser: "a"}, ""},
		{Config{}, ""},
	} {
		calls = nil
		setLogin(api, c.cfg, j)
		if got := strings.Join(calls, ","); got != c.want {
			t.Errorf("%+v: %q, want %q", c.cfg, got, c.want)
		}
	}
}

func TestReconfigureUndoesWhatTheOldStateLacks(t *testing.T) {
	testutil.NoHostCommands(t)
	route := platform.ClientRoute{Net: "10.1.0.0/24", Via: "192.168.1.2", Dev: "eth1"}
	kept := platform.ClientRoute{Net: "10.2.0.0/24", Via: "192.168.1.2", Dev: "eth1"}
	newCh := &platform.Changes{IPForwardBefore: "0", Reply: true, Routes: []platform.ClientRoute{route, kept}}
	rc := &ReconfigureRun{OldSt: platform.InstallState{Topology: "bypass"}, OldCh: platform.Changes{Routes: []platform.ClientRoute{kept}}}
	log := &testutil.RecLogger{}
	rc.UndoAdditions(newCh, log)
	for _, want := range []string{"nft delete table ip atom_nat", "ip rule del fwmark 0x234", "ip route del 10.1.0.0/24"} {
		if !log.Ran(want) {
			t.Errorf("not undone: %q: %v", want, log.Lines)
		}
	}
	if log.Ran("ip route del 10.2.0.0/24") {
		t.Error("a route the old state had stays")
	}
	// the old state was a gateway with the reply option: nothing of it is taken away
	rc = &ReconfigureRun{OldSt: platform.InstallState{Topology: "gateway", ReplyVia: "10.0.0.1"}, OldCh: platform.Changes{IPForwardBefore: "0", Routes: []platform.ClientRoute{route, kept}}}
	log = &testutil.RecLogger{}
	rc.UndoAdditions(&platform.Changes{IPForwardBefore: "0", Reply: true, Routes: []platform.ClientRoute{route, kept}}, log)
	if len(log.Lines) != 0 {
		t.Errorf("%v", log.Lines)
	}
}

func TestBeginReconfigureBacksUp(t *testing.T) {
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
	ins := &Installer{Paths: p}
	if _, err := ins.BeginReconfigure(&testutil.RecLogger{}); err == nil {
		t.Error("nothing installed")
	}
	platform.WriteJSON(p.State(), &platform.InstallState{Version: "0.1.0", Complete: true, Topology: "bypass", PanelPort: 80})
	platform.SaveChanges(p, &platform.Changes{})
	os.WriteFile(p.DNSUnit(), []byte("unit"), 0o644)
	os.MkdirAll(p.Lib(""), 0o755)
	os.WriteFile(p.Lib("policy-route.sh"), []byte("#!/bin/sh"), 0o755)
	rc, err := ins.BeginReconfigure(&testutil.RecLogger{})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"etc/install.json", "lib/policy-route.sh", "units/atom-dns.service"} {
		if _, err := os.Stat(filepath.Join(rc.Dir, f)); err != nil {
			t.Errorf("%s is not in the backup", f)
		}
	}
	if rc.OldSt.PanelPort != 80 {
		t.Errorf("%+v", rc.OldSt)
	}
}

func TestOwnRoutesChangedGateway(t *testing.T) {
	testutil.NoHostCommands(t)
	old := platform.ClientRoute{Net: "10.1.0.0/24", Via: "192.168.1.2", Dev: "eth1"}
	now := platform.ClientRoute{Net: "10.1.0.0/24", Via: "192.168.1.3", Dev: "eth1"}
	existing := func(platform.ClientRoute) string { return "10.1.0.0/24 via 192.168.1.2 dev eth1 " }
	log := &testutil.RecLogger{}
	got, err := OwnRoutes([]platform.ClientRoute{old}, []platform.ClientRoute{now}, existing, log)
	if err != nil || len(got) != 1 || got[0] != now {
		t.Fatalf("%v %v", got, err)
	}
	if !log.Ran("ip route del 10.1.0.0/24 via 192.168.1.2") {
		t.Errorf("the old route goes: %v", log.Lines)
	}
	if _, err := OwnRoutes(nil, []platform.ClientRoute{now}, existing, log); err == nil {
		t.Error("a route the installer did not add is still a conflict")
	}
}

func TestBackupKeepsThePanelLoginPrivate(t *testing.T) {
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
	ins := &Installer{Paths: p}
	auth := filepath.Join(p.Data(), "webinfo", "atom_auth.json")
	os.MkdirAll(filepath.Dir(auth), 0o755)
	os.WriteFile(auth, []byte(`{"key":"k"}`), 0o600)
	dir := filepath.Join(p.Backup(), "b")
	if err := ins.MakeBackup(dir); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, "data/webinfo/atom_auth.json"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", st, err)
	}
	// a login the failed run created is removed; the old one comes back
	os.WriteFile(auth, []byte(`{"key":"new"}`), 0o600)
	os.MkdirAll(filepath.Join(p.Data(), "sub_config"), 0o755)
	for _, it := range ins.BackupItems() {
		if it.name == "data/webinfo/atom_auth.json" && (!it.file || it.mode != 0o600) {
			t.Errorf("%+v", it)
		}
	}
}

func TestReconfigureRollbackStopsTheNewServicesFirst(t *testing.T) {
	f := &testutil.FakeInit{}
	(&ReconfigureRun{}).Quiesce(f, &testutil.RecLogger{})
	if strings.Join(f.Stopped, ",") != "atom-dns.service,atom-sing-box.service,atom-mihomo.service,atom-sing-box-ref1nd.service" {
		t.Errorf("%v", f.Stopped)
	}
}

func TestReconfigureRollbackRestoresRedirectsOfANewInterface(t *testing.T) {
	dir := t.TempDir()
	oldF, newF := filepath.Join(dir, "eth0"), filepath.Join(dir, "eth1")
	os.WriteFile(oldF, []byte("0"), 0o644)
	os.WriteFile(newF, []byte("0"), 0o644)
	// the old state had the reply option on eth0; the new one moved it to eth1, whose value was 1
	rc := &ReconfigureRun{OldSt: platform.InstallState{Topology: "bypass", ReplyVia: "10.0.0.1"}, OldCh: platform.Changes{Reply: true, RedirectsBefore: map[string]string{oldF: "1"}}}
	newCh := &platform.Changes{Reply: true, RedirectsBefore: map[string]string{newF: "1"}}
	rc.UndoAdditions(newCh, &testutil.RecLogger{})
	if got, _ := os.ReadFile(newF); string(got) != "1" {
		t.Errorf("eth1 is %q, want its old value 1", got)
	}
	if got, _ := os.ReadFile(oldF); string(got) != "0" {
		t.Errorf("eth0 belongs to the old state (its start turns it off): %q", got)
	}
}

func TestFinalizeFailureKeepsAnExistingDataMarker(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a directory the process cannot write")
	}
	ins := &Installer{Paths: platform.Paths{Root: t.TempDir()}, Version: "0.1.1"}
	platform.WriteJSON(ins.Paths.State(), &platform.InstallState{Version: "0.1.0", Complete: true})
	platform.WriteJSON(platform.DataMarker(ins.Paths), map[string]string{"version": "0.1.0"})
	os.Chmod(filepath.Dir(ins.Paths.State()), 0o555) // the state cannot be written
	defer os.Chmod(filepath.Dir(ins.Paths.State()), 0o755)
	if err := ins.finalize(); err == nil {
		t.Fatal("the state write must fail")
	}
	if !platform.HasData(ins.Paths) {
		t.Error("the marker of the data a reconfigure found must stay")
	}
}

func TestValidateBackend(t *testing.T) {
	ifs := []platform.Iface{{Name: "eth0"}}
	free := func(int) string { return "" }
	base := Config{Topology: "bypass", LAN: []string{"eth0"}, PanelPort: 80, Domestic: DefaultDomestic, Foreign: DefaultForeign, FakeIPRange: DefaultFakeIP, MixedPort: 7890}
	for _, tc := range []struct {
		backend, sub, field string
		keep                bool
	}{
		{"", "", "backend", false},
		{"clash", "", "backend", false},
		{"sing-box", "", "", false},
		{"mihomo", "", "", false},
		{"mihomo", "https://example.com/sub?token=x", "", false},
		{"mihomo", "ftp://example.com/sub", "subscription_url", false},
		{"mihomo", "not a url", "subscription_url", false},
		{"sing-box", "https://example.com/sub", "subscription_url", false},
		{"", "", "", true}, // data of an earlier installation: the saved choice stays
	} {
		c := base
		c.Backend, c.SubscriptionURL, c.KeepData = tc.backend, tc.sub, tc.keep
		errs := c.Validate(ifs, 9996, free)
		got := ""
		if len(errs) > 0 {
			got = errs[0].Field
		}
		if len(errs) > 1 || got != tc.field {
			t.Errorf("%+v: %+v, want %q", tc, errs, tc.field)
		}
	}
}

func TestInitialProxyState(t *testing.T) {
	root := t.TempDir()
	p := platform.Paths{Root: root}
	cfg := Config{Backend: "mihomo", FakeIPRange: " 28.0.0.0/8 ", MixedPort: 7891}
	if err := WriteInitialProxyState(p, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(p.Data(), "webinfo", "atom_proxy.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Groups   []struct{ ID, Name string }
		Final    struct{ Selected string }
		Settings struct {
			Backend     string
			FakeIPRange string `json:"fakeip_range"`
			MixedPort   int    `json:"mixed_port"`
		}
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	if st.Settings.Backend != "mihomo" || st.Settings.FakeIPRange != DefaultFakeIP || st.Settings.MixedPort != DefaultMixed ||
		len(st.Groups) != 1 || st.Groups[0].ID != defaultGroup || st.Final.Selected != defaultGroup {
		t.Fatalf("unexpected state: %s", data)
	}
	// The installer's own reading of the selected kernel agrees.
	if backend, _, _ := p.ProxyService(); backend != "mihomo" {
		t.Fatalf("proxyService backend = %q", backend)
	}
}

func TestResetPackageComesFromTheInstalledVersion(t *testing.T) {
	p := platform.Paths{Root: filepath.Join(t.TempDir(), "atom")}
	if _, err := PrepareResetPackage(p, "1.2.3"); err == nil || !strings.Contains(err.Error(), "安装包副本") {
		t.Fatalf("without share/ the reset cannot start: %v", err)
	}
	ins := &Installer{Paths: p, PkgDir: testutil.ShippedPackage(t, "1.2.3"), Version: "1.2.3"}
	if err := ins.KeepShipped(); err != nil {
		t.Fatal(err)
	}
	// a second copy replaces the first (an upgrade)
	if err := ins.KeepShipped(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"atom-installer", "atomdns", "sing-box"} {
		if err := platform.WriteFileAtomic(p.Bin(name), []byte(name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := PrepareResetPackage(p, "1.2.4"); err == nil {
		t.Fatal("a copy of another version must not be used")
	}
	pkg, err := PrepareResetPackage(p, "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if !p.ManagedPackage(pkg) || !strings.HasPrefix(filepath.Base(pkg), "pkg.reset-") {
		t.Fatalf("the wizard removes only packages it manages: %s", pkg)
	}
	for path, want := range map[string]string{
		"bin/atomdns": "atomdns", "bin/atom-installer": "atom-installer", "atom-webui.tar.gz": "webui",
		"config/sub_config/atom_rules.yaml": "rules: []\n",
	} {
		if got, err := os.ReadFile(filepath.Join(pkg, path)); err != nil || string(got) != want {
			t.Errorf("%s: %q %v", path, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(pkg, "bin", "mihomo")); !os.IsNotExist(err) {
		t.Errorf("mihomo is optional: %v", err)
	}
	reloaded, err := NewInstaller(platform.DefaultPaths(), pkg)
	if err != nil || reloaded.Version != "1.2.3" {
		t.Fatalf("the package names its version: %+v %v", reloaded, err)
	}
	if !slices.ContainsFunc((&Installer{Paths: p}).BackupItems(), func(it BackupItem) bool { return it.path == p.Shipped() && it.exact }) {
		t.Error("a restored backup must bring back the copy of its own version")
	}
}

func TestUninstallForResetKeepsThePackageBackupsAndWizard(t *testing.T) {
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
	testutil.FakeSystemctl(t, "")
	if err := platform.WriteJSON(p.State(), &platform.InstallState{Version: "1.2.3", Complete: true}); err != nil {
		t.Fatal(err)
	}
	// a service that cannot be started again stays recorded, and so do the packages atom brought
	if err := platform.SaveChanges(p, &platform.Changes{PkgInstalled: []string{"nftables"},
		DisabledUnits: []platform.UnitState{{Unit: "x-atom-test.service", WasActive: true}}}); err != nil {
		t.Fatal(err)
	}
	files := []string{"bin/atomdns", "lib/policy-route.sh", "share/manifest.json", "data/webinfo/atom_proxy.json",
		"run/maintenance-job.json", "run/installer.json", "pkg.reset-1/bin/atomdns", "backup/reset-1/data/x",
		"backup/1.2.2-20260101-000000/bin/atomdns"}
	for _, f := range files {
		if err := platform.WriteFileAtomic(filepath.Join(p.Root, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	warning, err := UninstallForReset(p, []string{"pkg.reset-1", "backup"}, &testutil.RecLogger{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warning, "x-atom-test.service") {
		t.Errorf("what could not be put back is reported: %q", warning)
	}
	for _, f := range files {
		_, err := os.Stat(filepath.Join(p.Root, f))
		kept := strings.HasPrefix(f, "pkg.reset-1/") || strings.HasPrefix(f, "backup/") || f == "run/installer.json"
		if kept != (err == nil) {
			t.Errorf("%s: kept %v, stat %v", f, kept, err)
		}
	}
	if _, err := os.Stat(p.State()); !os.IsNotExist(err) {
		t.Errorf("install.json goes: the wizard installs a new machine: %v", err)
	}
	ch, err := platform.LoadChanges(p)
	if err != nil || !slices.Equal(ch.PkgInstalled, []string{"nftables"}) || len(ch.DisabledUnits) != 1 {
		t.Fatalf("the next installation takes over what was not put back: %+v %v", ch, err)
	}
}

func TestResetBackupIsNeverPruned(t *testing.T) {
	p := platform.Paths{Root: t.TempDir()}
	platform.WriteJSON(p.State(), &platform.InstallState{Version: "1.2.3"})
	platform.WriteFileAtomic(filepath.Join(p.Data(), "webinfo", "atom_auth.json"), []byte(`{"username":"a"}`), 0o600)
	backup, err := BackupForReset(p, &testutil.RecLogger{})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"data/webinfo/atom_auth.json", "etc/install.json"} {
		if _, err := os.Stat(filepath.Join(backup, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	if info, err := os.Stat(filepath.Join(backup, "data", "webinfo", "atom_auth.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the login stays private: %v %v", info, err)
	}
	PruneBackups(p.Backup(), 0)
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("the reset backup is the only copy of the old data: %v", err)
	}

	previous := Config{Topology: "gateway", LAN: []string{"eth1"}, WAN: "eth0", PanelPort: 8080}
	platform.SaveChanges(p, &platform.Changes{ResolvedDropIn: true, DisabledUnits: []platform.UnitState{{Unit: "dnsmasq.service"}}})
	plan, err := PlanReset(p, previous, backup)
	if err != nil {
		t.Fatal(err)
	}
	c := plan.Cfg
	if c.Topology != "gateway" || c.WAN != "eth0" || c.PanelPort != 8080 || c.Backend != "sing-box" ||
		c.Domestic != DefaultDomestic || c.FakeIPRange != DefaultFakeIP || c.MixedPort != DefaultMixed {
		t.Errorf("the previous network with default settings: %+v", c)
	}
	if c.PanelAuth != filepath.Join(backup, "data", "webinfo", "atom_auth.json") {
		t.Errorf("the panel login is taken over: %q", c.PanelAuth)
	}
	if !plan.FreeResolved || !slices.Equal(plan.FreeUnits, []string{"dnsmasq.service"}) {
		t.Errorf("port 53 is freed from the same services: %+v", plan)
	}
}

func TestHelperSleep(t *testing.T) {
	if os.Getenv("ATOM_HELPER_SLEEP") != "1" {
		return
	}
	fmt.Println("ready")
	time.Sleep(time.Minute)
}

// A program of atom still running (the service manager lost track of it) stops the reset as well.
func TestResetStopsWhileAProgramOfAtomRuns(t *testing.T) {
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
	testutil.InstalledWithServices(t, p)
	testutil.ShortStopWait(t)
	testutil.FakeSystemctl(t, "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := platform.WriteFileAtomic(p.Bin("atomdns"), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(p.Bin("atomdns"), "-test.run=^TestHelperSleep$")
	cmd.Env = append(os.Environ(), "ATOM_HELPER_SLEEP=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	var buf [16]byte
	if _, err := stdout.Read(buf[:]); err != nil {
		t.Fatalf("helper did not start: %v", err)
	}
	_, err = UninstallForReset(p, []string{"backup"}, &testutil.RecLogger{})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("atomdns（进程 %d）", cmd.Process.Pid)) {
		t.Fatalf("the process is named: %v", err)
	}
	if !platform.HasData(p) || !platform.FileExists(p.State()) {
		t.Fatal("nothing is deleted while it runs")
	}
	cmd.Process.Kill()
	cmd.Wait()
	if _, err := UninstallForReset(p, []string{"backup"}, &testutil.RecLogger{}); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPurged(p); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir()) // no systemctl that answers
	if err := CheckStopped(context.Background(), p); err == nil {
		t.Error("a service manager that does not answer is not an answer")
	}
}

// OpenRC: a stop that fails, or a service that is still starting, stops the reset; stopped (3) or crashed (32,
// the daemon is gone) lets it go on. A service manager that cannot be asked is never taken for "stopped".
func TestResetChecksOpenRCServicesStopped(t *testing.T) {
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir(), OpenRC: true}
	for _, u := range AtomServices {
		if err := platform.WriteFileAtomic(p.UnitFile(u), []byte("#!/sbin/openrc-run\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	testutil.ShortStopWait(t)
	stub := testutil.FakeCommands(t, map[string]string{
		"rc-service": `case "$2" in
stop) [ -e "$D/stop-fails" ] && exit 1;;
status) [ "$1" = atom-dns ] && exit "$(cat "$D/dns-status")"; exit 3;;
esac`,
		"rc-update": "",
	})
	set := func(name, v string) { os.WriteFile(filepath.Join(stub, name), []byte(v), 0o644) }
	set("stop-fails", "")
	set("dns-status", "0")
	if err := StopForReset(p, &testutil.RecLogger{}); err == nil || !strings.Contains(err.Error(), "停止失败") {
		t.Fatalf("a failed stop: %v", err)
	}
	os.Remove(filepath.Join(stub, "stop-fails"))
	for status, stopped := range map[string]bool{"0": false, "8": false, "4": false, "3": true, "32": true} {
		set("dns-status", status)
		if err := StopForReset(p, &testutil.RecLogger{}); (err == nil) != stopped {
			t.Errorf("status %s: %v", status, err)
		}
	}
	t.Setenv("PATH", t.TempDir()) // no rc-service at all
	if err := CheckStopped(context.Background(), p); err == nil {
		t.Error("a service manager that does not answer is not an answer")
	}
}

// Review finding (round 2): a service file that could not be removed keeps the install record, and a retry
// removes the service files whatever the records say (as on a machine where an earlier build lost them).
func TestResetRetryRemovesTheServiceFilesLeftBehind(t *testing.T) {
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
	testutil.InstalledWithServices(t, p)
	testutil.FakeSystemctl(t, "")
	// an obstacle that also holds for root: a non-empty directory where the file is
	os.Remove(p.DNSUnit())
	if err := platform.WriteFileAtomic(filepath.Join(p.DNSUnit(), "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := UninstallForReset(p, []string{"backup"}, &testutil.RecLogger{}); err == nil || !strings.Contains(err.Error(), "删除服务文件") {
		t.Fatalf("a service file that cannot be removed: %v", err)
	}
	if !platform.FileExists(p.State()) || !platform.HasData(p) {
		t.Fatal("the install record and the data stay for the retry")
	}
	// the obstacle goes; the file is still there, and install.json is gone as an earlier build left it
	os.RemoveAll(p.DNSUnit())
	platform.WriteFileAtomic(p.DNSUnit(), []byte("[Service]\n"), 0o644)
	os.Remove(p.State())
	if _, err := UninstallForReset(p, []string{"backup"}, &testutil.RecLogger{}); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPurged(p); err != nil {
		t.Fatalf("the retry reaches ready: %v", err)
	}
}

// etc/ (install.json, changes.json) is removed last: a removal that fails on the way keeps the records.
func TestResetKeepsTheRecordsUntilTheRestIsGone(t *testing.T) {
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
	testutil.InstalledWithServices(t, p)
	testutil.FakeSystemctl(t, "")
	// share/ (after etc/ by name) cannot be removed: a directory the test cannot write into
	if err := platform.WriteFileAtomic(filepath.Join(p.Shipped(), "sub", "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		t.Skip("root removes anything")
	}
	os.Chmod(filepath.Join(p.Shipped(), "sub"), 0o555)
	defer os.Chmod(filepath.Join(p.Shipped(), "sub"), 0o755)
	if _, err := UninstallForReset(p, []string{"backup"}, &testutil.RecLogger{}); err == nil {
		t.Fatal("share/ was not removed")
	}
	if !platform.FileExists(p.State()) || !platform.FileExists(p.Changes()) {
		t.Fatal("the records stay while share/ is there")
	}
}

// Review finding (round 3, P1): a service whose script is there but that is not in the default runlevel (Alpine:
// atom-mihomo) is disabled already; `rc-update del` would fail for it and stop the reset in reset_failed.
func TestResetOpenRCServiceOutsideTheRunlevel(t *testing.T) {
	p, stub := testutil.OpenRCMachine(t, platform.MaintenanceUnitName, platform.DNSUnitName, platform.SingBoxUnitName)
	if _, err := UninstallForReset(p, []string{"backup"}, &testutil.RecLogger{}); err != nil {
		t.Fatalf("a service outside the runlevel is no reason to stop: %v", err)
	}
	if err := VerifyPurged(p); err != nil {
		t.Fatal(err)
	}
	if n := testutil.Calls(stub, "rc-update del atom-mihomo default"); n != 0 {
		t.Errorf("rc-update del for a service outside the runlevel: %d", n)
	}
	if left, _ := os.ReadDir(filepath.Join(platform.RunlevelsDir, "default")); len(left) != 0 {
		t.Errorf("the others leave the runlevel: %v", left)
	}
}

// Review finding (round 3, P1): stopping and disabling can be repeated. A retry finds the services stopped and out
// of the runlevel (an older openrc-run even fails the stop of a stopped service): that passes.
func TestResetOpenRCStopCanBeRepeated(t *testing.T) {
	p, stub := testutil.OpenRCMachine(t, AtomServices...)
	os.WriteFile(filepath.Join(stub, "old-openrc"), nil, 0o644)
	testutil.ShortStopWait(t)
	if err := StopForReset(p, &testutil.RecLogger{}); err != nil {
		t.Fatal(err)
	}
	if err := StopForReset(p, &testutil.RecLogger{}); err != nil {
		t.Fatalf("the retry of a reset whose services are stopped and disabled: %v", err)
	}
	// a stop that fails while the service still runs stays an error
	os.WriteFile(filepath.Join(stub, "status-atom-dns"), []byte("0"), 0o644) // its stop still says "already stopped"
	if err := StopForReset(p, &testutil.RecLogger{}); err == nil || !strings.Contains(err.Error(), "停止失败") {
		t.Errorf("a failed stop of a service that runs: %v", err)
	}
}

// Review finding (round 3, P1): the cleanup after stopForReset only removes the service files; it does not stop
// or disable again (the second `rc-update del` of the maintenance service failed).
func TestResetStopsAndDisablesEachServiceOnce(t *testing.T) {
	p, stub := testutil.OpenRCMachine(t, AtomServices...)
	if _, err := UninstallForReset(p, []string{"backup"}, &testutil.RecLogger{}); err != nil {
		t.Fatal(err)
	}
	for _, n := range AtomServices {
		for _, line := range []string{"rc-service " + platform.RcName(n) + " stop", "rc-update del " + platform.RcName(n) + " default"} {
			if got := testutil.Calls(stub, line); got != 1 {
				t.Errorf("OpenRC %q: %d calls", line, got)
			}
		}
	}

	p = platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
	testutil.InstalledWithServices(t, p)
	stub = testutil.FakeSystemctl(t, "")
	if _, err := UninstallForReset(p, []string{"backup"}, &testutil.RecLogger{}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(stub, "calls"))
	for _, n := range []string{platform.MaintenanceUnitName, platform.DNSUnitName, platform.SingBoxUnitName} {
		got := 0
		for _, l := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(l, "systemctl disable --now") && slices.Contains(strings.Fields(l), n) {
				got++
			}
		}
		if got != 1 {
			t.Errorf("systemd %s: disabled %d times", n, got)
		}
	}
}

// Review finding (round 3, P2): the time limit holds the status queries too: a service manager that answers
// slowly ends the wait at its deadline (an error, never "stopped"), and so does the check before ready.
func TestStatusQueriesKeepTheDeadline(t *testing.T) {
	const limit = time.Second // 4 queries of 400ms took 1.6s before; one query here takes 1.5s
	check := func(name string, f func() error) {
		t.Helper()
		start := time.Now()
		err := f()
		if took := time.Since(start); took > limit {
			t.Errorf("%s: %v past a deadline of 100ms", name, took)
		}
		if err == nil {
			t.Errorf("%s: a service manager that does not answer in time is not an answer", name)
		}
	}

	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
	testutil.InstalledWithServices(t, p)
	platform.WriteFileAtomic(p.MihomoUnit(), []byte("[Service]\n"), 0o644)
	stub := testutil.FakeSystemctl(t, strings.Join(platform.SysdNames(AtomServices), "\n"))
	os.WriteFile(filepath.Join(stub, "slow"), []byte("1.5"), 0o644)
	testutil.SetStopWait(t, 100*time.Millisecond)
	check("systemd stopForReset", func() error { return StopForReset(p, &testutil.RecLogger{}) })
	check("systemd verifyPurged", func() error { return VerifyPurged(platform.Paths{Root: t.TempDir()}) })

	p, stub = testutil.OpenRCMachine(t, AtomServices...)
	for _, n := range AtomServices {
		os.WriteFile(filepath.Join(stub, "status-"+platform.RcName(n)), []byte("0"), 0o644)
	}
	os.WriteFile(filepath.Join(stub, "slow"), []byte("1.5"), 0o644)
	check("OpenRC stopForReset", func() error { return StopForReset(p, &testutil.RecLogger{}) })
	check("OpenRC verifyPurged", func() error { return VerifyPurged(platform.Paths{Root: t.TempDir(), OpenRC: true}) })
}

// Review finding (round 4, P3): on a retry whose service files are gone, the status queries of those services
// share one deadline instead of one each.
func TestStopForResetProbesShareTheDeadline(t *testing.T) {
	p := platform.Paths{Root: t.TempDir(), UnitDir: t.TempDir()}
	stub := testutil.FakeSystemctl(t, "")
	os.WriteFile(filepath.Join(stub, "slow"), []byte("1"), 0o644)
	testutil.SetStopWait(t, 100*time.Millisecond)
	start := time.Now()
	err := StopForReset(p, &testutil.RecLogger{})
	// one query may run past the deadline by queryCmd's WaitDelay (200ms); four of them, one each, took 1.2s
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("%d queries of missing services took %v with a deadline of 100ms", len(AtomServices), took)
	}
	if err == nil {
		t.Error("a service manager that does not answer in time is not an answer")
	}
}
