package platform

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// InstallState is etc/install.json: what was installed and how, so that an upgrade renders the same files
// and an uninstall knows what to take away. Complete turns true only when an installation finished.
type InstallState struct {
	Version     string    `json:"version"`
	Complete    bool      `json:"complete"`
	InstalledAt time.Time `json:"installed_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Topology    string    `json:"topology"` // bypass | gateway
	LAN         []string  `json:"lan"`
	WAN         string    `json:"wan,omitempty"`
	// ClientRoutes (gateway only) are written into policy-route.sh, so they come back with every start.
	ClientRoutes []ClientRoute `json:"client_routes,omitempty"`
	// ReplyVia (bypass only) is the main router the answers to the LAN go back through; empty: they go
	// straight to the client.
	ReplyVia  string `json:"reply_via,omitempty"`
	PanelPort int    `json:"panel_port"`
	NftBin    string `json:"nft_bin"`
	SysctlBin string `json:"sysctl_bin"`
}

// Changes is etc/changes.json: what the installer changed on the system outside /opt/atom (and the unit
// files), recorded when it happens so that an uninstall can put it back.
type Changes struct {
	// Network is true from the moment the installer starts changing the network (nft tables, policy
	// routing, ip_forward, the services) until that has been taken back. Only what this says is the installer's
	// is torn down: a rolled back install leaves nothing a later uninstall may touch.
	Network         bool        `json:"network,omitempty"`
	ResolvedDropIn  bool        `json:"resolved_dropin,omitempty"`
	ResolvConfLink  string      `json:"resolv_conf_link,omitempty"` // the symlink target /etc/resolv.conf had
	DisabledUnits   []UnitState `json:"disabled_units,omitempty"`
	IPForwardBefore string      `json:"ip_forward_before,omitempty"`
	// Routes are the client routes the installer added; one that was there before is not listed and stays.
	Routes []ClientRoute `json:"routes,omitempty"`
	// Reply is true once the installer adds the rule and table for ReplyVia; RedirectsBefore are the
	// accept_redirects values (by /proc path) it turned off for it.
	Reply           bool              `json:"reply,omitempty"`
	RedirectsBefore map[string]string `json:"redirects_before,omitempty"`
	PkgInstalled    []string          `json:"pkg_installed,omitempty"` // apt or apk packages the installer brought
	AptInstalled    []string          `json:"apt_installed,omitempty"` // the old name of PkgInstalled, read only
	// ResolvConfSaved: /etc/resolv.conf held only loopback addresses, was replaced and its content is in
	// etc/resolv.conf.orig (OpenRC).
	ResolvConfSaved bool `json:"resolv_conf_saved,omitempty"`
	// ResolvConfSavedLink: that /etc/resolv.conf was a link with this target; the link is put back.
	ResolvConfSavedLink string `json:"resolv_conf_saved_link,omitempty"`
}

// UnitState is a service the installer stopped to free a port, as it was before.
type UnitState struct {
	Unit       string `json:"unit"`
	WasEnabled bool   `json:"was_enabled"`
	WasActive  bool   `json:"was_active"`
	// Runlevels (OpenRC) are the runlevels the service was in; it is put back into each of them.
	Runlevels []string `json:"runlevels,omitempty"`
	OpenRC    bool     `json:"openrc,omitempty"`
}

func WriteJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(path, append(data, '\n'), 0o644, true)
}

// writePrivateJSON writes v readable by root only: the temporary file is 0600 from its creation (os.CreateTemp)
// and is synced and renamed over the target, so the content is never visible with a wider mode.
func WritePrivateJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(path, append(data, '\n'), 0o600, true)
}

func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func LoadState(p Paths) (*InstallState, error) {
	var st InstallState
	if err := ReadJSON(p.State(), &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func LoadChanges(p Paths) (*Changes, error) {
	var c *Changes
	if err := ReadJSON(p.Changes(), &c); err != nil {
		if os.IsNotExist(err) {
			// the container keeps no record of network changes: they go with its network namespace
			if _, err := os.Lstat(p.State()); os.IsNotExist(err) || p.Container {
				return &Changes{}, nil
			}
		}
		return nil, fmt.Errorf("无法读取恢复记录 %s：%w", p.Changes(), err)
	}
	if c == nil {
		return nil, fmt.Errorf("恢复记录 %s 为空", p.Changes())
	}
	if len(c.AptInstalled) > 0 { // written by an installer before apk support
		c.PkgInstalled = append(c.AptInstalled, c.PkgInstalled...)
		c.AptInstalled = nil
	}
	return c, nil
}

func SaveChanges(p Paths, c *Changes) error { return WriteJSON(p.Changes(), c) }

// writeFileAtomic writes next to the target and renames, so a reader never sees half a file and a running
// executable is replaced rather than overwritten.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	return WriteFile(path, data, mode, false)
}

func WriteFile(path string, data []byte, mode os.FileMode, durable bool) error {
	dir := filepath.Dir(path)
	_, dirErr := os.Stat(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	defer tmp.Close()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if durable {
		if err := tmp.Sync(); err != nil {
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	if durable {
		if err := SyncDir(dir); err != nil {
			return err
		}
		if os.IsNotExist(dirErr) {
			return SyncDir(filepath.Dir(dir))
		}
	}
	return nil
}

func SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// ClientRoute is a route the dual-NIC gateway needs to answer clients that are not on the LAN itself: their
// network via the router on the LAN side. Without it the answers (DNS, and what sing-box sends back) follow
// the default route out of the WAN.
type ClientRoute struct {
	Net string `json:"net"`
	Via string `json:"via"`
	Dev string `json:"dev"`
}

var ifaceNameRe = regexp.MustCompile(`^[A-Za-z0-9_.:@-]{1,15}$`)

func CheckIfaceNames(names []string) error {
	if len(names) == 0 {
		return fmt.Errorf("no interface given")
	}
	for _, n := range names {
		if !ifaceNameRe.MatchString(n) {
			return fmt.Errorf("invalid interface name %q", n)
		}
	}
	return nil
}

// Check makes sure a recorded route is safe to put into a shell script.
func (r ClientRoute) Check() error {
	ip, n, err := net.ParseCIDR(r.Net)
	if err != nil || ip.To4() == nil || n.String() != r.Net {
		return fmt.Errorf("invalid client network %q", r.Net)
	}
	if v := net.ParseIP(r.Via); v == nil || v.To4() == nil {
		return fmt.Errorf("invalid LAN gateway %q", r.Via)
	}
	return CheckIfaceNames([]string{r.Dev})
}

func SyncBackup(backup string) error {
	var dirs []string
	err := filepath.WalkDir(backup, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 { // a link (the container's reset keeps them) is not opened: its target may not be there
			return nil
		}
		return SyncDir(path)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := SyncDir(dirs[i]); err != nil {
			return err
		}
	}
	if err := SyncDir(filepath.Dir(backup)); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(filepath.Dir(backup)))
}

// AbsentErr: the command failed because what it was to remove is not there, which is what was wanted.
func AbsentErr(err error) bool {
	if err == nil {
		return false
	}
	for _, s := range []string{"No such file or directory", "does not exist", "No such process"} {
		if strings.Contains(err.Error(), s) {
			return true
		}
	}
	return false
}

// removeReplyRouting takes the rule of the reply option and its default route away, when the rule is exactly
