// CAN workbench page state (Alpine.js component).
// The server streams the full workbench state over SSE; every action is a
// small JSON POST.
function workbench(ports) {
  return {
    ports,
    port: ports[0] || "",
    connected: false,
    state: { ports: [], rows: [], baseline: false, jobs: [], marks: [], rec: {} },
    filter: "",
    hideTx: false,
    error: "",
    // forms
    frame: "",
    periodMs: 100,
    sweep: { id_from: "000", id_to: "7FF", extended: false, template: "", rate: 200, repeat: 1 },
    note: "",
    recLabel: "",
    captures: [],
    openMark: null,
    es: null,

    init() {
      this.connect();
      this.loadCaptures();
      window.addEventListener("keydown", (e) => {
        const typing = ["INPUT", "TEXTAREA", "SELECT"].includes(e.target.tagName);
        if (!typing && e.key.toLowerCase() === "m" && !e.ctrlKey && !e.metaKey) {
          e.preventDefault();
          this.mark();
        }
      });
    },

    connect() {
      if (this.es) this.es.close();
      if (!this.port) return;
      this.es = new EventSource("/can/events?port=" + encodeURIComponent(this.port));
      this.es.onopen = () => (this.connected = true);
      this.es.onerror = () => (this.connected = false);
      this.es.onmessage = (ev) => (this.state = JSON.parse(ev.data));
    },

    get portStatus() {
      return this.state.ports.find((p) => p.Name === this.port) || {};
    },

    get rows() {
      const f = this.filter.trim().toUpperCase();
      return this.state.rows.filter(
        (r) => (!this.hideTx || r.dir !== "tx") && (!f || r.id.startsWith(f.replace(/^0X/, "")))
      );
    },

    get sweepTotal() {
      const from = parseInt(this.sweep.id_from, 16), to = parseInt(this.sweep.id_to, 16);
      if (isNaN(from) || isNaN(to) || to < from) return 0;
      const values = /xx/i.test(this.sweep.template) ? 256 : 1;
      return (to - from + 1) * values * Math.max(1, this.sweep.repeat | 0);
    },

    get sweepDuration() {
      const s = this.sweepTotal / Math.max(1, this.sweep.rate | 0);
      if (s < 60) return s.toFixed(1) + " s";
      if (s < 3600) return (s / 60).toFixed(1) + " min";
      return (s / 3600).toFixed(1) + " h";
    },

    async post(url, body) {
      this.error = "";
      try {
        const res = await fetch(url, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(body || {}),
        });
        const data = await res.json();
        if (!res.ok) throw new Error(data.error || res.statusText);
        return data;
      } catch (e) {
        this.error = e.message;
        return null;
      }
    },

    send() { return this.post("/api/can/send", { port: this.port, frame: this.frame }); },
    periodic() {
      return this.post("/api/can/periodic", { port: this.port, frame: this.frame, period_ms: Number(this.periodMs) });
    },
    startSweep() {
      return this.post("/api/can/sweep", {
        port: this.port, ...this.sweep, rate: Number(this.sweep.rate), repeat: Number(this.sweep.repeat),
      });
    },
    stop(id) { return this.post(`/api/can/jobs/${id}/stop`); },
    stopAll() { return this.post("/api/can/stop-all"); },
    clearJobs() { return this.post("/api/can/jobs/clear"); },
    setBaseline() { return this.post("/api/can/baseline", { port: this.port }); },
    clearBaseline() { return this.post("/api/can/baseline/clear", { port: this.port }); },
    clearSniffer() { return this.post("/api/can/clear", { port: this.port }); },
    async mark() {
      const m = await this.post("/api/can/mark", { note: this.note });
      if (m) { this.note = ""; this.openMark = m.time; }
    },
    clearMarks() { return this.post("/api/can/marks/clear"); },
    async startRec() {
      if (await this.post("/api/can/record/start", { port: this.port, label: this.recLabel })) this.recLabel = "";
    },
    async stopRec() {
      await this.post("/api/can/record/stop");
      this.loadCaptures();
    },
    async loadCaptures() {
      const res = await fetch("/api/can/captures");
      this.captures = (await res.json()) || [];
    },

    // Click a sniffer row to load it into the sender.
    useRow(r) { this.frame = r.id + "#" + r.bytes.join(""); },

    byteClass(r, i) {
      if (r.diff[i]) return "bg-fuchsia-500/30 text-fuchsia-100";
      if (r.changed[i]) return "bg-amber-400/25 text-amber-100";
      return "text-zinc-300";
    },
    bits(b) { return parseInt(b, 16).toString(2).padStart(8, "0"); },
    progress(j) { return j.total ? Math.min(100, (100 * j.sent) / j.total) : 0; },
    fmtTime(t) { return new Date(t).toLocaleTimeString(); },
    fmtSize(n) { return n < 1024 ? n + " B" : n < 1048576 ? (n / 1024).toFixed(1) + " KB" : (n / 1048576).toFixed(1) + " MB"; },
  };
}
