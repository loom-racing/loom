package web

import (
	"net/http"

	"github.com/loom-racing/loom/internal/module"
)

func (s *Server) configRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /config", func(w http.ResponseWriter, r *http.Request) {
		text, path, err := s.d.ConfigText()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.render(w, "config", map[string]any{
			"Page": "config", "Text": text, "Path": path,
			"Builtin": s.d.Config().Path == "", "Managed": s.d.ConfigManaged(), "Types": module.Types(), "Plugins": s.d.Plugins(), "PluginDir": s.d.PluginDirs[0],
		})
	})
	type req struct{ Text string }
	mux.HandleFunc("POST /api/config/validate", jsonHandler(func(r *http.Request, q req) (any, error) {
		cfg, warnings, err := s.d.ValidateConfig(q.Text)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "warnings": warnings, "modules": len(cfg.Modules), "can": len(cfg.CAN)}, nil
	}))
	mux.HandleFunc("POST /api/config", jsonHandler(func(r *http.Request, q req) (any, error) {
		warnings, err := s.d.ApplyConfig(q.Text)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "warnings": warnings}, nil
	}))
}
