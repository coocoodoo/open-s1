'use strict';
// 3D print view. Reads the cached toolpaths made by preview_model.go and draws every printed line
// as a solid bead: finished layers in the filament colour, the rest as a faint ghost.
// Plain WebGL2, no libraries, and nothing is drawn unless something changed.

const LINE_TYPES = [
  null,
  ['Outer wall', [1.0, 0.48, 0.2]], ['Inner wall', [1.0, 0.86, 0.28]], ['Overhang wall', [0.32, 0.42, 1.0]],
  ['Sparse infill', [0.75, 0.25, 0.22]], ['Solid infill', [0.62, 0.36, 0.86]], ['Top surface', [0.95, 0.3, 0.34]],
  ['Bottom surface', [0.42, 0.56, 0.9]], ['Bridge', [0.36, 0.62, 0.86]], ['Support', [0.3, 0.8, 0.36]],
  ['Support interface', [0.1, 0.6, 0.25]], ['Brim or skirt', [0.25, 0.62, 0.56]], ['Gap infill', [0.9, 0.9, 0.9]], ['Prime tower', [0.7, 0.85, 0.65]]
];
const HIDDEN_INSIDE = new Set([4, 5]); // infill: only visible near the layer being printed
const STRIDE = 20;

function parseModel(buf) {
  const dv = new DataView(buf);
  if (buf.byteLength < 12 || dv.getUint32(0, true) !== 0x4d31534f) throw new Error('Not a preview file');
  const hdrLen = dv.getUint32(8, true);
  const hdr = JSON.parse(new TextDecoder().decode(new Uint8Array(buf, 12, hdrLen)));
  let o = 12 + hdrLen;
  const lf = new Float32Array(buf, o, hdr.layers * 4), lu = new Uint32Array(buf, o, hdr.layers * 4);
  o += hdr.layers * 16;
  const ru = new Uint32Array(buf, o, hdr.runs * 3), rs = new Uint16Array(buf, o, hdr.runs * 6), rb = new Uint8Array(buf, o, hdr.runs * 12);
  o += hdr.runs * 12;
  const pts = new Int16Array(buf, o, hdr.points * 2);
  const runEnd = r => (r + 1 < hdr.runs ? ru[(r + 1) * 3] : hdr.points);

  const count = [0, 0];
  for (let r = 0; r < hdr.runs; r++) count[HIDDEN_INSIDE.has(rb[r * 12 + 10]) ? 1 : 0] += runEnd(r) - ru[r * 3] - 1;
  const sets = count.map(n => {
    const b = new ArrayBuffer(n * STRIDE);
    return { n, i16: new Int16Array(b), f32: new Float32Array(b), u16: new Uint16Array(b), u8: new Uint8Array(b), at: 0, start: new Uint32Array(hdr.layers + 1) };
  });
  const z = new Float32Array(hdr.layers), offset = new Float64Array(hdr.layers + 1), used = new Set();
  let run = 0;
  for (let l = 0; l < hdr.layers; l++) {
    z[l] = lf[l * 4];
    offset[l] = lu[l * 4 + 3];
    const h = lf[l * 4 + 1], endRun = l + 1 < hdr.layers ? lu[(l + 1) * 4 + 2] : hdr.runs;
    for (const s of sets) s.start[l] = s.at;
    for (; run < endRun; run++) {
      const type = rb[run * 12 + 10], s = sets[HIDDEN_INSIDE.has(type) ? 1 : 0];
      used.add(type);
      for (let p = ru[run * 3], e = runEnd(run) - 1; p < e; p++) {
        const k = s.at++, a = k * 10, c = k * STRIDE;
        s.i16[a] = pts[p * 2]; s.i16[a + 1] = pts[p * 2 + 1]; s.i16[a + 2] = pts[p * 2 + 2]; s.i16[a + 3] = pts[p * 2 + 3];
        s.f32[k * 5 + 2] = z[l];
        s.u16[a + 6] = rs[run * 6 + 4];
        s.u16[a + 7] = Math.min(65535, Math.round(h * 1000));
        s.u16[a + 8] = l;
        s.u8[c + 18] = type;
        s.u8[c + 19] = rb[run * 12 + 11] | 0;
      }
    }
  }
  for (const s of sets) s.start[hdr.layers] = s.at;
  offset[hdr.layers] = hdr.file_size || offset[hdr.layers - 1] || 0;
  return { hdr, z, offset, sets, used, layers: hdr.layers };
}

