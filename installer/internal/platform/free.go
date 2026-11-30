package platform

import (
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	resolvedDropIn     = "/etc/systemd/resolved.conf.d/atom.conf"
	resolvedMark       = "# written by atom-installer"
	resolvedUpstreams  = "/run/systemd/resolve/resolv.conf"
	resolvedStubTarget = "stub-resolv.conf"
)

// freeResolvedStub turns off the DNS stub listener of systemd-resolved (127.0.0.53 and 127.0.0.54 port 53)
// and points /etc/resolv.conf at the real upstream servers, so this machine can still resolve names. What will
// be changed is recorded before it is changed; a failure part way puts things back.
func FreeResolvedStub(p Paths, log Logger) error {
	if data, err := os.ReadFile(resolvedDropIn); err == nil && !strings.HasPrefix(string(data), resolvedMark) {
		return fmt.Errorf("%s 已经存在，不是安装器写的；请手动处理 systemd-resolved", resolvedDropIn)
	}
	ch, err := LoadChanges(p)
	if err != nil {
		return err
	}
	if target, err := os.Readlink("/etc/resolv.conf"); err == nil && strings.Contains(target, resolvedStubTarget) && ch.ResolvConfLink == "" {
		ch.ResolvConfLink = target
	}
	ch.ResolvedDropIn = true
	if err := SaveChanges(p, ch); err != nil {
		return err
	}
	err = func() error {
		if err := os.MkdirAll(filepath.Dir(resolvedDropIn), 0o755); err != nil {
			return err
		}
		if err := WriteFileAtomic(resolvedDropIn, []byte(resolvedMark+"\n[Resolve]\nDNSStubListener=no\n"), 0o644); err != nil {
			return err
		}
		if ch.ResolvConfLink != "" {
			if err := ReplaceSymlink("/etc/resolv.conf", resolvedUpstreams); err != nil {
				return err
			}
		}
		return RunCmd(log, 30*time.Second, "systemctl", "restart", "systemd-resolved.service")
	}()
	if err != nil {
		log.Logf("没有做成，撤回：%v", err)
		if rerr := RestoreResolved(p, ch, log); rerr != nil {
			log.Logf("撤回时也出错：%v", rerr)
		}
		_ = SaveChanges(p, ch)
	}
	return err
}

func ReplaceSymlink(link, target string) error {
	tmp := link + ".atom-new"
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// restoreResolved undoes freeResolvedStub. The record in ch is cleared only for what was put back.
func RestoreResolved(p Paths, ch *Changes, log Logger) error {
	if !ch.ResolvedDropIn {
		return nil
	}
	if data, err := os.ReadFile(resolvedDropIn); err == nil && strings.HasPrefix(string(data), resolvedMark) {
		if err := os.Remove(resolvedDropIn); err != nil && !os.IsNotExist(err) {
			return err
		}
		os.Remove(filepath.Dir(resolvedDropIn)) // only if empty
	}
	if ch.ResolvConfLink != "" {
		if err := ReplaceSymlink("/etc/resolv.conf", ch.ResolvConfLink); err != nil {
			return err
		}
		ch.ResolvConfLink = ""
	}
	if err := RunCmd(log, 30*time.Second, "systemctl", "restart", "systemd-resolved.service"); err != nil {
		return err
	}
	ch.ResolvedDropIn = false
	return nil
}

// freeUnit stops and disables a systemd service that holds a port; how it was is recorded first.
func FreeUnit(p Paths, unit string, log Logger) error {
	if IsOurUnit(unit) || !strings.HasSuffix(unit, ".service") || strings.ContainsAny(unit, " /") {
		return fmt.Errorf("不能停用 %q", unit)
	}
	sd := SystemdInit{}
	ch, err := LoadChanges(p)
	if err != nil {
		return err
	}
	known := false
	for _, u := range ch.DisabledUnits {
		known = known || u.Unit == unit
	}
	enabled := sd.IsEnabled(unit)
	if !known {
		ch.DisabledUnits = append(ch.DisabledUnits, UnitState{Unit: unit, WasEnabled: enabled, WasActive: sd.IsActive(unit) == "active"})
		if err := SaveChanges(p, ch); err != nil {
			return err
		}
	}
	if enabled {
		return sd.DisableNow(log, unit)
	}
	return sd.Stop(log, unit)
}

// restoreUnit puts a service back as it was: enabled or not, started or not (OpenRC: in each runlevel it was in).
func RestoreUnit(p Paths, u UnitState, log Logger) error {
	if u.OpenRC {
		for _, l := range u.Runlevels {
			if err := RunCmd(log, 30*time.Second, "rc-update", "add", u.Unit, l); err != nil {
				return err
			}
		}
		if u.WasActive {
			return OpenRCInit{}.Start(log, u.Unit)
		}
		return nil
	}
	sd := SystemdInit{}
	if u.WasEnabled {
		if err := sd.Enable(log, u.Unit); err != nil {
			return err
		}
	}
	if u.WasActive {
		return sd.Start(log, u.Unit)
	}
	return nil
}

var (
	ResolvConfPath = "/etc/resolv.conf"
	RunlevelsDir   = "/etc/runlevels"
)

// loopbackOnly: resolv.conf names at least one server and all of them are on this machine, so names stop
// resolving once the service that holds port 53 is stopped.
func LoopbackOnly(text string) bool {
	n := 0
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		ip := net.ParseIP(strings.SplitN(f[1], "%", 2)[0])
		if ip == nil || !ip.IsLoopback() {
			return false
		}
		n++
	}
	return n > 0
}

