package container

// The control socket of the entry process (/run/atom/control.sock) and its clients: containerInit, which is the
// initSystem of the container version, and `atom-installer svc`, the command atomdns runs to reload and stop
// the kernels. The maintenance socket that atomdns uses for the panel is served here too (container_maintenance.go).

import (
	"atom-installer/internal/maintenance"
	"atom-installer/internal/platform"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
)

func controlHandler(sup *supervisor, host *wizardHost) http.Handler {
	mux := http.NewServeMux()
	// `atom-installer reconfigure` asks for a wizard beside the panel (container.md 6.3)
	mux.HandleFunc("POST /reconfigure", func(w http.ResponseWriter, r *http.Request) {
		if host == nil {
			platform.WriteErr(w, 503, "没有安装向导的宿主")
			return
		}
		out, err := host.reconfigure()
		if err != nil {
			platform.WriteErr(w, 409, err.Error())
			return
		}
		platform.WriteResp(w, 200, out)
	})
	mux.HandleFunc("POST /svc", func(w http.ResponseWriter, r *http.Request) {
		var req platform.SvcRequest
		if maintenance.DecodeMaintenance(r, &req) != nil {
			platform.WriteErr(w, 400, "无效的请求")
			return
		}
		var err error
		switch req.Action {
		case "start":
			err = sup.Start(r.Context(), req.Name)
		case "stop":
			err = sup.Stop(r.Context(), req.Name)
		case "restart":
			err = sup.Restart(r.Context(), req.Name)
		case "reload":
			err = sup.Reload(r.Context(), req.Name)
		case "enable":
			err = sup.Enable(r.Context(), req.Name)
		default:
			platform.WriteErr(w, 400, "无效的操作 "+req.Action)
			return
		}
		if err != nil {
			platform.WriteErr(w, 500, err.Error())
			return
		}
		platform.WriteResp(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /svc", func(w http.ResponseWriter, r *http.Request) {
		platform.WriteResp(w, 200, map[string]any{"services": sup.list()})
	})
	mux.HandleFunc("GET /svc/logs", func(w http.ResponseWriter, r *http.Request) {
		lines, err := sup.logs(r.URL.Query().Get("name"), 15)
		if err != nil {
			platform.WriteErr(w, 400, err.Error())
			return
		}
		platform.WriteResp(w, 200, map[string]any{"lines": lines})
	})
	return mux
}

// listenUnix makes a socket only root can use.
func listenUnix(path string) (net.Listener, error) {
	os.Remove(path)
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// serveContainerSockets serves the control socket and the maintenance socket; the returned function closes both.
func serveContainerSockets(p platform.Paths, sup *supervisor, host *wizardHost) (func(), error) {
	if err := os.MkdirAll(p.Run(""), 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(p.Run(""), 0o700); err != nil {
		return nil, err
	}
	// atomdns takes this lock shared before a write; it has to exist (maintenance.go serveMaintenance)
	if f, err := os.OpenFile(p.Run(platform.PanelWriteLock), os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		f.Close()
	} else {
		return nil, err
	}
	var servers []*http.Server
	closeAll := func() {
		for _, s := range servers {
			s.Close()
		}
	}
	for _, s := range []struct {
		path    string
		handler http.Handler
	}{
		{p.Run(platform.ControlSocket), controlHandler(sup, host)},
		{p.Run(platform.MaintenanceSocket), http.HandlerFunc(containerMaintenance(p).Handler)},
	} {
		ln, err := listenUnix(s.path)
		if err != nil {
			closeAll()
			return nil, err
		}
		srv := &http.Server{Handler: s.handler, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second}
		servers = append(servers, srv)
		go srv.Serve(ln)
	}
	return closeAll, nil
}

func CmdSvc(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: atom-installer svc <start|stop|restart|reload|is-active> <service>")
		return 2
	}
	os.Setenv("ATOM_DEPLOYMENT", "container")
	c := platform.ContainerInit{Socket: platform.DefaultPaths().Run(platform.ControlSocket)}
	name := strings.TrimSuffix(args[1], ".service")
	if args[0] == "is-active" {
		st := c.IsActive(name)
		fmt.Println(st)
		if st != "active" {
			return 3
		}
		return 0
	}
	switch args[0] {
	case "start", "stop", "restart", "reload":
	default:
		fmt.Fprintln(os.Stderr, "unknown action", args[0])
		return 2
	}
	if err := c.Action(platform.QuietLogger{}, args[0], name); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