// One bead: five long faces and two caps. Each corner has a rounded and a flat normal; far away
// the flat one is used, because sub-pixel ridges would shimmer.
function beadMesh() {
  const ring = [[-0.5, 0.5], [-0.3, 1], [0.3, 1], [0.5, 0.5], [0.3, 0], [-0.3, 0]];
  const round = [[-1, 0], [-0.55, 0.83], [0.55, 0.83], [1, 0], [0.55, -0.83], [-0.55, -0.83]];
  const faces = [[0, 1, [-1, 0]], [1, 2, [0, 1]], [2, 3, [1, 0]], [3, 4, [1, 0]], [5, 0, [-1, 0]]];
  const v = [], idx = [];
  const add = (t, i, flat, along) => { v.push(t, ring[i][0], ring[i][1], round[i][0], round[i][1], flat[0], flat[1], along); return v.length / 8 - 1; };
  for (const [a, b, flat] of faces) {
    const q = [add(0, a, flat, 0), add(1, a, flat, 0), add(1, b, flat, 0), add(0, b, flat, 0)];
    idx.push(q[0], q[1], q[2], q[0], q[2], q[3]);
  }
  for (const t of [0, 1]) {
    const c = ring.map((_, i) => add(t, i, [0, 0], t ? 1 : -1));
    for (let i = 1; i < 5; i++) idx.push(c[0], c[i], c[i + 1]);
  }
  return { v: new Float32Array(v), idx: new Uint16Array(idx) };
}

const BEAD_VS = `#version 300 es
precision highp float;
layout(location=0) in vec3 aPos;      // along 0..1, across, up 0..1
layout(location=1) in vec2 aRound;
layout(location=2) in vec3 aFlat;     // across, up, along
layout(location=3) in vec4 iSeg;      // ax ay bx by in 1/100 mm
layout(location=4) in float iZ;
layout(location=5) in vec2 iSize;     // width 1/100 mm, height 1/1000 mm
layout(location=6) in float iLayer;
layout(location=7) in vec2 iKind;     // type, tool
uniform mat4 uView, uProj;
uniform float uPxPerMm;               // screen pixels per mm at distance 1
uniform vec3 uTool[16];
uniform vec3 uType[14];
uniform bool uByType;
uniform float uNow;                   // layer being printed: drawn a little brighter
out vec3 vN; out vec3 vColor; out float vGlow;
void main() {
  vec2 a = iSeg.xy * 0.01, b = iSeg.zw * 0.01;
  float w = iSize.x * 0.01, h = iSize.y * 0.001;
  vec2 d = b - a; float len = max(length(d), 1e-4); d /= len;
  vec2 n = vec2(-d.y, d.x);
  // Reach half a line past the ends so corners close.
  vec2 p = mix(a - d * w * 0.42, b + d * w * 0.42, aPos.x) + n * aPos.y * w;
  vec4 view = uView * vec4(p, iZ - h * (1.0 - aPos.z), 1.0);
  gl_Position = uProj * view;
  float px = h * uPxPerMm / max(-view.z, 1.0);
  vec2 cross2 = normalize(mix(aFlat.xy, aRound, smoothstep(2.0, 6.0, px)) + vec2(1e-5));
  vec3 world = aFlat.z != 0.0 ? vec3(d * aFlat.z, 0.0) : vec3(n * cross2.x, cross2.y);
  vN = world;
  vColor = uByType ? uType[int(iKind.x)] : uTool[int(iKind.y) & 15];
  vGlow = iLayer == uNow ? 1.0 : 0.0;
}`;

const BEAD_FS = `#version 300 es
precision highp float;
in vec3 vN; in vec3 vColor; in float vGlow;
uniform vec3 uEye;                    // direction to the camera, horizontal turn only
uniform vec4 uGhost;                  // rgb and opacity; opacity 0 means solid
out vec4 o;
void main() {
  vec3 n = normalize(vN);
  // The light turns with the camera, so the part never goes dark.
  vec3 right = normalize(vec3(-uEye.y, uEye.x, 0.0)), front = normalize(vec3(uEye.xy, 0.0));
  float key = max(0.0, dot(n, normalize(front * 0.55 - right * 0.45 + vec3(0, 0, 0.75))));
  float fill = max(0.0, dot(n, normalize(front * 0.4 + right * 0.85 + vec3(0, 0, 0.35))));
  float l = 0.30 + 0.66 * key + 0.20 * fill;
  vec3 base = uGhost.a > 0.0 ? uGhost.rgb : vColor;
  vec3 c = base * l + vec3(0.16) * pow(key, 12.0) * (uGhost.a > 0.0 ? 0.0 : 1.0);
  c = mix(c, c * 1.15 + 0.12, vGlow);
  o = vec4(c, uGhost.a > 0.0 ? uGhost.a : 1.0);
}`;

