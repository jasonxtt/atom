// atom-installer: the wizard that installs atom (atomdns + sing-box) under /opt/atom, and the commands to
// upgrade and uninstall it.
package main

import (
	"atom-installer/internal/container"
	"atom-installer/internal/core"
	"atom-installer/internal/maintenance"
	"atom-installer/internal/platform"
	"atom-installer/internal/release"
	"atom-installer/internal/wizard"
	"bufio"
	"context"
	"crypto/rand"
	_ "embed"
	"flag"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

var (
	version         = "dev"
	updatePublicKey string
)

//go:embed web/index.html
var indexHTML []byte

func usage() {
	fmt.Fprintln(os.Stderr, `usage: atom-installer <command>
  serve [--pkg DIR] [--port N] [--reconfigure]   start the installation wizard (--reconfigure: on an installed machine;
                                 the maintenance service adds --reset JOB for the panel's reset)
  container                      the entry process of the container image (docs/container.md)
  svc <action> <service>         start, stop, restart or reload a service of the container (is-active: its state)
  reconfigure                    in the container: open the wizard to change the network settings
  urls                           print the wizard's addresses
  upgrade [--pkg DIR] [--force] [--keep-pkg]  upgrade an installed atom from an unpacked package
  uninstall [--purge] [--yes]    remove atom (the data stays unless --purge)
  version`)
}

func main() {
	platform.Version = version
	release.SetUpdatePublicKey(updatePublicKey)
	wizard.DefaultIndexHTML = indexHTML

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "serve":
		os.Exit(cmdServe(args))
	case "container":
		os.Exit(container.CmdContainer(args))
	case "svc":
		os.Exit(container.CmdSvc(args))
	case "reconfigure":
		os.Exit(container.CmdReconfigure(args))
	case "urls":
		os.Exit(cmdURLs())
	case "sync-nft", "protect-wan":
		fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
		paths := platform.DefaultPaths()
		fs.StringVar(&paths.Root, "root", paths.Root, "installation root")
		start := fs.Bool("start", false, "replace old port protections before the proxy starts")
		backend := fs.String("backend", "", "proxy backend this hook is preparing")
		loadAtom := fs.Bool("load-atom", false, "load the base Atom rules before AtomDNS starts")
		fs.Parse(args)
		if err := platform.SyncNft(paths, *start, *loadAtom, *backend); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "upgrade":
		os.Exit(cmdUpgrade(args))
	case "uninstall":
		os.Exit(cmdUninstall(args))
	case "maintenance", "apply-panel-upgrade", "update-public-key", "sign-update", "sign-package":
		var err error
		switch os.Args[1] {
		case "maintenance":
			err = maintenance.Serve(platform.DefaultPaths())
		case "apply-panel-upgrade":
			err = maintenance.CmdApplyPanelUpgrade(args)
		default:
			err = release.ReleaseSigningCommand(os.Args[1], args)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "version":
		fmt.Println(version)
	default:
		usage()
		os.Exit(2)
	}
}

func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	pkg := fs.String("pkg", "", "unpacked package (default: the directory above this program's)")
	port := fs.Int("port", platform.DefaultPort, "port to try first; a free one is chosen when it is taken")
	reconf := fs.Bool("reconfigure", false, "edit the configuration of an installed atom")
	resetJob := fs.String("reset", "", "reset the installed atom for the panel's maintenance job (started by the maintenance service)")
	fs.Parse(args)
	ins, err := core.NewInstaller(platform.DefaultPaths(), *pkg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var lock *os.File
	if *resetJob != "" {
		*reconf = false
		lock, err = platform.ResetOperationLock(ins.Paths, *resetJob)
	} else {
		lock, err = platform.CLIOperationLock(ins.Paths)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if *resetJob != "" && ins.Paths.ManagedPackage(ins.PkgDir) && ins.PkgDir != ins.Paths.Pkg() {
			os.RemoveAll(ins.PkgDir) // a reset that ended before this wizard started: nobody else removes its package
		}
		return 1
	}
	defer lock.Close()
	if ins.Paths.ManagedPackage(ins.PkgDir) && ins.PkgDir != ins.Paths.Pkg() {
		defer os.RemoveAll(ins.PkgDir)
	}
	ins.Reconfigure = *reconf
	if st, err := platform.LoadState(ins.Paths); *reconf && (err != nil || !st.Complete) {
		fmt.Fprintln(os.Stderr, "没有已完成的安装")
		return 1
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", *port))
	if err != nil {
		ln, err = net.Listen("tcp", ":0")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ins.InstallerPort = ln.Addr().(*net.TCPAddr).Port
	defer ln.Close()
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	li := platform.ListenInfo{Port: ins.InstallerPort, PID: os.Getpid(), Code: fmt.Sprintf("%06d", n.Int64())}
	runFile := ins.Paths.Run("installer.json")
	var reset *wizard.ResetRun
	if *resetJob != "" {
		if reset, err = wizard.NewResetRun(ins.Paths, *resetJob, li, runFile); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		li = reset.Listen
	}
	// the run file holds the code: root only, in every write (see publishReset)
	if err := platform.WritePrivateJSON(runFile, li); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.Remove(runFile)

	s := wizard.NewServer(ins, li.Code)
	s.Reset = reset
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	go s.WatchIdle()
	// a reset wizard runs in the background too; its log (root only) keeps the code for a lost browser tab
	if os.Getenv("ATOM_WIZARD_BACKGROUND") != "1" || reset != nil {
		printWizardAccess(li)
	}
	<-s.Quit()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	return 0
}

func cmdURLs() int {
	var li platform.ListenInfo
	if err := platform.ReadJSON(platform.DefaultPaths().Run("installer.json"), &li); err != nil {
		fmt.Fprintln(os.Stderr, "the wizard is not running")
		return 1
	}
	printWizardAccess(li)
	return 0
}

func printWizardAccess(li platform.ListenInfo) {
	for _, u := range platform.WizardURLs(li.Port) {
		fmt.Println(u)
	}
	if li.Code != "" {
		fmt.Printf("\n=======================================\n  安装码  %s\n  请在浏览器输入此码。仅本次启动有效。\n=======================================\n", li.Code)
	}
}

func cmdUpgrade(args []string) int {
	fs := flag.NewFlagSet("upgrade", flag.ExitOnError)
	pkg := fs.String("pkg", "", "unpacked package")
	force := fs.Bool("force", false, "upgrade to the same or an older version")
	keep := fs.Bool("keep-pkg", false, "leave the unpacked package (a reconfigure uses it next)")
	fs.Parse(args)
	ins, err := core.NewInstaller(platform.DefaultPaths(), *pkg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	lock, err := platform.CLIOperationLock(ins.Paths)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer lock.Close()
	if !*keep && ins.Paths.ManagedPackage(ins.PkgDir) {
		defer os.RemoveAll(ins.PkgDir)
	}

	st, err := platform.LoadState(ins.Paths)
	if err != nil || !st.Complete {
		fmt.Fprintln(os.Stderr, "没有已完成的安装；先安装")
		return 1
	}
	curVariant := core.InstalledVariant(ins.Paths)
	switch c := core.CompareVersions(ins.Version, st.Version); {
	case c == 0 && !*force && !(ins.Variant == "v3" && curVariant != "v3"):
		fmt.Printf("已经是 %s\n", st.Version)
		if ins.Paths.Init().IsActive(platform.MaintenanceUnitName) != "active" {
			if err := ins.Paths.EnableMaintenance(platform.StdoutLogger{}); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		return 0
	case c < 0 && !*force:
		fmt.Fprintf(os.Stderr, "包的版本 %s 比已装的 %s 旧；要降级请加 --force\n", ins.Version, st.Version)
		return 1
	}
	if ins.Variant != "" {
		fmt.Printf("升级 %s → %s (%s)\n", st.Version, ins.Version, ins.Variant)
	} else {
		fmt.Printf("升级 %s → %s\n", st.Version, ins.Version)
	}
	err = ins.Upgrade(st, platform.StdoutLogger{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "升级失败：", err)
		return 1
	}
	if err := ins.Paths.EnableMaintenance(platform.StdoutLogger{}); err != nil {
		fmt.Fprintln(os.Stderr, "启动面板维护服务失败：", err)
		return 1
	}
	fmt.Printf("升级完成，面板端口 %d\n", st.PanelPort)
	return 0
}

func cmdUninstall(args []string) int {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	purge := fs.Bool("purge", false, "also delete the data (rules, nodes, settings)")
	yes := fs.Bool("yes", false, "do not ask")
	fs.Parse(args)
	p := platform.DefaultPaths()
	if !core.HasRecords(p) {
		fmt.Fprintln(os.Stderr, "没有找到安装记录", p.State(), p.Changes())
		return 1
	}
	if !*yes {
		fmt.Printf("将停止并移除 atom 的服务、nft 规则、策略路由，删除 %s 下除数据外的全部文件", p.Root)
		if *purge {
			fmt.Print("，同时删除数据（规则、节点、设置）")
		}
		fmt.Print("。\n输入 yes 继续：")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != "yes" {
			fmt.Println("已取消")
			return 1
		}
	}
	lock, err := platform.CLIOperationLock(p)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer lock.Close()
	if err := core.Uninstall(p, *purge, platform.StdoutLogger{}); err != nil {
		fmt.Fprintln(os.Stderr, "卸载时有错误：", err)
		return 1
	}
	fmt.Println("已卸载")
	return 0
}
