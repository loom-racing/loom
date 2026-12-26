package main

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"sync/atomic"

	"github.com/loom-racing/loom/sdk"
)

//go:embed page.html
var pageHTML []byte

// page shows the light and has a button to try it. Links in page.html are
// relative because loom serves this under /m/<module name>/.
func page(on, test *atomic.Bool) sdk.Page {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		sdk.UseLayout(w) // inside loom's own page; without it, sent as is
		w.Write(pageHTML)
	})
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"on": on.Load(), "test": test.Load()})
	})
	mux.HandleFunc("POST /test", func(w http.ResponseWriter, r *http.Request) {
		test.Store(r.FormValue("on") == "1")
		w.WriteHeader(http.StatusNoContent)
	})
	return sdk.Page{Title: "Shift light", Handler: mux}
}