const FLAT_VS = `#version 300 es
precision highp float;
layout(location=0) in vec3 aPos;
uniform mat4 uView, uProj; uniform vec3 uAt; uniform float uScale;
out vec3 vP;
void main() { vP = aPos; gl_Position = uProj * uView * vec4(aPos * uScale + uAt, 1.0); }`;

const FLAT_FS = `#version 300 es
precision highp float;
in vec3 vP; uniform vec3 uColor, uLine; uniform bool uPlate; uniform vec2 uBed; out vec4 o;
float grid(vec2 p, float s) {
  vec2 g = abs(fract(p / s - 0.5) - 0.5) / fwidth(p / s);
  return 1.0 - min(min(g.x, g.y), 1.0);
}
void main() {
  if (!uPlate) { o = vec4(uColor * (0.72 + 0.5 * vP.z / 14.0), 1.0); return; }
  float g = max(grid(vP.xy, 10.0) * 0.35, grid(vP.xy, 50.0));
  vec2 e = min(vP.xy, uBed - vP.xy) / fwidth(vP.xy);
  g = max(g, 1.0 - clamp(min(e.x, e.y) - 1.0, 0.0, 1.0));
  o = vec4(mix(uColor, uLine, g), 1.0);
}`;

function m4mul(a, b) {
  const o = new Float32Array(16);
  for (let c = 0; c < 4; c++) for (let r = 0; r < 4; r++) o[c * 4 + r] = a[r] * b[c * 4] + a[4 + r] * b[c * 4 + 1] + a[8 + r] * b[c * 4 + 2] + a[12 + r] * b[c * 4 + 3];
  return o;
}

class ModelView {
  constructor(canvas) {
    this.canvas = canvas;
    this.bed = [250, 250];
    this.model = null;
    this.tools = [[0.23, 0.78, 0.67]];
    this.byType = false;
    this.layer = -1;      // last layer shown solid, 0-based; -1 = everything
    this.ghost = true;
    this.head = null;
    this.reset(false);
    this.fit();
    this.gl = canvas.getContext('webgl2', { antialias: true, alpha: true, premultipliedAlpha: false, powerPreference: 'low-power' });
    this.ok = !!this.gl;
    if (!this.ok) return;
    this.setup();
    canvas.addEventListener('webglcontextlost', e => { e.preventDefault(); this.ok = false; });
    canvas.addEventListener('webglcontextrestored', () => { this.ok = true; this.setup(); if (this.model) this.upload(); this.draw(); });
    this.controls();
    new ResizeObserver(() => this.draw()).observe(canvas);
  }

  static async fetch(key) {
    const cache = ModelView.cache || (ModelView.cache = new Map());
    if (cache.has(key)) return cache.get(key);
    const job = fetch(`/opens1/preview/file/${key}.osm`).then(r => {
      if (!r.ok) throw new Error('No 3D data');
      return r.arrayBuffer();
    }).then(parseModel);
    cache.set(key, job);
    job.catch(() => cache.delete(key));
    while (cache.size > 3) cache.delete(cache.keys().next().value);
    return job;
  }

  program(vs, fs) {
    const gl = this.gl, p = gl.createProgram();
    for (const [t, src] of [[gl.VERTEX_SHADER, vs], [gl.FRAGMENT_SHADER, fs]]) {
      const s = gl.createShader(t);
      gl.shaderSource(s, src); gl.compileShader(s);
      if (!gl.getShaderParameter(s, gl.COMPILE_STATUS) && !gl.isContextLost()) throw new Error(gl.getShaderInfoLog(s));
      gl.attachShader(p, s);
    }
    gl.linkProgram(p);
    const u = {};
    for (let i = 0, n = gl.getProgramParameter(p, gl.ACTIVE_UNIFORMS); i < n; i++) {
      const name = gl.getActiveUniform(p, i).name;
      u[name.replace('[0]', '')] = gl.getUniformLocation(p, name);
    }
    return { p, u };
  }

