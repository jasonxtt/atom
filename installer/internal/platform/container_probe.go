package platform

// The environment step of the wizard in the container (docs/container.md 6.2): instead of the system and port 53
// checks, what the network rules need is tried: NET_ADMIN, a temporary nft table with the redirect, tproxy and fib
// statements, an ip rule, and the network interfaces.

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// probeCheck is one line of the environment step.
type ProbeCheck struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}

type ContainerProbe struct {
	Checks   []ProbeCheck `json:"checks"`
	Problems []string     `json:"problems"` // the reasons of the checks that failed
	NICs     int          `json:"nics"`     // network interfaces other than lo
}

// ProbeEnv is what the probe touches; the tests replace it.
type ProbeEnv struct {
	CapEff func() (string, error)                                   // the CapEff line of /proc/self/status
	Run    func(stdin, name string, args ...string) (string, error) // the output includes stderr
	Nics   func() (total, withIPv4 int)
	NftBin func() string // optional in tests; defaults to LookPathOr("nft", "/usr/sbin/nft")
}

func RealProbeEnv() ProbeEnv {
	return ProbeEnv{
		CapEff: func() (string, error) {
			data, err := os.ReadFile("/proc/self/status")
			if err != nil {
				return "", err
			}
			for _, l := range strings.Split(string(data), "\n") {
				if v, ok := strings.CutPrefix(l, "CapEff:"); ok {
					return strings.TrimSpace(v), nil
				}
			}
			return "", fmt.Errorf("no CapEff in /proc/self/status")
		},
		Run: func(stdin, name string, args ...string) (string, error) {
			ctx := time.After(15 * time.Second)
			cmd := exec.Command(name, args...)
			if stdin != "" {
				cmd.Stdin = strings.NewReader(stdin)
			}
			type res struct {
				out []byte
				err error
			}
			ch := make(chan res, 1)
			go func() { out, err := cmd.CombinedOutput(); ch <- res{out, err} }()
			select {
			case r := <-ch:
				return strings.TrimSpace(string(r.out)), r.err
			case <-ctx:
				if cmd.Process != nil {
					cmd.Process.Kill()
				}
				return "", fmt.Errorf("没有在 15 秒内完成")
			}
		},
		Nics: func() (int, int) {
			all, _ := net.Interfaces()
			total := 0
			for _, i := range all {
				if i.Flags&net.FlagLoopback == 0 {
					total++
				}
			}
			return total, len(ListInterfaces())
		},
	}
}

const capNetAdmin = 12

// hasCap reads a CapEff value (hex) for the capability bit.
func HasCap(capEff string, bit uint) bool {
	v, err := strconv.ParseUint(strings.TrimSpace(capEff), 16, 64)
	return err == nil && v&(1<<bit) != 0
}

// the probe table: its name is not atom's, and it is only ever checked, never loaded
const probeTable = "atom_probe"

// probeIface is an interface name nothing has: the probe's rules begin with `iifname`, so that no packet could match
// them even if they were loaded (the wizard of a reconfigure runs beside live traffic).
const probeIface = "atom-probe0"

func ProbeNft(chain, rule string) string {
	return fmt.Sprintf("table inet %[1]s\ndelete table inet %[1]s\ntable inet %[1]s {\n\tchain p {\n\t\t%[2]s\n\t\tiifname %[4]q %[3]s\n\t}\n}\n", probeTable, chain, rule, probeIface)
}

// the three statements the atom table uses, each in a chain of the kind it is used in
var probeStatements = []struct{ what, module, script string }{
	{"redirect", "nft_redir", ProbeNft("type nat hook prerouting priority dstnat; policy accept;", "meta nfproto ipv4 meta l4proto tcp redirect to :7892")},
	{"tproxy", "nft_tproxy", ProbeNft("type filter hook prerouting priority mangle; policy accept;", "meta nfproto ipv4 meta l4proto udp tproxy ip to :7893 meta mark set "+Fwmark+" accept")},
	{"fib", "nft_fib", ProbeNft("type filter hook prerouting priority mangle; policy accept;", "fib daddr type { local, broadcast, multicast } return")},
}

var probeGatewayStatement = struct{ what, module, script string }{
	"masquerade", "nft_masq",
	fmt.Sprintf("table ip %[1]s\ndelete table ip %[1]s\ntable ip %[1]s {\n\tchain p {\n\t\ttype nat hook postrouting priority srcnat; policy accept;\n\t\tiifname %[2]q oifname %[2]q masquerade\n\t}\n}\n", probeTable+"_nat", probeIface),
}

// firstLine is the first line of an error output, without the "Error: " the tools put in front.
func FirstLine(out string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	line = strings.TrimPrefix(line, "Error: ")
	if len(line) > 120 {
		line = line[:120]
	}
	return line
}

func (e ProbeEnv) probeNftTable() []string {
	return e.ProbeNftStatements(false, true)
}

