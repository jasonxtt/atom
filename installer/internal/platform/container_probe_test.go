package platform

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stubProbeCommands(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, n := range []string{"nft", "ip"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func fakeProbeEnv(capEff string, nft map[string]string, ipErr string, total, withIP int) (ProbeEnv, *[]string) {
	var calls []string
	return ProbeEnv{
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

func TestProbeAllGood(t *testing.T) {
	stubProbeCommands(t)
	bin := ""
	_ = bin
	env, calls := fakeProbeEnv("0000003fffffffff", nil, "", 1, 1)
	pr := env.probe()
	if len(pr.Problems) != 0 || len(pr.Checks) != 4 {
		t.Fatalf("%+v", pr)
	}
	for _, c := range pr.Checks {
		if !c.OK {
			t.Errorf("check %s failed: %s", c.ID, c.Reason)
		}
	}
	// the nft batches are only checked, never loaded; the ip rule is deleted after its add
	joined := strings.Join(*calls, "\n")
	if strings.Count(joined, "-c -f -") != 3 || strings.Contains(joined, "delete table") || !strings.Contains(joined, "rule del fwmark 0x2ff") {
		t.Errorf("%s", joined)
	}
}

func TestProbeWithoutNetAdmin(t *testing.T) {
	// CAP_NET_ADMIN is bit 12: 0xfff has bits 0-11 only
	env, calls := fakeProbeEnv("0000000000000fff", nil, "", 1, 1)
	pr := env.probe()
	if len(pr.Problems) != 1 || pr.Problems[0] != "缺少 NET_ADMIN" {
		t.Fatalf("%+v", pr)
	}
	if len(*calls) != 0 {
		t.Errorf("nothing is tried without the capability: %v", *calls)
	}
	if !HasCap("1000", 12) || HasCap("fff", 12) || HasCap("zz", 12) {
		t.Error("hasCap")
	}
}

func TestProbeNamesTheMissingModule(t *testing.T) {
	stubProbeCommands(t)
	bin := ""
	_ = bin
	env, _ := fakeProbeEnv("1fffffffff", map[string]string{"tproxy ip to": "Error: Could not process rule: Operation not supported\nadd rule ..."}, "", 1, 1)
	pr := env.probe()
	if len(pr.Problems) != 1 || pr.Problems[0] != "内核缺少 nft_tproxy" {
		t.Fatalf("%+v", pr)
	}
	for _, c := range pr.Checks {
		if c.ID == "nft" && (c.OK || c.Reason != "内核缺少 nft_tproxy") {
			t.Errorf("%+v", c)
		}
		if c.ID != "nft" && !c.OK {
			t.Errorf("only the nft line fails: %+v", c)
		}
	}
}

func TestProbeIPRuleAndInterfaces(t *testing.T) {
	stubProbeCommands(t)
	bin := ""
	_ = bin
	env, _ := fakeProbeEnv("1fffffffff", nil, "RTNETLINK answers: Operation not supported", 0, 0)
	pr := env.probe()
	if len(pr.Problems) != 2 || !strings.HasPrefix(pr.Problems[0], "不能添加 ip rule") || pr.Problems[1] != "没有网卡" {
		t.Fatalf("%+v", pr)
	}
	env, _ = fakeProbeEnv("1fffffffff", nil, "", 2, 0)
	if pr := env.probe(); len(pr.Problems) != 1 || pr.Problems[0] != "网卡没有 IPv4 地址" {
		t.Fatalf("%+v", pr)
	}
}

func TestProbeCacheKeepsTheAnswerBriefly(t *testing.T) {
	n := 0
	env, _ := fakeProbeEnv("1fffffffff", nil, "", 1, 1)
	env.Nics = func() (int, int) { n++; return 1, 1 }
	c := &ProbeCache{Env: env}
	c.Get(false)
	c.Get(false)
	if n != 1 {
		t.Errorf("probed %d times", n)
	}
	c.Get(true)
	if n != 2 {
		t.Errorf("a fresh probe was not made: %d", n)
	}
}

func TestProbeRulesCannotMatchPackets(t *testing.T) {
	for _, st := range probeStatements {
		if !strings.Contains(st.script, `iifname "`+probeIface+`"`) {
			t.Errorf("%s probe could match live traffic:\n%s", st.what, st.script)
		}
	}
}

func TestProbeLXC(t *testing.T) {
	// Without NET_ADMIN: stops immediately without calling nft or ip
	env, calls := fakeProbeEnv("0000000000000fff", nil, "", 1, 1)
	if probs := env.probeLXC(); len(probs) != 1 || probs[0] != "缺少 NET_ADMIN" || len(*calls) != 0 {
		t.Fatalf("without NET_ADMIN: %v calls=%v", probs, *calls)
	}

	// Clean LXC template without nft installed yet: only checks ip rule, does not complain about missing nft
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ip"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	env, calls = fakeProbeEnv("1fffffffff", nil, "", 1, 1)
	env.NftBin = func() string { return "" }
	if probs := env.probeLXC(); len(probs) != 0 {
		t.Fatalf("without nft binary: %v", probs)
	}
	if joined := strings.Join(*calls, "\n"); strings.Contains(joined, "nft") || !strings.Contains(joined, "rule del") {
		t.Errorf("unexpected calls: %s", joined)
	}

	// With nft installed: probes redirect/tproxy/fib and reports missing host kernel module
	stubProbeCommands(t)
	env, _ = fakeProbeEnv("1fffffffff", map[string]string{"tproxy ip to": "Error: Could not process rule: Operation not supported"}, "", 1, 1)
	if probs := env.probeLXC(); len(probs) != 1 || probs[0] != "内核缺少 nft_tproxy" {
		t.Fatalf("missing tproxy: %v", probs)
	}

	// Gateway statement check reports missing nft_masq
	env, _ = fakeProbeEnv("1fffffffff", map[string]string{"masquerade": "Error: Could not process rule: No such file or directory"}, "", 1, 1)
	if probs := env.ProbeNftStatements(true, true); len(probs) != 1 || probs[0] != "内核缺少 nft_masq" {
		t.Fatalf("missing masquerade: %v", probs)
	}

	// Cache avoids re-probing within probeTTL unless fresh=true
	n := 0
	env, _ = fakeProbeEnv("1fffffffff", nil, "", 1, 1)
	orig := env.CapEff
	env.CapEff = func() (string, error) { n++; return orig() }
	c := &ProbeCache{Env: env}
	c.GetLXC(false)
	c.GetLXC(false)
	if n != 1 {
		t.Errorf("probed %d times", n)
	}
	c.GetLXC(true)
	if n != 2 {
		t.Errorf("fresh probe not run: %d", n)
	}
}
