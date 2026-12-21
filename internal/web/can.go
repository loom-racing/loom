package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/loom-racing/loom/internal/can"
	"github.com/loom-racing/loom/internal/workbench"
)

// canRoutes registers the CAN workbench page and its JSON API.
func (s *Server) canRoutes(mux *http.ServeMux) {
	wb := func() *workbench.Workbench { w, _ := s.d.Workbench(); return w }

	mux.HandleFunc("GET /can", func(w http.ResponseWriter, r *http.Request) {
		var ports []string
		for _, p := range s.d.CAN().Ports() {
			ports = append(ports, p.Name())
		}
		s.render(w, "can", map[string]any{"Page": "can", "Ports": ports})
	})

	mux.HandleFunc("GET /can/events", s.canEvents)

	mux.HandleFunc("POST /api/can/send", jsonHandler(func(r *http.Request, req struct {
		Port, Frame string
	}) (any, error) {
		f, err := can.ParseFrame(req.Frame)
		if err != nil {
			return nil, err
		}
		return nil, wb().SendOnce(req.Port, f)
	}))

	mux.HandleFunc("POST /api/can/periodic", jsonHandler(func(r *http.Request, req struct {
		Port, Frame string
		PeriodMs    float64 `json:"period_ms"`
	}) (any, error) {
		f, err := can.ParseFrame(req.Frame)
		if err != nil {
			return nil, err
		}
		id, err := wb().StartPeriodic(req.Port, f, time.Duration(req.PeriodMs*float64(time.Millisecond)))
		return map[string]int{"job": id}, err
	}))

	mux.HandleFunc("POST /api/can/sweep", jsonHandler(func(r *http.Request, req struct {
		Port     string
		IDFrom   string `json:"id_from"`
		IDTo     string `json:"id_to"`
		Extended bool
		Template string
		Rate     int
		Repeat   int
	}) (any, error) {
		from, err := can.ParseID(req.IDFrom)
		if err != nil {
			return nil, err
		}
		to, err := can.ParseID(req.IDTo)
		if err != nil {
			return nil, err
		}
		id, err := wb().StartSweep(req.Port, workbench.SweepSpec{
			IDFrom: from, IDTo: to, Extended: req.Extended,
			Template: req.Template, Rate: req.Rate, Repeat: req.Repeat,
		})
		return map[string]int{"job": id}, err
	}))

	mux.HandleFunc("POST /api/can/jobs/{id}/stop", jsonHandler(func(r *http.Request, _ struct{}) (any, error) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		return nil, wb().Stop(id)
	}))
	mux.HandleFunc("POST /api/can/stop-all", jsonHandler(func(r *http.Request, _ struct{}) (any, error) {
		wb().StopAll()
		return nil, nil
	}))
	mux.HandleFunc("POST /api/can/jobs/clear", jsonHandler(func(r *http.Request, _ struct{}) (any, error) {
		wb().RemoveFinished()
		return nil, nil
	}))

	sniffer := func(action func(*workbench.Sniffer)) http.HandlerFunc {
		return jsonHandler(func(r *http.Request, req struct{ Port string }) (any, error) {
			sn, err := wb().Sniffer(req.Port)
			if err != nil {
				return nil, err
			}
			action(sn)
			return nil, nil
		})
	}
	mux.HandleFunc("POST /api/can/baseline", sniffer((*workbench.Sniffer).SetBaseline))
	mux.HandleFunc("POST /api/can/baseline/clear", sniffer((*workbench.Sniffer).ClearBaseline))
	mux.HandleFunc("POST /api/can/clear", sniffer((*workbench.Sniffer).Clear))

	mux.HandleFunc("POST /api/can/mark", jsonHandler(func(r *http.Request, req struct{ Note string }) (any, error) {
		return wb().AddMark(req.Note), nil
	}))
	mux.HandleFunc("POST /api/can/marks/clear", jsonHandler(func(r *http.Request, _ struct{}) (any, error) {
		wb().ClearMarks()
		return nil, nil
	}))

	rec := func() *workbench.Recorder { return wb().Recorder() }
	mux.HandleFunc("POST /api/can/record/start", jsonHandler(func(r *http.Request, req struct{ Port, Label string }) (any, error) {
		name, err := rec().Start(req.Port, req.Label)
		return map[string]string{"name": name}, err
	}))
	mux.HandleFunc("POST /api/can/record/stop", jsonHandler(func(r *http.Request, _ struct{}) (any, error) {
		return nil, rec().Stop()
	}))
	mux.HandleFunc("GET /api/can/captures", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, rec().List())
	})
	mux.HandleFunc("GET /captures/{name}", func(w http.ResponseWriter, r *http.Request) {
		path, err := rec().Path(r.PathValue("name"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", r.PathValue("name")))
		http.ServeFile(w, r, path)
	})
}

// canEvents streams the whole workbench state for one port at 10 Hz.
func (s *Server) canEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	// The stream is bound to one workbench; when a config reload replaces
	// it the stream ends and EventSource reconnects to the new one.
	wb, replaced := s.d.Workbench()
	sn, err := wb.Sniffer(r.URL.Query().Get("port"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")

	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		var ports []can.Status
		for _, p := range s.d.CAN().Ports() {
			ports = append(ports, p.Status())
		}
		rows, baseline := sn.View(time.Now())
		b, _ := json.Marshal(map[string]any{
			"ports": ports, "rows": rows, "baseline": baseline,
			"jobs": wb.Jobs(), "marks": wb.Marks(), "rec": wb.Recorder().Status(),
		})
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return
		}
		fl.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-replaced:
			return
		case <-tick.C:
		}
	}
}

// jsonHandler decodes a JSON request body into Req and writes the result
// (or {"error": ...} with status 400) as JSON.
func jsonHandler[Req any](h func(*http.Request, Req) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if r.ContentLength != 0 {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request: " + err.Error()})
				return
			}
		}
		res, err := h(r, req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if res == nil {
			res = map[string]bool{"ok": true}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
