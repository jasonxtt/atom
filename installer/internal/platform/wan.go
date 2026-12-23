package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// syncNft takes the FakeIP CIDR and WAN listener ports from the same generated
// config the proxy will load. Keep old WAN ports until a full proxy restart.
func SyncNft(p Paths, starting, loadAtom bool, backend string) error {
	state, err := LoadState(p)
	if err != nil {
		return err
	}
	// DNS startup replaces the base table. Serialize it with sing-box hooks so
	// an older CIDR read by one hook cannot overwrite a newer update by another.
	if err := os.MkdirAll(p.Run(""), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(p.Run("nft.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}

	if backend == "" {
		backend, _, _ = p.ProxyService()
	}
	config, err := ReadProxyNftConfig(p, backend)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var batch strings.Builder
	if loadAtom {
		rules, err := os.ReadFile(p.Etc("atom.nft"))
		if err != nil {
			return err
		}
		batch.Write(rules)
	}
	// sing-box can start before AtomDNS, including during upgrades from a
	// version whose live table has no output set yet.
	batch.WriteString("add table inet atom\nadd set inet atom output_fakeip4 { type ipv4_addr; flags interval; }\n")
	batch.WriteString("add set inet atom quic_fakeip4 { type ipv4_addr; flags interval; }\n")
	batch.WriteString("flush set inet atom output_fakeip4\nflush set inet atom quic_fakeip4\n")
	if err := config.appendFakeIP(&batch, blockQUIC(p)); err != nil {
		return err
	}
	if state.Topology == "gateway" {
		rules, err := os.ReadFile(p.Etc("atom-wan.nft"))
		if err != nil {
			return err
		}
		batch.Write(rules)
		if starting {
			batch.WriteString("flush set inet atom_wan tcp_proxy_ports\nflush set inet atom_wan udp_proxy_ports\n")
		}
		config.appendProxyPorts(&batch)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, state.NftBin, "-f", "-")
	cmd.Stdin = strings.NewReader(batch.String())
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("更新 nftables：%w（%s）", err, strings.TrimSpace(string(output)))
	}
	return nil
}

type ProxyDNS struct {
	Type  string `json:"type"`
	Range string `json:"inet4_range"`
}

type ProxyInbound struct {
	Type string `json:"type"`
	Port uint16 `json:"listen_port"`
}

type ProxyNftConfig struct {
	DNS struct {
		Servers []ProxyDNS `json:"servers"`
	} `json:"dns"`
	Inbounds []ProxyInbound `json:"inbounds"`
}

func ReadProxyNftConfig(p Paths, backend string) (ProxyNftConfig, error) {
	var config ProxyNftConfig
	switch backend {
	case "sing-box", Ref1ndKernel:
		err := ReadJSON(filepath.Join(p.Data(), backend, "config.json"), &config)
		return config, err
	case "mihomo":
		var source struct {
			DNS struct {
				Range string `json:"fake-ip-range"`
			} `json:"dns"`
			MixedPort  uint16 `json:"mixed-port"`
			RedirPort  uint16 `json:"redir-port"`
			TProxyPort uint16 `json:"tproxy-port"`
			Listeners  []struct {
				Type string          `json:"type"`
				Port json.RawMessage `json:"port"`
			} `json:"listeners"`
		}
		if err := ReadJSON(filepath.Join(p.Data(), "mihomo", "config.yaml"), &source); err != nil {
			return config, err
		}
		config.DNS.Servers = []ProxyDNS{{Type: "fakeip", Range: source.DNS.Range}}
		for _, port := range []uint16{source.MixedPort, source.RedirPort, source.TProxyPort} {
			// The generated Mihomo listeners use both TCP and UDP.
			config.Inbounds = append(config.Inbounds, ProxyInbound{Type: "mixed", Port: port})
		}
		for _, l := range source.Listeners {
			for _, port := range parseMihomoPorts(l.Port) {
				config.Inbounds = append(config.Inbounds, ProxyInbound{Type: "mixed", Port: port})
			}
		}
		return config, nil
	default:
		return config, fmt.Errorf("未知代理内核 %q", backend)
	}
}

func parseMihomoPorts(raw json.RawMessage) []uint16 {
	if len(raw) == 0 {
		return nil
	}
	var single uint16
	if err := json.Unmarshal(raw, &single); err == nil {
		if single > 0 {
			return []uint16{single}
		}
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil
	}
	var ports []uint16
	for _, part := range strings.Split(text, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if n, err := strconv.ParseUint(part, 10, 16); err == nil && n > 0 {
			ports = append(ports, uint16(n))
		}
	}
	return ports
}

// blockQUIC is the panel's block_quic setting; the generated proxy configuration does not hold it.
// An unreadable file counts as off (as in ProxyService): this switch must not keep the network down.
func blockQUIC(p Paths) bool {
	var state struct {
		Settings struct {
			BlockQUIC bool `json:"block_quic"`
		} `json:"settings"`
	}
	return ReadJSON(filepath.Join(p.Data(), "webinfo", "atom_proxy.json"), &state) == nil && state.Settings.BlockQUIC
}

func (config ProxyNftConfig) appendFakeIP(batch *strings.Builder, blockQUIC bool) error {
	for _, server := range config.DNS.Servers {
		if server.Type != "fakeip" || server.Range == "" {
			continue
		}
		if err := CheckFakeIPRange(server.Range); err != nil {
			return fmt.Errorf("nftables FakeIP 网段：%w", err)
		}
		fmt.Fprintf(batch, "add element inet atom output_fakeip4 { %s }\n", strings.TrimSpace(server.Range))
		if blockQUIC {
			fmt.Fprintf(batch, "add element inet atom quic_fakeip4 { %s }\n", strings.TrimSpace(server.Range))
		}
	}
	return nil
}

func (config ProxyNftConfig) appendProxyPorts(batch *strings.Builder) {
	for _, inbound := range config.Inbounds {
		if inbound.Port == 0 {
			continue
		}
		if inbound.Type == "mixed" || inbound.Type == "redirect" {
			fmt.Fprintf(batch, "add element inet atom_wan tcp_proxy_ports { %d }\n", inbound.Port)
		}
		if inbound.Type == "mixed" || inbound.Type == "tproxy" {
			fmt.Fprintf(batch, "add element inet atom_wan udp_proxy_ports { %d }\n", inbound.Port)
		}
	}
}

// SyncNftFn is what container hooks and network loading call; replaceable in tests.
var SyncNftFn = SyncNft

func CheckFakeIPRange(s string) error {
	ip, n, err := net.ParseCIDR(strings.TrimSpace(s))
	if err != nil || ip.To4() == nil {
		return fmt.Errorf("需要 IPv4 网段，例如 198.18.0.0/15")
	}
	ones, _ := n.Mask.Size()
	if ones < 8 || ones > 24 {
		return fmt.Errorf("前缀长度 8–24")
	}
	if !ip.Equal(n.IP) {
		return fmt.Errorf("主机位必须为 0（应为 %s）", n.String())
	}
	if ip.IsLoopback() {
		return fmt.Errorf("不能是回环网段")
	}
	return nil
}

// Upstream is one entry of PUT /upstreams/{tag}.
