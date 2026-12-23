// Routing page: edit route profiles, see live values of active routes.
function routing(tabs, profiles) {
  return {
    tabs,
    profiles,               // profile id -> [route]
    tab: tabs[0].id,
    game: "",
    active: ["base"],
    status: {},             // route `to` -> live status (active routes only)
    dirty: false,
    error: "",
    saved: false,
    checks: {},             // row index -> check result
    checkTimers: {},

    init() {
      const es = new EventSource("/routing/events");
      es.onmessage = (ev) => {
        const d = JSON.parse(ev.data);
        this.game = d.game;
        this.active = d.active;
        this.status = Object.fromEntries((d.status || []).map((s) => [s.to, s]));
      };
      window.addEventListener("beforeunload", (e) => { if (this.dirty) e.preventDefault(); });
    },

    get rows() { return this.profiles[this.tab] || []; },
    isActive(id) { return this.active.includes(id); },

    selectTab(id) {
      if (this.dirty && !confirm("Discard unsaved changes?")) return;
      if (this.dirty) this.reload();
      this.tab = id;
      this.error = "";
      this.checks = {};
      this.dirty = false;
    },

    async reload() { location.reload(); },

    add() {
      this.profiles[this.tab].push({ to: "", expr: "", smoothing_ms: 0, settle_ms: 0, max_age_ms: 0, disabled: false, comment: "" });
      this.dirty = true;
    },
    remove(i) {
      this.profiles[this.tab].splice(i, 1);
      this.checks = {};
      this.dirty = true;
    },
    edited(i) {
      this.dirty = true;
      this.saved = false;
      clearTimeout(this.checkTimers[i]);
      this.checkTimers[i] = setTimeout(() => this.check(i), 200);
    },

    async check(i) {
      const r = this.rows[i];
      if (!r) return;
      const res = await fetch("/api/routes/check", {
        method: "POST", headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ expr: r.expr }),
      });
      this.checks[i] = await res.json();
    },

    async save() {
      this.error = "";
      const body = this.rows.map((r) => ({ ...r, smoothing_ms: Number(r.smoothing_ms) || 0, settle_ms: Number(r.settle_ms) || 0, max_age_ms: Number(r.max_age_ms) || 0 }));
      const res = await fetch("/api/routes/" + encodeURIComponent(this.tab), {
        method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body),
      });
      const data = await res.json();
      if (!res.ok) { this.error = data.error; return; }
      this.dirty = false;
      this.saved = true;
    },

    // Live value: from the router if this route is active, else the check.
    liveValue(r, i) {
      const s = this.status[r.to];
      // A base route replaced by the running game's profile.
      if (s && s.expr !== r.expr && this.tab === "base" && this.active.length > 1) return { overridden: true };
      if (s && s.expr === r.expr && this.isActive(this.tab)) {
        if (s.error) return { error: s.error };
        if (s.missing && s.missing.length) return { missing: s.missing };
        const extra = {};
        if (s.stale && s.stale.length) extra.stale = s.stale;
        if (s.pending !== null && s.pending !== undefined) extra.pending = s.pending;
        if (s.value !== null && s.value !== undefined) return { value: s.value, live: !extra.stale, ...extra };
        if (extra.stale) return extra;
      }
      const c = this.checks[i];
      if (!c) return {};
      if (c.error) return { error: c.error };
      if (c.missing && c.missing.length) return { missing: c.missing };
      return { value: c.value };
    },
    fmt(v) {
      if (v === undefined || v === null) return "";
      if (Number.isInteger(v)) return String(v);
      return Math.abs(v) >= 100 ? v.toFixed(1) : v.toFixed(3);
    },
    overridden(r) {
      return this.tab !== "base" && (this.profiles.base || []).some((b) => b.to === r.to);
    },
  };
}