  setup() {
    const gl = this.gl;
    this.bead = this.program(BEAD_VS, BEAD_FS);
    this.flat = this.program(FLAT_VS, FLAT_FS);
    const m = beadMesh();
    this.meshV = gl.createBuffer(); gl.bindBuffer(gl.ARRAY_BUFFER, this.meshV); gl.bufferData(gl.ARRAY_BUFFER, m.v, gl.STATIC_DRAW);
    this.meshI = gl.createBuffer(); gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, this.meshI); gl.bufferData(gl.ELEMENT_ARRAY_BUFFER, m.idx, gl.STATIC_DRAW);
    this.meshN = m.idx.length;
    const [w, h] = this.bed;
    this.plate = this.flatMesh([0, 0, 0, w, 0, 0, w, h, 0, 0, 0, 0, w, h, 0, 0, h, 0]);
    const cone = [];
    for (let i = 0; i < 20; i++) {
      const a = i / 20 * Math.PI * 2, b = (i + 1) / 20 * Math.PI * 2;
      cone.push(0, 0, 0, Math.cos(a) * 4, Math.sin(a) * 4, 9, Math.cos(b) * 4, Math.sin(b) * 4, 9);
      cone.push(0, 0, 9, Math.cos(a) * 4, Math.sin(a) * 4, 9, Math.cos(b) * 4, Math.sin(b) * 4, 9);
    }
    this.cone = this.flatMesh(cone);
    this.vaos = null;
  }

  flatMesh(v) {
    const gl = this.gl, vao = gl.createVertexArray(), b = gl.createBuffer();
    gl.bindVertexArray(vao);
    gl.bindBuffer(gl.ARRAY_BUFFER, b); gl.bufferData(gl.ARRAY_BUFFER, new Float32Array(v), gl.STATIC_DRAW);
    gl.enableVertexAttribArray(0); gl.vertexAttribPointer(0, 3, gl.FLOAT, false, 0, 0);
    gl.bindVertexArray(null);
    return { vao, n: v.length / 3 };
  }

  setModel(model) {
    const first = this.model !== model;
    this.model = model;
    if (!this.ok || !model) { this.draw(); return; }
    if (first) { this.upload(); this.fit(); }
    this.draw();
  }

  upload() {
    const gl = this.gl;
    if (this.vaos) for (const v of this.vaos) { gl.deleteVertexArray(v.vao); gl.deleteBuffer(v.buf); }
    this.vaos = this.model.sets.map(s => {
      const vao = gl.createVertexArray(), buf = gl.createBuffer();
      gl.bindVertexArray(vao);
      gl.bindBuffer(gl.ARRAY_BUFFER, this.meshV);
      for (const [loc, n, off] of [[0, 3, 0], [1, 2, 12], [2, 3, 20]]) { gl.enableVertexAttribArray(loc); gl.vertexAttribPointer(loc, n, gl.FLOAT, false, 32, off); }
      gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, this.meshI);
      gl.bindBuffer(gl.ARRAY_BUFFER, buf);
      gl.bufferData(gl.ARRAY_BUFFER, s.u8, gl.STATIC_DRAW);
      for (let i = 3; i < 8; i++) { gl.enableVertexAttribArray(i); gl.vertexAttribDivisor(i, 1); }
      gl.bindVertexArray(null);
      return { vao, buf, set: s };
    });
  }

  // WebGL has no "first instance", so the pointers move instead.
  beads(v, from, to) {
    if (to <= from) return;
    const gl = this.gl, o = from * STRIDE;
    gl.bindVertexArray(v.vao);
    gl.bindBuffer(gl.ARRAY_BUFFER, v.buf);
    gl.vertexAttribPointer(3, 4, gl.SHORT, false, STRIDE, o);
    gl.vertexAttribPointer(4, 1, gl.FLOAT, false, STRIDE, o + 8);
    gl.vertexAttribPointer(5, 2, gl.UNSIGNED_SHORT, false, STRIDE, o + 12);
    gl.vertexAttribPointer(6, 1, gl.UNSIGNED_SHORT, false, STRIDE, o + 16);
    gl.vertexAttribPointer(7, 2, gl.UNSIGNED_BYTE, false, STRIDE, o + 18);
    gl.drawElementsInstanced(gl.TRIANGLES, this.meshN, gl.UNSIGNED_SHORT, 0, to - from);
  }

  setColors(list) {
    if (!list || !list.length) return;
    this.tools = list.map(c => {
      const lift = Math.max(0, 78 - Math.max(...c)); // black filament stays readable
      return c.map(v => Math.min(255, v + lift) / 255);
    });
    this.draw();
  }

  setLayer(layer, frac = 1) { if (layer !== this.layer || frac !== this.frac) { this.layer = layer; this.frac = frac; this.draw(); } }
  setHead(p) { this.head = p; this.draw(); }

  reset(redraw = true) {
    this.yaw = -0.62; this.pitch = 0.52; this.zoom = 1; this.pan = [0, 0];
    if (redraw) { this.fit(); this.draw(); }
  }

  fit() {
    const h = this.model && this.model.hdr;
    const min = h ? h.min : [0, 0, 0], max = h ? h.max : [250, 250, 60];
    this.target = [0, 1, 2].map(i => (min[i] + max[i]) / 2);
    this.radius = Math.max(18, Math.hypot(max[0] - min[0], max[1] - min[1], max[2] - min[2]) / 2);
    this.zoom = 1; this.pan = [0, 0];
  }

  controls() {
    const c = this.canvas, active = new Map();
    let pinch = 0;
    c.style.touchAction = 'none';
    c.addEventListener('pointerdown', e => { c.setPointerCapture(e.pointerId); active.set(e.pointerId, [e.clientX, e.clientY]); pinch = 0; });
    const up = e => { active.delete(e.pointerId); pinch = 0; };
    c.addEventListener('pointerup', up); c.addEventListener('pointercancel', up);
    c.addEventListener('contextmenu', e => e.preventDefault());
    c.addEventListener('pointermove', e => {
      const was = active.get(e.pointerId);
      if (!was) return;
      const dx = e.clientX - was[0], dy = e.clientY - was[1];
      active.set(e.pointerId, [e.clientX, e.clientY]);
      const slide = (x, y) => { const k = this.distance() / c.clientHeight * 0.75; this.pan[0] -= x * k; this.pan[1] += y * k; };
      if (active.size >= 2) {
        const [a, b] = [...active.values()], d = Math.hypot(a[0] - b[0], a[1] - b[1]);
        if (pinch) this.zoom = Math.min(12, Math.max(0.35, this.zoom * d / pinch));
        pinch = d;
        slide(dx / 2, dy / 2);
      } else if (e.buttons & 6 || e.shiftKey) slide(dx, dy);
      // The part follows the pointer: the camera goes the other way around it.
      else { this.yaw -= dx * 0.008; this.pitch = Math.min(1.55, Math.max(-0.15, this.pitch + dy * 0.008)); }
      this.draw();
    });
    c.addEventListener('wheel', e => { e.preventDefault(); this.zoom = Math.min(12, Math.max(0.35, this.zoom * Math.exp(-e.deltaY * 0.0012))); this.draw(); }, { passive: false });
    c.addEventListener('dblclick', () => this.reset());
  }

  distance() {
    const aspect = this.canvas.clientWidth / Math.max(1, this.canvas.clientHeight);
    return this.radius / Math.sin(0.35) / Math.min(1, Math.max(0.45, aspect)) * 1.02 / this.zoom;
  }

  draw() {
    if (this.pending || !this.ok) return;
    this.pending = true;
    requestAnimationFrame(() => { this.pending = false; if (this.ok) this.paint(); });
  }

  paint() {
    const gl = this.gl, c = this.canvas, dpr = Math.min(2, window.devicePixelRatio || 1);
    const w = Math.round(c.clientWidth * dpr), h = Math.round(c.clientHeight * dpr);
    if (!w || !h) return;
    if (c.width !== w || c.height !== h) { c.width = w; c.height = h; }
    gl.viewport(0, 0, w, h);
    gl.clearColor(0, 0, 0, 0);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);
    gl.enable(gl.DEPTH_TEST); gl.disable(gl.CULL_FACE); gl.disable(gl.BLEND); gl.depthMask(true); gl.depthFunc(gl.LEQUAL);

    const dist = this.distance(), cp = Math.cos(this.pitch), sp = Math.sin(this.pitch), sy = Math.sin(this.yaw), cy = Math.cos(this.yaw);
    const eye = [sy * cp, -cy * cp, sp];            // from the target to the camera
    const right = [cy, sy, 0], upv = [-sy * sp, cy * sp, cp];
    const t = [0, 1, 2].map(i => this.target[i] + right[i] * this.pan[0] + upv[i] * this.pan[1]);
    const pos = t.map((v, i) => v + eye[i] * dist);
    const dot = (a, b) => a[0] * b[0] + a[1] * b[1] + a[2] * b[2];
    const view = new Float32Array([right[0], upv[0], eye[0], 0, right[1], upv[1], eye[1], 0, right[2], upv[2], eye[2], 0, -dot(right, pos), -dot(upv, pos), -dot(eye, pos), 1]);
    const f = 1 / Math.tan(0.35), near = Math.max(1, dist - this.radius * 2 - 260), far = dist + 900;
    const proj = new Float32Array([f * h / w, 0, 0, 0, 0, f, 0, 0, 0, 0, (far + near) / (near - far), -1, 0, 0, 2 * far * near / (near - far), 0]);
    const light = document.documentElement.getAttribute('data-theme') === 'light';

    const F = this.flat.u;
    gl.useProgram(this.flat.p);
    gl.uniformMatrix4fv(F.uView, false, view); gl.uniformMatrix4fv(F.uProj, false, proj);
    gl.uniform3f(F.uAt, 0, 0, -0.05); gl.uniform1f(F.uScale, 1); gl.uniform1i(F.uPlate, 1); gl.uniform2f(F.uBed, ...this.bed);
    if (light) { gl.uniform3f(F.uColor, 0.87, 0.88, 0.86); gl.uniform3f(F.uLine, 0.7, 0.72, 0.69); } else { gl.uniform3f(F.uColor, 0.135, 0.135, 0.14); gl.uniform3f(F.uLine, 0.3, 0.3, 0.31); }
    if (eye[2] > 0) { gl.bindVertexArray(this.plate.vao); gl.drawArrays(gl.TRIANGLES, 0, this.plate.n); }

    if (this.head) {
      gl.uniform3f(F.uAt, ...this.head); gl.uniform1i(F.uPlate, 0); gl.uniform3f(F.uColor, 0.95, 0.72, 0.3);
      gl.bindVertexArray(this.cone.vao); gl.drawArrays(gl.TRIANGLES, 0, this.cone.n);
    }

    const m = this.model;
    if (!m || !this.vaos) return;
    const B = this.bead.u, top = this.layer < 0 ? m.layers - 1 : Math.min(this.layer, m.layers - 1);
    gl.useProgram(this.bead.p);
    gl.uniformMatrix4fv(B.uView, false, view); gl.uniformMatrix4fv(B.uProj, false, proj);
    gl.uniform1f(B.uPxPerMm, h / 2 * f);
    const tools = new Float32Array(48);
    for (let i = 0; i < 16; i++) tools.set(this.tools[i % this.tools.length], i * 3);
    gl.uniform3fv(B.uTool, tools);
    gl.uniform3fv(B.uType, new Float32Array(LINE_TYPES.flatMap(t => (t ? t[1] : [0.6, 0.6, 0.6]))));
    gl.uniform1i(B.uByType, this.byType ? 1 : 0);
    gl.uniform3f(B.uEye, eye[0] / cp, eye[1] / cp, 0);
    gl.uniform1f(B.uNow, this.layer >= 0 && this.layer < m.layers ? top : -1);
    gl.uniform4f(B.uGhost, 0, 0, 0, 0);
    // The layer in progress is drawn up to the point the printer has reached.
    const part = (s, l) => s.start[l] + Math.round((s.start[l + 1] - s.start[l]) * (this.layer < 0 ? 1 : this.frac ?? 1));
    const [shell, fill] = this.vaos;
    this.beads(shell, 0, part(shell.set, top));
    this.beads(fill, fill.set.start[Math.max(0, m.used.has(6) || top < m.layers - 1 ? top - 24 : 0)], part(fill.set, top));

    if (this.ghost && this.layer >= 0 && top < m.layers - 1) {
      const from = part(shell.set, top), to = shell.set.start[m.layers];
      gl.uniform4f(B.uGhost, ...(light ? [0.45, 0.47, 0.45, 0.2] : [0.8, 0.82, 0.86, 0.16]));
      // Depth first, then only the nearest surface is blended: a clean ghost instead of a fog.
      gl.colorMask(false, false, false, false);
      this.beads(shell, from, to);
      gl.colorMask(true, true, true, true);
      gl.enable(gl.BLEND); gl.blendFuncSeparate(gl.SRC_ALPHA, gl.ONE_MINUS_SRC_ALPHA, gl.ONE, gl.ONE_MINUS_SRC_ALPHA); gl.depthMask(false);
      this.beads(shell, from, to);
      gl.disable(gl.BLEND); gl.depthMask(true);
    }
    gl.bindVertexArray(null);
  }
}
