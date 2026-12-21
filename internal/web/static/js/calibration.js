// Calibration page: one Alpine component for all axes. Live values come
// from the signal SSE stream; edits are saved (debounced) as they happen.

// Same math as internal/calib (Normalize + Shape), for the live preview.
function calNormalize(c, raw) {
  if (c.raw_max === c.raw_min) return 0;
  let n = (raw - c.raw_min) / (c.raw_max - c.raw_min);
  if (c.invert) n = 1 - n;
  n = Math.min(1, Math.max(0, n));
  const lo = c.deadzone_low, hi = c.deadzone_high;
  if (n <= lo) return 0;
  if (n >= 1 - hi) return 1;
  return (n - lo) / (1 - lo - hi);
}

function calPoints(c) {
  let pts = (c.curve || []).map((p) => [p[0], p[1]]);
  if (!pts.length || pts[0][0] > 0) pts.unshift([0, 0]);
  if (pts[pts.length - 1][0] < 1) pts.push([1, 1]);
  return pts;
}

function calShape(c, n) {
  if (!c.curve || !c.curve.length) return n;
  const pts = calPoints(c);
  for (let i = 1; i < pts.length; i++) {
    if (n <= pts[i][0]) {
      const [x0, y0] = pts[i - 1], [x1, y1] = pts[i];
      const t = x1 === x0 ? 1 : (n - x0) / (x1 - x0);
      return Math.min(1, Math.max(0, y0 + t * (y1 - y0)));
    }
  }
  return pts[pts.length - 1][1];
}

const CURVE_PRESETS = {
  Linear: [],
  Progressive: [[0.5, 0.25]],
  Aggressive: [[0.5, 0.75]],
  "S-curve": [[0.25, 0.1], [0.75, 0.9]],
};

