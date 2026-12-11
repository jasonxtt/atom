package platform

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// Paths locates everything the installer manages. Everything lives under Root (/opt/atom) except the
// systemd unit files; ATOM_ROOT and ATOM_UNIT_DIR exist for the tests.
type Paths struct {
	Root    string
	UnitDir string
	OpenRC  bool // OpenRC service scripts in UnitDir (/etc/init.d) instead of systemd units
	// Container: the container version (docs/container.md). The programs and the shipped files are in the image
	// under Root, everything that has to survive a new container is in Data(), the state and the rules in
	// Data()/.atom, and the runtime files (the sockets) in RunDir. There are no service definitions.
	Container bool
	RunDir    string
}

func DefaultPaths() Paths {
	p := Paths{Root: "/opt/atom", UnitDir: "/etc/systemd/system", OpenRC: UseOpenRC()}
	if p.OpenRC {
		p.UnitDir = "/etc/init.d"
	}
	if os.Getenv("ATOM_DEPLOYMENT") == "container" {
		p.Container, p.OpenRC, p.RunDir = true, false, "/run/atom"
		if v := os.Getenv("ATOM_RUN_DIR"); v != "" {
			p.RunDir = v
		}
	}
	if v := os.Getenv("ATOM_ROOT"); v != "" {
		p.Root = v
	}
	if v := os.Getenv("ATOM_UNIT_DIR"); v != "" {
		p.UnitDir = v
	}
	return p
}

func (p Paths) Bin(name string) string { return filepath.Join(p.Root, "bin", name) }
func (p Paths) Data() string           { return filepath.Join(p.Root, "data") }
func (p Paths) Pkg() string            { return filepath.Join(p.Root, "pkg") }
func (p Paths) Shipped() string        { return filepath.Join(p.Root, "share") }
func (p Paths) State() string          { return p.Etc("install.json") }
func (p Paths) Changes() string        { return p.Etc("changes.json") }
func (p Paths) DNSUnit() string        { return p.UnitFile(DNSUnitName) }
func (p Paths) SingBoxUnit() string    { return p.UnitFile(SingBoxUnitName) }
func (p Paths) MihomoUnit() string     { return p.UnitFile(MihomoUnitName) }
func (p Paths) Ref1ndUnit() string     { return p.UnitFile(Ref1ndUnitName) }

// Etc is the state and the rules: etc/ of the installation, in the container the hidden directory of the data.
func (p Paths) Etc(name string) string {
	if p.Container {
		return filepath.Join(p.Data(), ".atom", name)
	}
	return filepath.Join(p.Root, "etc", name)
}

func (p Paths) Lib(name string) string {
	if p.Container {
		return filepath.Join(p.Data(), ".atom", name)
	}
	return filepath.Join(p.Root, "lib", name)
}

func (p Paths) Run(name string) string {
	if p.RunDir != "" {
		return filepath.Join(p.RunDir, name)
	}
	return filepath.Join(p.Root, "run", name)
}

func (p Paths) Backup() string {
	if p.Container {
		return filepath.Join(p.Data(), ".atom", "backup")
	}
	return filepath.Join(p.Root, "backup")
}

func (p Paths) ProxyService() (binary, unit, config string) {
	var state struct {
		Settings struct {
			Backend string `json:"backend"`
		} `json:"settings"`
	}
	data, err := os.ReadFile(filepath.Join(p.Data(), "webinfo", "atom_proxy.json"))
	if err == nil && json.Unmarshal(data, &state) == nil {
		switch state.Settings.Backend {
		case "mihomo":
			return "mihomo", MihomoUnitName, filepath.Join(p.Data(), "mihomo", "config.yaml")
		case Ref1ndKernel:
			return Ref1ndKernel, Ref1ndUnitName, filepath.Join(p.Data(), Ref1ndKernel, "config.json")
		}
	}
	return "sing-box", SingBoxUnitName, filepath.Join(p.Data(), "sing-box", "config.json")
}

// unitFile is the service definition: <name>.service for systemd, the script <name> for OpenRC.
func (p Paths) UnitFile(name string) string {
	if p.OpenRC {
		name = RcName(name)
	}
	return filepath.Join(p.UnitDir, name)
}

func (p Paths) Init() InitSystem {
	if p.Container {
		return ContainerInit{Socket: p.Run(ControlSocket)}
	}
	if p.OpenRC {
		return OpenRCInit{}
	}
	return SystemdInit{}
}

// unitMode is the mode of a service definition: OpenRC scripts are programs.
func (p Paths) UnitMode() os.FileMode {
	if p.OpenRC {
		return 0o755
	}
	return 0o644
}

const (
	MaintenanceUnitName = "atom-maintenance.service"
	DNSUnitName         = "atom-dns.service"
	SingBoxUnitName     = "atom-sing-box.service"
	MihomoUnitName      = "atom-mihomo.service"
	// Ref1ndKernel is sing-box built from the reF1nd fork: its program, backend and data directory.
	Ref1ndKernel   = "sing-box-ref1nd"
	Ref1ndUnitName = "atom-sing-box-ref1nd.service"
	DefaultPort    = 9996
	Fwmark         = "0x233"
	RouteTable     = "233"
	RoutePriority  = "9233"
	// the single-NIC option that sends the answers to the LAN through the main router (deploy-nft.md 3.4)
	ReplyMark     = "0x234"
	ReplyTable    = "234"
	ReplyPriority = "9234"
)

const (
	ControlSocket     = "control.sock"
	MaintenanceSocket = "maintenance.sock"
	MaintenanceRecord = "maintenance-job.json"
	PanelWriteLock    = "maintenance-writes.lock"
)

var (
	// ErrMaintenanceBusy reports that another install or maintenance operation holds the lock.
	ErrMaintenanceBusy = errors.New("已有安装或维护任务正在进行")
	// Version is the build version initialized by package main.
	Version = "dev"
)

// Manifest is the package manifest.json metadata.
type Manifest struct {
	Version string `json:"version"`
	Arch    string `json:"arch,omitempty"`
	Variant string `json:"variant,omitempty"`
	Libc    string `json:"libc,omitempty"`
}
