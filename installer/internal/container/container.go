package container

// The container version (docs/container.md): `atom-installer container` is the entry process (PID 1) of the
// image. It does what systemd does on a Linux machine: loads the network rules, runs atomdns and the proxy
// kernel, restarts them when they die, and reloads the kernel when atomdns asks. The other processes of the
// image (`atom-installer svc ...`, which atomdns runs as the reload and stop commands) talk to it over the
// control socket.

import (
	"atom-installer/internal/core"
	"atom-installer/internal/platform"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	servicesFile = "services.json"
	ringLines    = 200 // the lines of each service kept for Logs()
	maxLogLine   = 16 << 10
)

var stopWait = 4 * time.Second // per service: SIGTERM, then SIGKILL; atomdns and one kernel stop within the 10 s of `docker stop`

// serviceSpec is one service the entry process runs: what its systemd unit (renderDNSUnit, renderProxyUnit) says.
type serviceSpec struct {
	Name  string
	Bin   string
	Args  []string
	Env   []string
	Delay time.Duration // RestartSec
	// Group: of the services of one group (the proxy kernels, which share their ports and the nft sets) at most
	// one runs.
	Group string
	// Pre is ExecStartPre (and ConditionPathExists): a start does not happen when it fails.
	Pre func() error
	// Reload is ExecReload before the SIGHUP; nil: the service has no reload and is restarted.
	Reload func() error
}

// containerSpecs are the four services, in the order they are started (the kernels before atomdns).
func containerSpecs(p platform.Paths) []serviceSpec {
	specs := []serviceSpec{
		{Name: "atom-sing-box"}, {Name: "atom-mihomo"}, {Name: "atom-" + platform.Ref1ndKernel}, {Name: "atom-dns"},
	}
	for i, backend := range []string{"sing-box", "mihomo", platform.Ref1ndKernel} {
		dir := filepath.Join(p.Data(), backend)
		config, work, cfgArg := "config.json", "run -D", "-c"
		if backend == "mihomo" {
			config, work, cfgArg = "config.yaml", "-d", "-f"
		}
		path := filepath.Join(dir, config)
		specs[i].Bin = p.Bin(backend)
		specs[i].Args = append(strings.Fields(work), dir, cfgArg, path)
		specs[i].Delay = time.Second
		specs[i].Group = "kernel"
		specs[i].Pre = func() error {
			if _, err := os.Stat(path); err != nil {
				return fmt.Errorf("没有 %s", path)
			}
			return platform.SyncNftFn(p, true, false, backend)
		}
		specs[i].Reload = func() error { return platform.SyncNftFn(p, false, false, backend) }
	}
	dns := &specs[len(specs)-1]
	dns.Bin = p.Bin("atomdns")
	dns.Args = []string{"start", "-d", p.Data(), "-c", "config_custom.yaml"}
	dns.Env = []string{"ATOM_MAINTENANCE_SOCKET=" + p.Run(platform.MaintenanceSocket)}
	dns.Delay = 2 * time.Second
	dns.Pre = func() error { return core.LoadContainerNetwork(p) }
	return specs
}

// lineRing keeps the last lines of a service.
type lineRing struct {
	mu    sync.Mutex
	lines []string
}

func (r *lineRing) add(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	if len(r.lines) > ringLines {
		r.lines = append([]string(nil), r.lines[len(r.lines)-ringLines:]...)
	}
}

func (r *lineRing) last(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n > len(r.lines) {
		n = len(r.lines)
	}
	return append([]string(nil), r.lines[len(r.lines)-n:]...)
}