function calibration(axes, initialCal) {
  return {
    axes,
    cal: initialCal || {}, // axis -> calibration (server shape)
    raw: {},          // axis -> latest raw value
    out: {},          // axis -> latest output (from loom)
    seenAt: {},       // axis -> last update time (ms)
    learning: {},     // axis -> {min, max} while learning the range
    status: {},       // axis -> "saved" | "saving" | error text
    timers: {},
    drag: null,       // {axis, index}
    presets: CURVE_PRESETS,
    now: Date.now(),

    init() {
      for (const a of this.axes) {
        this.seenAt[a] = 0;
        this.raw[a] = undefined;
        this.out[a] = undefined;
      }
      const filter = this.axes.map((a) => `input.${a},input.${a}.raw`).join(",");
      const es = new EventSource("/events?filter=" + encodeURIComponent(filter));
      es.onmessage = (ev) => this.onValues(JSON.parse(ev.data));
      setInterval(() => (this.now = Date.now()), 250);
      window.addEventListener("pointerup", () => this.endDrag());
    },

    onValues(vals) {
      const t = Date.now();
      for (const [name, v] of Object.entries(vals)) {
        const value = parseFloat(v);
        const m = name.match(/^input\.(.+?)(\.raw)?$/);
        if (!m || !this.axes.includes(m[1])) continue;
        const axis = m[1];
        if (m[2]) {
          this.raw[axis] = value;
          this.seenAt[axis] = t;
          const l = this.learning[axis];
          if (l) {
            l.min = Math.min(l.min, value);
            l.max = Math.max(l.max, value);
          }
        } else {
          this.out[axis] = value;
        }
      }
    },

    live(axis) { return this.seenAt[axis] && this.now - this.seenAt[axis] < 1000; },

    // --- editing ---
    changed(axis) {
      this.status[axis] = "saving";
      clearTimeout(this.timers[axis]);
      this.timers[axis] = setTimeout(() => this.save(axis), 250);
    },

    async save(axis) {
      const c = this.cal[axis];
      const body = {
        ...c,
        raw_min: Number(c.raw_min), raw_max: Number(c.raw_max),
        deadzone_low: Number(c.deadzone_low), deadzone_high: Number(c.deadzone_high),
        smoothing_ms: Number(c.smoothing_ms),
      };
      const res = await fetch("/api/calib/" + encodeURIComponent(axis), {
        method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body),
      });
      const data = await res.json();
      this.status[axis] = res.ok ? "saved" : data.error;
    },

    startLearn(axis) {
      const r = this.raw[axis] ?? 0;
      this.learning[axis] = { min: r, max: r };
    },
    finishLearn(axis) {
      const l = this.learning[axis];
      delete this.learning[axis];
      if (!l || l.max - l.min < 1) {
        this.status[axis] = "range too small: move the control through its full travel";
        return;
      }
      const c = this.cal[axis];
      // Keep the orientation: if the sensor reads high at rest, invert.
      c.raw_min = l.min;
      c.raw_max = l.max;
      this.changed(axis);
    },

    setPreset(axis, name) {
      this.cal[axis].curve = this.presets[name].map((p) => [...p]);
      this.changed(axis);
    },

    // --- curve editor (SVG, 0..1 mapped to a 200x200 box, y up) ---
    size: 200,
    sx(x) { return x * this.size; },
    sy(y) { return (1 - y) * this.size; },
    curvePath(axis) {
      const c = this.cal[axis];
      if (!c) return "";
      const steps = [];
      for (let i = 0; i <= 100; i++) {
        const x = i / 100;
        steps.push(`${this.sx(x).toFixed(1)},${this.sy(calShape(c, x)).toFixed(1)}`);
      }
      return "M" + steps.join(" L");
    },
    dot(axis) {
      const c = this.cal[axis];
      if (!c || this.raw[axis] === undefined) return null;
      const n = calNormalize(c, this.raw[axis]);
      return { x: this.sx(n), y: this.sy(calShape(c, n)) };
    },
    svgPoint(ev) {
      const r = ev.currentTarget.closest("svg").getBoundingClientRect();
      const x = Math.min(1, Math.max(0, (ev.clientX - r.left) / r.width));
      const y = Math.min(1, Math.max(0, 1 - (ev.clientY - r.top) / r.height));
      return [Math.round(x * 100) / 100, Math.round(y * 100) / 100];
    },
    // Points are plain SVG built by pointsSvg (Alpine templates do not work
    // inside SVG); events are delegated from the <svg> via data-i.
    pointsSvg(axis) {
      const c = this.cal[axis];
      if (!c) return "";
      return c.curve.map((p, i) =>
        `<circle data-i="${i}" cx="${this.sx(p[0])}" cy="${this.sy(p[1])}" r="5" class="cursor-grab fill-zinc-950 stroke-amber-300" stroke-width="2"></circle>`
      ).join("");
    },
    pointIndex(ev) {
      const i = ev.target.dataset && ev.target.dataset.i;
      return i === undefined ? -1 : Number(i);
    },
    pointerDown(axis, ev) {
      const i = this.pointIndex(ev);
      if (i >= 0 && ev.button === 0) this.startDrag(axis, i, ev);
    },
    contextMenu(axis, ev) {
      const i = this.pointIndex(ev);
      if (i >= 0) this.removePoint(axis, i);
    },
    addPoint(axis, ev) {
      if (this.pointIndex(ev) >= 0) return;
      const [x, y] = this.svgPoint(ev);
      const c = this.cal[axis];
      if (c.curve.some((p) => Math.abs(p[0] - x) < 0.02)) return;
      c.curve.push([x, y]);
      c.curve.sort((a, b) => a[0] - b[0]);
      this.changed(axis);
    },
    removePoint(axis, i) {
      this.cal[axis].curve.splice(i, 1);
      this.changed(axis);
    },
    startDrag(axis, i, ev) {
      ev.target.setPointerCapture?.(ev.pointerId);
      this.drag = { axis, index: i };
    },
    onDrag(axis, ev) {
      if (!this.drag || this.drag.axis !== axis) return;
      const c = this.cal[axis];
      const i = this.drag.index;
      let [x, y] = this.svgPoint(ev);
      // Keep x strictly between the neighbours.
      const lo = i > 0 ? c.curve[i - 1][0] + 0.01 : 0;
      const hi = i < c.curve.length - 1 ? c.curve[i + 1][0] - 0.01 : 1;
      x = Math.min(hi, Math.max(lo, x));
      c.curve[i] = [x, y];
    },
    endDrag() {
      if (this.drag) {
        this.changed(this.drag.axis);
        this.drag = null;
      }
    },

    // --- display helpers ---
    pct(v) { return v === undefined ? "–" : (v * 100).toFixed(1) + "%"; },
    rawPos(axis) {
      const c = this.cal[axis], r = this.raw[axis];
      if (!c || r === undefined) return 0;
      const lo = Math.min(c.raw_min, c.raw_max), hi = Math.max(c.raw_min, c.raw_max);
      const span = (hi - lo) * 1.1 || 1;
      return Math.min(100, Math.max(0, ((r - lo + span * 0.05) / span) * 100));
    },
    rangeBox(axis) {
      const c = this.cal[axis];
      if (!c) return "";
      return `left:${(0.05 / 1.1) * 100}%;width:${(1 / 1.1) * 100}%`;
    },
  };
}