// runlevelsOf is the runlevels (directories of dir) that hold the OpenRC service svc.
func RunlevelsOf(dir, svc string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if _, err := os.Lstat(filepath.Join(dir, e.Name(), svc)); err == nil {
			out = append(out, e.Name())
		}
	}
	return out
}

// defaultGateway is the gateway of the default route with the lowest metric in `ip -4 route show default`
// (no metric is 0); the first of equals.
func DefaultGateway(text string) (string, error) {
	best, bestMetric := "", -1
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[0] != "default" {
			continue
		}
		via, metric := "", 0
		for i := 1; i+1 < len(f); i++ {
			switch f[i] {
			case "via":
				via = f[i+1]
			case "metric":
				metric, _ = strconv.Atoi(f[i+1])
			}
		}
		if ip := net.ParseIP(via); ip == nil || ip.To4() == nil {
			continue
		}
		if bestMetric < 0 || metric < bestMetric {
			best, bestMetric = via, metric
		}
	}
	if best == "" {
		return "", fmt.Errorf("找不到默认网关可以改成")
	}
	return best, nil
}

// probeDNS sends the server (host:port) a query for a common name and wants an answer to it (not the hosts file,
// which a resolver library would read first). A variable for the tests.
var ProbeDNS = func(server string) error {
	var id [2]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	q := []byte{id[0], id[1], 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, label := range strings.Split("www.baidu.com", ".") {
		q = append(q, byte(len(label)))
		q = append(q, label...)
	}
	q = append(q, 0, 0, 1, 0, 1) // A, IN
	conn, err := net.DialTimeout("udp", server, 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(q); err != nil {
		return err
	}
	buf := make([]byte, 1500)
	n, err := conn.Read(buf)
	if err != nil {
		return err
	}
	if n < 12 || buf[0] != id[0] || buf[1] != id[1] || buf[2]&0x80 == 0 {
		return fmt.Errorf("不是 DNS 应答")
	}
	if rcode := buf[3] & 0x0f; rcode != 0 || buf[6] == 0 && buf[7] == 0 {
		return fmt.Errorf("应答没有记录（rcode %d）", rcode)
	}
	return nil
}

// freeOpenRCService stops an OpenRC service that holds a port and takes it out of its runlevels; how it was is
// recorded first. When resolv.conf only names this machine, the dependencies are installed first (while names
// still resolve) and resolv.conf then points at the default gateway; its content is saved for the uninstall.
func FreeOpenRCService(p Paths, svc string, log Logger) error {
	if IsOurUnit(svc) || svc == "" || strings.ContainsAny(svc, " /") {
		return fmt.Errorf("不能停用 %q", svc)
	}
	conf, _ := os.ReadFile(ResolvConfPath)
	lo := LoopbackOnly(string(conf))
	link, _ := os.Readlink(ResolvConfPath) // resolv.conf may be a link (to /run/resolvconf/resolv.conf, say)
	var gw string
	if lo {
		out, _ := QuietCmd("ip", "-4", "route", "show", "default")
		var err error
		if gw, err = DefaultGateway(out); err != nil {
			return fmt.Errorf("/etc/resolv.conf 只指向本机，但%v", err)
		}
		// nothing is stopped or changed unless the gateway really answers DNS
		if err := ProbeDNS(gw + ":53"); err != nil {
			return fmt.Errorf("默认网关 %s 不能解析域名（%v），不停用 %s", gw, err, svc)
		}
		if err := EnsureDeps(p, false, log); err != nil {
			return err
		}
	}
	ch, err := LoadChanges(p)
	if err != nil {
		return err
	}
	known := false
	for _, u := range ch.DisabledUnits {
		known = known || u.Unit == svc
	}
	init := OpenRCInit{}
	levels := RunlevelsOf(RunlevelsDir, svc)
	if !known {
		ch.DisabledUnits = append(ch.DisabledUnits, UnitState{Unit: svc, OpenRC: true, Runlevels: levels, WasEnabled: len(levels) > 0, WasActive: init.IsActive(svc) == "active"})
	}
	if lo && !ch.ResolvConfSaved {
		if err := WriteFileAtomic(p.Etc("resolv.conf.orig"), conf, 0o644); err != nil {
			return err
		}
		ch.ResolvConfSaved = true
		ch.ResolvConfSavedLink = link
	}
	if err := SaveChanges(p, ch); err != nil {
		return err
	}
	if err := init.Stop(log, svc); err != nil {
		return err
	}
	for _, l := range levels {
		if err := RunCmd(log, 30*time.Second, "rc-update", "del", svc, l); err != nil {
			return err
		}
	}
	if lo {
		return WriteFileAtomic(ResolvConfPath, []byte("nameserver "+gw+"\n"), 0o644)
	}
	return nil
}

// restoreResolvConf puts back the resolv.conf that freeOpenRCService replaced.
func RestoreResolvConf(p Paths, ch *Changes, log Logger) error {
	if !ch.ResolvConfSaved {
		return nil
	}
	if ch.ResolvConfSavedLink != "" { // it was a link: the link comes back, not a copy of what it led to
		if err := ReplaceSymlink(ResolvConfPath, ch.ResolvConfSavedLink); err != nil {
			return err
		}
	} else {
		data, err := os.ReadFile(p.Etc("resolv.conf.orig"))
		if err != nil {
			return err
		}
		if err := WriteFileAtomic(ResolvConfPath, data, 0o644); err != nil {
			return err
		}
	}
	os.Remove(p.Etc("resolv.conf.orig"))
	ch.ResolvConfSaved, ch.ResolvConfSavedLink = false, ""
	log.Logf("已还原 /etc/resolv.conf")
	return nil
}