// cmdContainer is the entry process.
func CmdContainer([]string) int {
	os.Setenv("ATOM_DEPLOYMENT", "container") // the services and `svc` run from here see the same
	p := platform.DefaultPaths()
	raiseFileLimit()
	sup := newSupervisor(p, containerSpecs(p), os.Stdout)
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	host := newWizardHost(p, sup)
	setWizardHost(host)
	// a reset that was stopped half way is finished before anything can change the data
	if err := core.ResumeReset(p, sup); err != nil {
		sup.Logf("%v", err)
		return 1
	}
	// so is a data migration that was stopped half way: its backup goes back, and it starts again below
	if err := recoverMigration(p, sup); err != nil {
		sup.Logf("%v", err)
		return 1
	}
	closeSockets, err := serveContainerSockets(p, sup, host)
	if err != nil {
		sup.Logf("%v", err)
		return 1
	}
	defer closeSockets()

	failed := make(chan struct{})
	st, err := platform.LoadState(p)
	if err != nil || !st.Complete {
		// no installation: the wizard, then the services it started carry on
		sup.Logf("还没有完成的安装，启动安装向导")
		stop := make(chan struct{})
		go func() {
			if err := runFirstWizard(p, sup, host, stop); err != nil {
				sup.Logf("%v", err)
				close(failed)
			}
		}()
		return waitForStop(sup, sigs, failed, stop)
	}
	c := core.CompareVersions(platform.Version, st.Version)
	if platform.Version != "dev" && c < 0 {
		sup.Logf("镜像版本 %s 比数据的版本 %s 旧，拒绝启动；请换回新版镜像", platform.Version, st.Version)
		return 1
	}
	migrate := platform.Version != "dev" && c > 0
	// the migration, the network and the start run beside the signal wait: a SIGTERM in the middle of them is answered
	go func() {
		var m *migration
		if migrate {
			sup.Logf("镜像版本 %s 比数据的版本 %s 新，迁移数据", platform.Version, st.Version)
			var err error
			if m, err = migrateData(p, st, sup); err != nil {
				sup.Logf("数据迁移没有做，数据保持 %s：%v", st.Version, err)
				close(failed)
				return
			}
		}
		// what fails from here on takes the migration back
		fail := func(format string, args ...any) {
			sup.Logf(format, args...)
			if m != nil {
				sup.shutdown()
				if err := rollbackMigration(p, m, sup); err != nil {
					sup.Logf("%v（备份在 %s）", err, filepath.Join(p.Backup(), m.Backup))
				}
			}
			close(failed)
		}
		// a stop before the first wizard moved the panel from its temporary port: it moves now
		if _, err := ensurePanelPort(p, st, false); err != nil {
			fail("面板端口 %d 没有写进配置：%v", st.PanelPort, err)
			return
		}
		if err := core.LoadContainerNetwork(p); err != nil {
			fail("加载网络失败（检查 NET_ADMIN 和内核的 nft_tproxy、nft_socket）：%v", err)
			return
		}
		sup.Logf("atom %s 启动，面板端口 %d", st.Version, st.PanelPort)
		sup.boot()
		if m != nil {
			if err := finishMigration(p, st, m); err != nil {
				fail("数据迁移后服务没有正常：%v", err)
			}
		}
	}()
	return waitForStop(sup, sigs, failed, nil)
}

// waitForStop runs the container until a signal comes (the services stop, 0) or failed is closed (1). stop, when
// not nil, is closed at the signal.
func waitForStop(sup *supervisor, sigs <-chan os.Signal, failed <-chan struct{}, stop chan struct{}) int {
	select {
	case <-failed:
		return 1
	case sig := <-sigs:
		go sup.Logf("收到 %v，停止服务", sig) // a log sink that does not read must not hold the shutdown
	}
	if stop != nil {
		close(stop)
	}
	start := time.Now()
	sup.shutdown()
	done := make(chan struct{})
	go func() { sup.Logf("已停止（%s）", time.Since(start).Round(time.Millisecond)); close(done) }()
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
	}
	return 0
}

// raiseFileLimit is LimitNOFILE=1048576 of the units; the services inherit it. It is best effort.
func raiseFileLimit() {
	lim := syscall.Rlimit{Cur: 1048576, Max: 1048576}
	if syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim) != nil {
		if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim) == nil {
			lim.Cur = lim.Max
			_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim)
		}
	}
}
