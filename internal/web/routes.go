package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/loom-racing/loom/internal/launcher"
	"github.com/loom-racing/loom/internal/route"
)

// profileTabs is base, every known game, then any other saved profile.
func (s *Server) profileTabs() []map[string]string {
	tabs := []map[string]string{{"id": route.BaseProfile, "name": "Base (all games)"}}
	seen := map[string]bool{route.BaseProfile: true}
	for _, g := range launcher.Known {
		tabs = append(tabs, map[string]string{"id": g.ID, "name": g.Name})
		seen[g.ID] = true
	}
	for _, n := range s.d.Profiles.Names() {
		if !seen[n] {
			tabs = append(tabs, map[string]string{"id": n, "name": n})
		}
	}
	return tabs
}

func (s *Server) routeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /routing", func(w http.ResponseWriter, r *http.Request) {
		profiles := map[string][]route.Route{}
		for _, t := range s.profileTabs() {
			rs := s.d.Profiles.Get(t["id"])
			if rs == nil {
				rs = []route.Route{}
			}
			profiles[t["id"]] = rs
		}
		s.render(w, "routing", map[string]any{
			"Page": "routing", "Tabs": s.profileTabs(), "Profiles": profiles,
		})
	})

	mux.HandleFunc("POST /api/routes/{profile}", jsonHandler(func(r *http.Request, routes []route.Route) (any, error) {
		if routes == nil {
			routes = []route.Route{}
		}
		return nil, s.d.Profiles.Set(r.PathValue("profile"), routes)
	}))

	// check compiles an expression and evaluates it against current values,
	// for instant feedback while typing.
	mux.HandleFunc("POST /api/routes/check", jsonHandler(func(r *http.Request, req struct{ Expr string }) (any, error) {
		res := map[string]any{"deps": []string{}, "missing": []string{}}
		c, err := route.Compile(req.Expr)
		if err != nil {
			res["error"] = err.Error()
			return res, nil
		}
		res["deps"] = c.Deps
		vals := make([]float64, len(c.Deps))
		var missing []string
		for i, d := range c.Deps {
			if u, ok := s.d.Bus.Get(d); ok {
				vals[i] = u.Value
			} else {
				missing = append(missing, d)
			}
		}
		if len(missing) > 0 {
			res["missing"] = missing
			return res, nil
		}
		v, err := c.Eval(vals)
		if err != nil {
			res["error"] = err.Error()
		} else {
			res["value"] = v
		}
		return res, nil
	}))

	mux.HandleFunc("GET /routing/events", func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for {
			game := s.d.Router.Game()
			active := []string{route.BaseProfile}
			if game != "" && slices.Contains(s.d.Profiles.Names(), game) {
				active = append(active, game)
			}
			b, _ := json.Marshal(map[string]any{
				"game": game, "active": active, "status": s.d.Router.Status(),
			})
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
			fl.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
			}
		}
	})
}
