package web

import (
	"net/http"
	"slices"

	"github.com/loom-racing/loom/internal/calib"
)

// calibratedAxes lists the axes of every input.calibrate module in config.
func (s *Server) calibratedAxes() []string {
	var axes []string
	for _, m := range s.d.Config().Modules {
		if m.Type != "input.calibrate" || !m.IsEnabled() {
			continue
		}
		var opts struct {
			Axes []string `toml:"axes"`
		}
		if s.d.Config().DecodeOptions(m, &opts) == nil {
			for _, a := range opts.Axes {
				if !slices.Contains(axes, a) {
					axes = append(axes, a)
				}
			}
		}
	}
	return axes
}

// calibrations returns the calibration of every configured axis (defaults
// for uncalibrated ones), shaped for the page's JavaScript.
func (s *Server) calibrations() map[string]calib.Axis {
	out := map[string]calib.Axis{}
	for _, a := range s.calibratedAxes() {
		cal, _ := s.d.Calib.Get(a)
		if cal.Curve == nil {
			cal.Curve = [][]float64{}
		}
		out[a] = cal
	}
	return out
}

func (s *Server) calibRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /calibration", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, "calibration", map[string]any{
			"Page": "calibration", "Axes": s.calibratedAxes(), "Cal": s.calibrations(),
		})
	})

	mux.HandleFunc("GET /api/calib", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.calibrations())
	})

	mux.HandleFunc("POST /api/calib/{axis}", jsonHandler(func(r *http.Request, a calib.Axis) (any, error) {
		return nil, s.d.Calib.Set(r.PathValue("axis"), a)
	}))
}
