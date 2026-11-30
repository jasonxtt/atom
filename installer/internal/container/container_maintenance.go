package container

import (
	"atom-installer/internal/maintenance"
	"atom-installer/internal/platform"
	"net/http"
)

// containerMaint is the maintenance service of the container version, which the entry process serves on
// maintenance.sock (container.md 5.3): the overview, the components table and the restart of a component. An
// update and a change of the network are the business of a new image and of `atom-installer reconfigure`.
type containerMaint struct{ *maintenance.Service }

func containerMaintenance(p platform.Paths) containerMaint {
	return containerMaint{maintenance.New(p)}
}

func (c containerMaint) Handler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	switch {
	case r.Method == "GET" && r.URL.Path == "/":
		c.Overview(w)
	case r.Method == "GET" && r.URL.Path == "/services":
		c.Services(w)
	case r.Method == "POST" && r.URL.Path == "/restart":
		c.RestartService(w, r)
	case r.URL.Path == "/upgrade" || r.URL.Path == "/upgrade/upload" || r.URL.Path == "/check":
		platform.WriteErr(w, 400, "容器版通过更换镜像更新")
	case r.Method == "GET" && r.URL.Path == "/network":
		c.Network(w)
	case r.URL.Path == "/network":
		platform.WriteErr(w, 400, "容器版的网络设置在容器里运行 atom-installer reconfigure 修改")
	case r.Method == "POST" && r.URL.Path == "/reset":
		c.Start(w, r) // the same job as on a machine; the wizard it starts is the entry process's own (container_wizard.go)
	default:
		platform.WriteErr(w, 404, "没有这个维护接口")
	}
}

func (c containerMaint) Overview(w http.ResponseWriter) {
	st, err := platform.LoadState(c.Paths())
	if err != nil || !st.Complete {
		platform.WriteErr(w, 503, "没有已完成的 Atom 安装")
		return
	}
	view := map[string]any{"version": st.Version, "online": false, "deployment": "container"}
	// A reset that began has taken this panel down with the rest: a panel that answers is a later one, which has
	// nothing to show of it.
	if job := c.CurrentJob(); job != nil && !(job.Done && job.Kind == "reset" && job.Phase == "reset") {
		view["job"] = job
	}
	platform.WriteResp(w, 200, view)
}