func (e ProbeEnv) ProbeNftStatements(gateway, requireBin bool) (reasons []string) {
	nft := ""
	if e.NftBin != nil {
		nft = e.NftBin()
	} else {
		nft = LookPathOr("nft", "/usr/sbin/nft")
	}
	if nft == "" {
		if requireBin {
			return []string{"没有 nft 命令"}
		}
		return nil
	}
	if _, err := os.Stat(nft); err != nil {
		if requireBin {
			return []string{"没有 nft 命令"}
		}
		return nil
	}
	stmts := probeStatements
	if gateway {
		stmts = append(append([]struct{ what, module, script string }{}, stmts...), probeGatewayStatement)
	}
	for _, st := range stmts {
		// -c: the kernel checks the batch and drops it (nothing is loaded, nothing to delete again)
		out, err := e.Run(st.script, nft, "-c", "-f", "-")
		if err == nil {
			continue
		}
		var reason string
		switch {
		case strings.Contains(out, "not permitted"):
			reason = "缺少 NET_ADMIN"
		case strings.Contains(out, "not supported") || strings.Contains(out, "No such file") || strings.Contains(out, "Operation not supported"):
			reason = "内核缺少 " + st.module
		default:
			reason = fmt.Sprintf("nft %s 加载失败：%s", st.what, FirstLine(out))
		}
		if !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	return reasons
}

func (e ProbeEnv) probeIPRule() string {
	ip := LookPathOr("ip", "/usr/sbin/ip")
	if _, err := os.Stat(ip); err != nil {
		return "没有 ip 命令"
	}
	args := []string{"fwmark", "0x2ff", "lookup", "2990", "priority", "9990"}
	if out, err := e.Run("", ip, append([]string{"rule", "add"}, args...)...); err != nil {
		if strings.Contains(out, "not permitted") {
			return "缺少 NET_ADMIN"
		}
		return "不能添加 ip rule：" + FirstLine(out)
	}
	if out, err := e.Run("", ip, append([]string{"rule", "del"}, args...)...); err != nil {
		return "不能删除 ip rule：" + FirstLine(out)
	}
	return ""
}

func (e ProbeEnv) probe() ContainerProbe {
	var p ContainerProbe
	add := func(id, label string, reasons ...string) {
		var rs []string
		for _, r := range reasons {
			if r != "" && !slices.Contains(rs, r) {
				rs = append(rs, r)
			}
		}
		c := ProbeCheck{ID: id, Label: label, OK: len(rs) == 0, Reason: strings.Join(rs, "；")}
		p.Checks = append(p.Checks, c)
		for _, r := range rs {
			if !slices.Contains(p.Problems, r) {
				p.Problems = append(p.Problems, r)
			}
		}
	}
	capEff, err := e.CapEff()
	switch {
	case err != nil:
		add("cap", "NET_ADMIN", "读不到进程的权限："+err.Error())
	case !HasCap(capEff, capNetAdmin):
		add("cap", "NET_ADMIN", "缺少 NET_ADMIN")
	default:
		add("cap", "NET_ADMIN")
		add("nft", "nft 规则（redirect、tproxy）", e.probeNftTable()...)
		add("rule", "策略路由（ip rule）", e.probeIPRule())
	}
	total, withIP := e.Nics()
	p.NICs = total
	switch {
	case total == 0:
		add("nic", "网卡", "没有网卡")
	case withIP == 0:
		add("nic", "网卡", "网卡没有 IPv4 地址")
	default:
		add("nic", "网卡")
	}
	if p.Checks == nil {
		p.Checks = []ProbeCheck{}
	}
	if p.Problems == nil {
		p.Problems = []string{}
	}
	return p
}

// probeLXC checks the network capabilities needed in an LXC container: NET_ADMIN, ip rule, and nft statements
// (when nft is already installed; otherwise StepDeps installs nftables and StepNetwork checks it).
func (e ProbeEnv) probeLXC() []string {
	capEff, err := e.CapEff()
	if err != nil {
		return []string{"读不到进程的权限：" + err.Error()}
	}
	if !HasCap(capEff, capNetAdmin) {
		return []string{"缺少 NET_ADMIN"}
	}
	var out []string
	for _, r := range append(e.ProbeNftStatements(false, false), e.probeIPRule()) {
		if r != "" && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// ProbeCache keeps the last answer for a few seconds: the page asks for the state often.
type ProbeCache struct {
	mu      sync.Mutex
	Env     ProbeEnv
	at      time.Time
	last    ContainerProbe
	lxcAt   time.Time
	lxcLast []string
}

const probeTTL = 5 * time.Second

func NewProbeCache() *ProbeCache { return &ProbeCache{Env: RealProbeEnv()} }

func (c *ProbeCache) Get(fresh bool) ContainerProbe {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() || fresh || time.Since(c.at) > probeTTL {
		c.last = c.Env.probe()
		c.at = time.Now()
	}
	return c.last
}

func (c *ProbeCache) GetLXC(fresh bool) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lxcAt.IsZero() || fresh || time.Since(c.lxcAt) > probeTTL {
		c.lxcLast = c.Env.probeLXC()
		c.lxcAt = time.Now()
	}
	return append([]string(nil), c.lxcLast...)
}
