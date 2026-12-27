"""Draws the Kobra S1 as an SVG from a small 3D model: every part has real coordinates in mm and
goes through one perspective camera and one light, so nothing can be out of line.
Usage: python draw_printer.py <folder>...   (writes printer.svg and printer_lit.svg)
Uses only what the touchscreen's renderer (oksvg) supports: paths, linear and radial gradients
relative to the shape, opacity."""
import math, sys
import numpy as np

W, D, H = 400.0, 420.0, 462.0          # body, mm. X right, Y up, Z away from the viewer
YAW, PITCH, DIST = 0.330, 0.215, 2300.0 # from fitting the body corners in a product photo
VW, VH = 784.0, 910.0

_c = np.array([W / 2, H / 2 + 8, D / 2])
_fwd = np.array([-math.sin(YAW) * math.cos(PITCH), -math.sin(PITCH), math.cos(YAW) * math.cos(PITCH)])
_right = np.array([math.cos(YAW), 0, math.sin(YAW)])
_up = np.cross(_fwd, _right); _up = _up if _up[1] > 0 else -_up
EYE = _c - _fwd * DIST
LIGHT = np.array([-0.42, 0.72, -0.55]); LIGHT /= np.linalg.norm(LIGHT)

def raw(p):
    v = np.asarray(p, float) - EYE; return np.array([v @ _right, -(v @ _up)]) / (v @ _fwd)
SCALE, SHIFT = 1.0, np.zeros(2)
def proj(p): return raw(p) * SCALE + SHIFT
def fit(points, box):
    global SCALE, SHIFT
    q = np.array([raw(p) for p in points]); lo, hi = q.min(0), q.max(0)
    SCALE = min((box[2] - box[0]) / (hi[0] - lo[0]), (box[3] - box[1]) / (hi[1] - lo[1]))
    SHIFT = np.array([(box[0] + box[2]) / 2, (box[1] + box[3]) / 2]) - (lo + hi) / 2 * SCALE

def hexc(c): return '#%02X%02X%02X' % tuple(int(round(max(0, min(255, v)))) for v in c)
def rgb(h): return np.array([int(h[i:i + 2], 16) for i in (1, 3, 5)], float)
def mix(a, b, t): return rgb(a) * (1 - t) + rgb(b) * t
def metal(n, base='#A9ACB2'):
    """Brushed silver under one key light and a soft sky."""
    n = np.asarray(n, float); n = n / np.linalg.norm(n); view = -_fwd
    h = LIGHT + view; h /= np.linalg.norm(h)
    k = 0.40 + 0.52 * max(0, n @ LIGHT) + 0.12 * max(0, n[1]) + 0.34 * max(0, n @ h) ** 22
    return hexc(rgb(base) * k * 1.12 + 6)

def rrect(x0, y0, x1, y1, r, n=7):
    """Rounded rectangle as (x, y, outward nx, ny), counter-clockwise from the bottom right."""
    rs = r if isinstance(r, (list, tuple)) else [r] * 4   # BR, TR, TL, BL
    out = []
    for (cx, cy, a0), q in zip(((x1, y0, -90), (x1, y1, 0), (x0, y1, 90), (x0, y0, 180)), rs):
        sx, sy = (-1 if cx == x1 else 1), (-1 if cy == y1 else 1)
        for i in range(n + 1):
            a = math.radians(a0 + 90 * i / n); nx, ny = math.cos(a), math.sin(a)
            out.append((cx + sx * q + q * nx, cy + sy * q + q * ny, nx, ny))
    return out

class Svg:
    def __init__(self): self.defs, self.body, self.n, self.clip = [], [], 0, None
    def path(self, pts): return 'M' + 'L'.join(f'{x:.1f} {y:.1f}' for x, y in pts) + 'Z'
    def _clip(self, pts):
        if self.clip is None: return pts
        out = [np.asarray(p, float) for p in pts]; c = self.clip
        for i in range(len(c)):
            a, b = c[i], c[(i + 1) % len(c)]; inside = lambda p: (b[0] - a[0]) * (p[1] - a[1]) - (b[1] - a[1]) * (p[0] - a[0]) >= 0
            src, out = out, []
            for j, p in enumerate(src):
                q = src[j - 1]; ip, iq = inside(p), inside(q)
                if ip != iq:
                    d, e = p - q, b - a; t = ((a[0] - q[0]) * e[1] - (a[1] - q[1]) * e[0]) / (d[0] * e[1] - d[1] * e[0]); out.append(q + d * t)
                if ip: out.append(p)
            if not out: return []
        return out
    def flat(self, pts2, fill, op=1, grow=0):
        pts2 = self._clip(pts2)
        if len(pts2) < 3: return
        s = f'<path d="{self.path(pts2)}" fill="{fill}"' + (f' fill-opacity="{op:.3g}"' if op != 1 else '')
        if grow: s += f' stroke="{fill}" stroke-width="{grow}"'   # closes hairlines between neighbours
        self.body.append(s + '/>')
    def poly(self, pts3, fill, op=1, grow=0): self.flat([proj(p) for p in pts3], fill, op, grow)
    def grad(self, pts3, a3, b3, stops, op=1):
        """Linear gradient running from point a3 to b3 in the model."""
        self.grad2([proj(p) for p in pts3], proj(a3), proj(b3), stops, op)
    def grad2(self, pts2, a, b, stops, op=1):
        pts2 = self._clip(pts2)
        if len(pts2) < 3: return
        q = np.array(pts2); lo, hi = q.min(0), q.max(0); sz = np.maximum(hi - lo, 1e-3); a, b = (np.asarray(a) - lo) / sz, (np.asarray(b) - lo) / sz
        self.n += 1; st = ''.join(f'<stop offset="{s[0]}" stop-color="{s[1]}"' + (f' stop-opacity="{s[2]}"' if len(s) > 2 else '') + '/>' for s in stops)
        self.defs.append(f'<linearGradient id="g{self.n}" x1="{a[0]:.3f}" y1="{a[1]:.3f}" x2="{b[0]:.3f}" y2="{b[1]:.3f}">{st}</linearGradient>')
        self.flat(pts2, f'url(#g{self.n})', op)
    def glow(self, centre, rx, ry, stops):
        self.n += 1; st = ''.join(f'<stop offset="{o}" stop-color="{c}" stop-opacity="{a}"/>' for o, c, a in stops)
        self.defs.append(f'<radialGradient id="g{self.n}" cx="0.5" cy="0.5" r="0.5">{st}</radialGradient>')
        self.flat([(centre[0] + rx * math.cos(t * math.tau / 40), centre[1] + ry * math.sin(t * math.tau / 40)) for t in range(40)], f'url(#g{self.n})')

def soft(s, centre, rx, ry, colour, peak, n=12):
    """A glow from stacked ellipses. Unlike a radial gradient it survives clipping."""
    for i in range(n):
        k = 1 - i / n
        s.flat([(centre[0] + rx * k * math.cos(t * math.tau / 36), centre[1] + ry * k * math.sin(t * math.tau / 36)) for t in range(36)], colour, peak / n)

def faces(n, p):  # does a face with normal n at p look at the camera?
    return np.dot(np.asarray(n, float), EYE - np.asarray(p, float)) > 0

def draw(lit):
    s = Svg()
    warm = lambda off, on: on if lit else off
    # ---------------------------------------------------------------- helpers working in the model
    def box(x0, y0, z0, x1, y1, z1, front, top=None, side=None, left=None):
        top, side, left = top or front, side or front, left or side or front
        if faces((0, 1, 0), (x0, y1, z0)): s.poly([(x0, y1, z0), (x1, y1, z0), (x1, y1, z1), (x0, y1, z1)], top, grow=.6)
        if faces((1, 0, 0), (x1, y0, z0)): s.poly([(x1, y0, z0), (x1, y1, z0), (x1, y1, z1), (x1, y0, z1)], side, grow=.6)
        if faces((-1, 0, 0), (x0, y0, z0)): s.poly([(x0, y0, z0), (x0, y1, z0), (x0, y1, z1), (x0, y0, z1)], left, grow=.6)
        s.poly([(x0, y0, z0), (x1, y0, z0), (x1, y1, z0), (x0, y1, z0)], front, grow=.6)
    def rod(a, b, r, dark, mid, light, op=1):
        """A cylinder: shaded across its width."""
        pa, pb = proj(a), proj(b); d = pb - pa; nrm = np.array([-d[1], d[0]]) / np.hypot(*d)
        if nrm @ np.array([-.4, -1]) < 0: nrm = -nrm           # towards the light
        ra = r * SCALE / ((np.asarray(a, float) - EYE) @ _fwd); rb = r * SCALE / ((np.asarray(b, float) - EYE) @ _fwd)
        q = [pa + nrm * ra, pb + nrm * rb, pb - nrm * rb, pa - nrm * ra]; m = (pa + pb) / 2
        s.grad2(q, m + nrm * ra, m - nrm * ra, ((0, mid), (.28, light), (.55, mid), (1, dark)), op)
    def ring3(outline, z): return [(x, y, z) for x, y, _, _ in outline]
    def tube(o0, z0, o1, z1, colour, only_visible=True):
        """Surface between two outlines with the same number of points."""
        for i in range(len(o0)):
            j = (i + 1) % len(o0); a, b, c, d = o0[i], o0[j], o1[j], o1[i]
            if abs(a[0] - b[0]) + abs(a[1] - b[1]) + abs(c[0] - d[0]) + abs(c[1] - d[1]) < 1e-6: continue
            nx, ny = (a[2] + b[2]) / 2, (a[3] + b[3]) / 2
            if only_visible and not faces((nx, ny, 0), (a[0], a[1], z0)): continue
            s.poly([(a[0], a[1], z0), (b[0], b[1], z0), (c[0], c[1], z1), (d[0], d[1], z1)], colour(nx, ny), grow=.7)

    # ---------------------------------------------------------------- shadow on the table
    c = proj((W * .60, -2, D * .40)); s.glow(c, min(360, VW - c[0] - 2), 66, ((0, '#000000', .50), (.55, '#000000', .28), (1, '#000000', 0)))

    # ---------------------------------------------------------------- shell: sides, top, soft edges
    R, B = 26.0, 7.0                                   # corner radius, edge bevel
    outer, face = rrect(0, 0, W, H, R), rrect(B, B, W - B, H - B, R - 4)
    tube(outer, B, outer, D - 10, lambda nx, ny: metal((nx, ny, 0)))
    back = rrect(8, 8, W - 8, H - 8, R - 6)
    tube(outer, D - 10, back, D, lambda nx, ny: metal((nx, ny, .7)))
    # large flat panels get a gradient instead of one tone
    s.grad([(W, R, B), (W, H - R, B), (W, H - R, D - 10), (W, R, D - 10)], (W, H * .9, B), (W, H * .15, D * .8),
           ((0, '#9A9DA3'), (.4, '#74777D'), (.75, '#53565B'), (1, '#3B3D41')))
    s.grad([(R, H, B), (W - R, H, B), (W - R, H, D - 10), (R, H, D - 10)], (W * .1, H, B), (W * .85, H, D),
           ((0, '#E2E4E7'), (.45, '#CBCED2'), (1, '#A6A9AF')))
    # lid seam, a second panel line and the port on the side
    for a, b in (((R + 8, H, 26), (W - R - 8, H, 26)), ((R + 8, H, D - 40), (W - R - 8, H, D - 40)), ((R + 8, H, 26), (R + 8, H, D - 40)), ((W - R - 8, H, 26), (W - R - 8, H, D - 40))):
        rod(a, b, .8, '#7F8288', '#85888E', '#8B8E94')
    s.poly([(W, H - 52, 40), (W, H - 41, 40), (W, H - 41, 50), (W, H - 52, 50)], '#1C1E21')
    # front bevel and frame
    for k in range(3):
        t0, t1 = k / 3, (k + 1) / 3
        o0 = [(a[0] + (f[0] - a[0]) * (1 - math.cos(t0 * math.pi / 2)), a[1] + (f[1] - a[1]) * (1 - math.cos(t0 * math.pi / 2)), a[2], a[3]) for a, f in zip(outer, face)]
        o1 = [(a[0] + (f[0] - a[0]) * (1 - math.cos(t1 * math.pi / 2)), a[1] + (f[1] - a[1]) * (1 - math.cos(t1 * math.pi / 2)), a[2], a[3]) for a, f in zip(outer, face)]
        z0, z1, tm = B * (1 - math.sin(t0 * math.pi / 2)), B * (1 - math.sin(t1 * math.pi / 2)), (t0 + t1) / 2 * math.pi / 2
        tube(o0, z0, o1, z1, lambda nx, ny: metal((nx * math.cos(tm), ny * math.cos(tm), -math.sin(tm))), only_visible=False)
    s.grad(ring3(face, 0), (W * .1, H, 0), (W * .75, 0, 0), ((0, '#E4E6E9'), (.3, '#C2C5CA'), (.62, '#9B9EA4'), (.85, '#A9ACB2'), (1, '#C5C8CC')))

    # ---------------------------------------------------------------- opening, door and chamber
    hole, rim = rrect(22, 30, W - 22, H - 20, 20), rrect(25, 33, W - 25, H - 23, 18)
    s.poly(ring3(hole, 0), '#0B0C0E')
    tube([(x, y, -a, -b) for x, y, a, b in hole], 0, [(x, y, -a, -b) for x, y, a, b in rim], 9, lambda nx, ny: hexc(rgb('#5A5D63') * (0.35 + 0.9 * max(0, np.dot((nx, ny, -.2), LIGHT)))))
    s.grad(ring3(rim, 7), (W * .1, H, 7), (W * .8, 0, 7), ((0, '#33363B'), (.5, '#1B1D20'), (1, '#26282C')))
    glass = rrect(37, 45, W - 37, H - 35, 11)
    s.poly(ring3(rrect(35.5, 43.5, W - 35.5, H - 33.5, 12), 6), '#4C4F55')
    s.poly(ring3(glass, 6), '#0E0F11')
    s.clip = [np.array(proj(p)) for p in ring3(glass, 6)][::-1]
    q = s.clip; area = sum(q[i][0] * q[(i + 1) % len(q)][1] - q[(i + 1) % len(q)][0] * q[i][1] for i in range(len(q)))
    if area < 0: s.clip = q[::-1]
    # room: x 30..370, y 38..432, z 16..392
    X0, X1, Y0, Y1, Z0, Z1 = 30, W - 30, 38, H - 30, 14, D - 28
    s.grad([(X0, Y0, Z1), (X1, Y0, Z1), (X1, Y1, Z1), (X0, Y1, Z1)], (W / 2, Y1, Z1), (W / 2, Y0, Z1), warm(((0, '#2C2F34'), (.5, '#1E2023'), (1, '#131416')), ((0, '#D8CBB0'), (.35, '#A89D88'), (.75, '#6D675B'), (1, '#4A463F'))))
    s.grad([(X0, Y0, Z0), (X0, Y0, Z1), (X0, Y1, Z1), (X0, Y1, Z0)], (X0, Y1, Z1), (X0, Y0, Z0), warm(((0, '#25272B'), (1, '#101113')), ((0, '#BDB199'), (.5, '#8A816F'), (1, '#47433C'))))
    s.grad([(X0, Y0, Z0), (X1, Y0, Z0), (X1, Y0, Z1), (X0, Y0, Z1)], (W / 2, Y0, Z1), (W / 2, Y0, Z0), warm(((0, '#1A1C1F'), (1, '#0C0D0E')), ((0, '#7A7263'), (1, '#3D3A34'))))
    rod((X0, Y0, Z1), (X0, Y1, Z1), 1.2, warm('#0C0D0E', '#6B6455'), warm('#0F1012', '#736B5C'), warm('#15171A', '#7C7363'))
    if lit:                                              # light bar under the lid and its glow
        soft(s, proj((W * .5, Y1 - 6, Z1 - 40)), 330, 230, '#FFF0C8', .55, 16)
        box(80, Y1 - 12, Z1 - 24, W - 80, Y1 - 5, Z1 - 16, '#FFFDF6')
    sd, sm, sl = warm(('#303339', '#6A6E75', '#B5B9BF'), ('#6F6A5E', '#BDB6A6', '#FFFBF0'))
    # rear guide rods and lead screws
    for x in (92, W - 92): rod((x, Y0, Z1 - 22), (x, Y1, Z1 - 22), 4.5, sd, sm, sl, .75)
    # gantry: rear beam, then the X rails
    box(X0, 372, 236, X1, 388, 252, warm('#2B2E33', '#857D6D'), warm('#3A3D43', '#A59B87'))
    # bed: carriage, plate, spring steel sheet
    bx0, bx1, bz0, bz1, by = 66, W - 66, 62, 330, 176
    for x in (bx0 + 30, bx1 - 46): box(x, by - 26, bz0 + 18, x + 16, by - 9, bz1, warm('#26282C', '#5E584C'), warm('#303338', '#776F60'), warm('#1D1F22', '#4C473E'))
    s.poly([(bx0 + 4, by - 40, bz0 + 14), (bx1 - 4, by - 40, bz0 + 14), (bx1 - 4, by - 40, bz1), (bx0 + 4, by - 40, bz1)], '#000000', warm(.25, .16))
    box(bx0, by - 9, bz0, bx1, by, bz1, warm('#83878E', '#CFC8B9'), warm('#5A5E65', '#A59D8C'), warm('#4C4F55', '#8E8777'))
    sheet = [(bx0 + 3, by + 1.6, bz0 + 3), (bx1 - 3, by + 1.6, bz0 + 3), (bx1 - 3, by + 1.6, bz1 - 3), (bx0 + 3, by + 1.6, bz1 - 3)]
    s.poly([(bx0 + 3, by, bz0 + 3), (bx1 - 3, by, bz0 + 3), (bx1 - 3, by + 1.6, bz0 + 3), (bx0 + 3, by + 1.6, bz0 + 3)], warm('#A9ADB4', '#EFE8D8'))
    s.grad(sheet, (bx0, by, bz1), (bx1, by, bz0), warm(((0, '#30333A'), (.5, '#24262B'), (1, '#1A1C1F')), ((0, '#5D574B'), (.45, '#48443B'), (1, '#35322C'))))
    for k in range(1, 6):
        x, z = bx0 + (bx1 - bx0) * k / 6, bz0 + (bz1 - bz0) * k / 6; c = warm('#4A4E56', '#6E6758')
        rod((x, by + 1.7, bz0 + 5), (x, by + 1.7, bz1 - 5), .55, c, c, c, .7); rod((bx0 + 5, by + 1.7, z), (bx1 - 5, by + 1.7, z), .55, c, c, c, .7)
    # front lead screws
    for x in (56, W - 56):
        rod((x, Y0, 70), (x, Y1, 70), 5, sd, sm, sl, .9)
    # Y rails along the side walls, with the carriages that hold the X rails
    for x in (X0 + 9, X1 - 9): rod((x, 354, 22), (x, 354, Z1), 5, sd, sm, sl)
    for x0, x1 in ((X0 + 1, X0 + 27), (X1 - 27, X1 - 1)):
        box(x0, 330, 156, x1, 380, 196, warm('#3B3E44', '#8F8776'), warm('#54585F', '#B3A994'), warm('#2A2D31', '#6F6859'))
    # X rails
    rod((X0 + 27, 366, 176), (X1 - 27, 366, 176), 5.5, sd, sm, sl); rod((X0 + 27, 342, 176), (X1 - 27, 342, 176), 4.5, sd, sm, sl)

    # ---------------------------------------------------------------- toolhead, 62 x 84 x 52 mm
    tx0, tx1, ty0, ty1, tz0, tz1 = 196, 258, 322, 402, 118, 172
    mx = (tx0 + tx1) / 2
    body = rrect(tx0, ty0, tx1, ty1, [1, 8, 8, 1], 6); inner = rrect(tx0 + 2.5, ty0 + .5, tx1 - 2.5, ty1 - 2.5, [1, 6, 6, 1], 6)
    soft(s, proj((mx + 8, ty0 - 22, tz1 + 30)), 74, 60, '#000000', .30, 10)
    box(mx - 16, ty1 - 14, tz0 + 14, mx + 16, ty1 + 14, tz1 - 8, warm('#2A2D31', '#4C473D'), warm('#3A3D42', '#6A6355'), warm('#1E2023', '#3A362F'))
    tube(body, tz0 + 2.5, body, tz1, lambda nx, ny: metal((nx, ny, 0), '#B9BCC1'))
    s.grad([(tx1, ty0 + 1, tz0 + 2.5), (tx1, ty1 - 8, tz0 + 2.5), (tx1, ty1 - 8, tz1), (tx1, ty0 + 1, tz1)], (tx1, ty1, tz0), (tx1, ty0, tz1), ((0, '#8C8F95'), (1, '#54575D')))
    for k in range(6):                                  # vents on the side
        y = ty0 + 14 + k * 9.5
        s.poly([(tx1 + .1, y, tz0 + 12), (tx1 + .1, y + 4.6, tz0 + 12), (tx1 + .1, y + 10.6, tz1 - 9), (tx1 + .1, y + 6, tz1 - 9)], '#17181B')
    tube(body, tz0 + 2.5, inner, tz0, lambda nx, ny: metal((nx, ny, -1), '#C9CCD0'), only_visible=False)
    s.grad(ring3(inner, tz0), (tx0, ty1, tz0), (tx1, ty0, tz0), ((0, '#FBFCFC'), (.45, '#DFE1E4'), (1, '#B4B7BC')))
    fy = ty0 + 48; circ = lambda r, z=tz0 - .1, n=48: [(mx + r * math.cos(t * math.tau / n), fy + r * math.sin(t * math.tau / n), z) for t in range(n)]
    s.grad(circ(22.5), (mx - 16, fy + 16, tz0), (mx + 16, fy - 16, tz0), ((0, '#8E9197'), (1, '#F3F4F5')))
    s.poly(circ(20.5), '#1C1E21'); s.grad(circ(18.5), (mx, fy + 18, tz0), (mx, fy - 18, tz0), ((0, '#050506'), (1, '#2A2D31')))
    for k in range(9):                                  # fan blades
        t = k * math.tau / 9; P = lambda r, a: (mx + r * math.cos(t + a), fy + r * math.sin(t + a), tz0 - .1)
        s.poly([P(6, 0), P(12, .10), P(17.6, .34), P(17.6, .72), P(12, .52), P(6, .62)], '#44484E')
    s.grad(circ(7), (mx - 5, fy + 5, tz0), (mx + 5, fy - 5, tz0), ((0, '#8A8E95'), (1, '#33363B')))
    s.poly(ring3(rrect(mx - 19, ty0 + 9, mx + 19, ty0 + 13, 2, 3), tz0 - .1), '#8F9298')
    # hot end below, then the orange skirt around it
    sk = 14
    s.poly([(mx - 9, ty0 - sk - 7, tz0 + 20), (mx + 9, ty0 - sk - 7, tz0 + 20), (mx + 11, ty0 - sk + 3, tz0 + 18), (mx - 11, ty0 - sk + 3, tz0 + 18)], '#3A3D42')
    s.grad([(mx - 5, ty0 - sk - 7, tz0 + 22), (mx + 5, ty0 - sk - 7, tz0 + 22), (mx + 1.3, ty0 - sk - 15, tz0 + 24), (mx - 1.3, ty0 - sk - 15, tz0 + 24)], (mx - 5, ty0 - sk, tz0), (mx + 5, ty0 - sk, tz0), ((0, '#FFE3A0'), (1, '#CF9634')))
    fr = [(tx0, ty0, tz0), (tx1, ty0, tz0), (tx1 - 7, ty0 - sk, tz0 + 7), (tx0 + 7, ty0 - sk, tz0 + 7)]
    s.grad([(tx1, ty0, tz0), (tx1, ty0, tz1), (tx1 - 7, ty0 - sk, tz1 - 7), (tx1 - 7, ty0 - sk, tz0 + 7)], (tx1, ty0, tz0), (tx1, ty0 - sk, tz1), ((0, '#D6520C'), (1, '#8E3204')))
    s.grad(fr, (mx, ty0, tz0), (mx, ty0 - sk, tz0), ((0, '#FF9A4A'), (.35, '#FF7A1C'), (1, '#E55A08')))
    s.poly([(tx0, ty0 + .8, tz0), (tx1, ty0 + .8, tz0), (tx1, ty0 - .8, tz0), (tx0, ty0 - .8, tz0)], '#FFC08A')

    # ---------------------------------------------------------------- door glass on top of everything inside
    s.poly(ring3(glass, 6), warm('#0B0D11', '#2A2620'), warm(.20, .05))
    s.grad([(37, 45, 6), (37, H - 35, 6), (205, H - 35, 6), (105, 45, 6)], (40, H - 40, 6), (150, 60, 6), ((0, '#FFFFFF', .20), (.6, '#FFFFFF', .05), (1, '#FFFFFF', 0)))
    s.grad([(226, H - 35, 6), (252, H - 35, 6), (152, 45, 6), (126, 45, 6)], (239, H - 40, 6), (139, 60, 6), ((0, '#FFFFFF', .10), (1, '#FFFFFF', 0)))
    s.clip = None
    # handle: a capsule standing 11 mm off the glass
    hx, hy = W - 66, 214; cap = rrect(hx, hy, hx + 17, hy + 58, 8.5, 8)
    s.flat([np.array(proj(p)) + (5, 7) for p in ring3(rrect(hx - 1, hy - 1, hx + 18, hy + 59, 9.5, 8), 5)], '#000000', .38)
    tube(cap, -7, cap, 5, lambda nx, ny: metal((nx, ny, 0), '#A2A5AB'))
    s.grad(ring3(cap, -7), (hx, hy + 58, -7), (hx + 17, hy, -7), ((0, '#FFFFFF'), (.5, '#E3E5E8'), (1, '#B2B5BA')))

    # ---------------------------------------------------------------- button and screen on the lid
    bt = rrect(188, 30, 238, 52, 5, 4)
    for y0, y1, o in ((H, H + 8, bt),):
        for i in range(len(o)):
            a, b = o[i], o[(i + 1) % len(o)]; n = ((a[2] + b[2]) / 2, 0, (a[3] + b[3]) / 2)
            if faces(n, (a[0], y0, a[1])): s.poly([(a[0], y0, a[1]), (b[0], y0, b[1]), (b[0], y1, b[1]), (a[0], y1, a[1])], metal(n), grow=.6)
        s.grad([(x, y1, z) for x, z, _, _ in o], (188, y1, 52), (238, y1, 30), ((0, '#F7F8F9'), (1, '#D2D5D9')))
    # screen: its own axes, hinged at the front edge of the lid and leaning back
    lean, sx0, sx1, sh, th = math.radians(24), 256, 372, 78, 9
    eu, en = np.array([0, math.cos(lean), math.sin(lean)]), np.array([0, math.sin(lean), -math.cos(lean)])  # up along the screen, out of it
    org = np.array([0, H + 11, 34.0]); S = lambda x, v, d=0: org + np.array([x, 0, 0]) + eu * v + en * d
    s.flat([proj((x, H + .1, z)) for x, z in ((sx0 - 6, 20), (sx1 + 6, 20), (sx1 + 16, 96), (sx0 + 6, 96))], '#000000', .26)
    rod((sx0 - 4, H + 8, 34), (sx1 + 4, H + 8, 34), 8, '#1D1F22', '#43464C', '#8A8E95')
    so = rrect(sx0, 0, sx1, sh, 7, 5)
    for i in range(len(so)):
        a, b = so[i], so[(i + 1) % len(so)]; n = np.array([(a[2] + b[2]) / 2, 0, 0]) + eu * (a[3] + b[3]) / 2
        if faces(n, S(a[0], a[1])): s.poly([S(a[0], a[1], 0), S(b[0], b[1], 0), S(b[0], b[1], -th), S(a[0], a[1], -th)], metal(n), grow=.6)
    s.grad([S(x, v) for x, v, _, _ in so], S(sx0, sh), S(sx1, 0), ((0, '#D9DCE0'), (.5, '#A6A9AF'), (1, '#C6C9CD')))
    lcd = lambda x0, v0, x1, v1, r, f, op=1: s.poly([S(sx0 + x, v, .2) for x, v, _, _ in rrect(x0, v0, x1, v1, r, 4)], f, op)
    lcd(3, 3, 113, 75, 5, '#101215')
    lcd(3, 3, 15, 75, 5, '#26282C')                      # what it shows: the OpenS1 print page
    for k, c in enumerate(('#FF8A1F', '#9A9DA3', '#9A9DA3', '#9A9DA3', '#9A9DA3')): lcd(6.5, 64 - k * 11.5, 11.5, 69 - k * 11.5, 2.2, c)
    lcd(19, 22, 60, 70, 3, '#26282C')
    P = lambda x, y, z: S(sx0 + 39.5 + (x - z * .55) * .9, 40 + y + (x * .28 + z * .30), .3)   # a small printed block, half done
    def cube(x0, y0, z0, x1, y1, z1, a, b, c):
        s.poly([P(x0, y0, z0), P(x1, y0, z0), P(x1, y1, z0), P(x0, y1, z0)], a); s.poly([P(x0, y1, z0), P(x1, y1, z0), P(x1, y1, z1), P(x0, y1, z1)], b); s.poly([P(x0, y0, z0), P(x0, y0, z1), P(x0, y1, z1), P(x0, y1, z0)], c)
    cube(-6, -10, -10, 14, 0, 10, '#22A34A', '#4AD06F', '#187A36'); cube(-6, 0, -10, 14, 10, 10, '#4A4D53', '#63676E', '#393C41')
    lcd(65, 62, 101, 66.5, 1.5, '#F0F1F2'); lcd(65, 53, 91, 56, 1.2, '#8B8E94')
    lcd(65, 40, 109, 44, 2, '#3A3D42'); lcd(65, 40, 88, 44, 2, '#FF8A1F')
    for k in range(3): lcd(65 + k * 15.2, 22, 78.4 + k * 15.2, 34, 2.5, '#5A2320' if k == 1 else '#33363B')
    lcd(19, 7, 109, 18, 3, '#26282C')
    for k, c in enumerate(('#FF6F61', '#6CB6FF', '#E0E2E5', '#FFD24A')): lcd(25 + k * 22, 10.5, 29 + k * 22, 14.5, 2, c); lcd(31.500 + k * 22, 11.5, 40 + k * 22, 13.7, 1, '#B9BCC1')
    s.poly([S(sx0 + 3.5, 74, .4), S(sx0 + 50, 74, .4), S(sx0 + 24, 4, .4), S(sx0 + 3.5, 4, .4)], '#FFFFFF', .05)

    # ---------------------------------------------------------------- highlights along the front edges
    e = rrect(B - 1, B - 1, W - B + 1, H - B + 1, R - 3)
    top = [p for p in e if p[3] > .15 or p[2] < -.4]
    for a, b in zip(top, top[1:]):
        if abs(a[0] - b[0]) + abs(a[1] - b[1]) < 500: rod((a[0], a[1], .6), (b[0], b[1], .6), .9, '#FFFFFF', '#FFFFFF', '#FFFFFF', .55)
    return s

corner = [(x, y, z) for x in (0, W) for y in (0, H) for z in (0, D)] + [(256, H + 82, 66), (372, H + 82, 66)]
fit(corner, (16, 16, VW - 16, VH - 34))
for name, lit in (('printer', False), ('printer_lit', True)):
    s = draw(lit); text = f'<svg xmlns="http://www.w3.org/2000/svg" width="784" height="910" viewBox="0 0 784 910"><defs>{"".join(s.defs)}</defs>{"".join(s.body)}</svg>\n'
    for d in sys.argv[1:]: open(f'{d}/{name}.svg', 'w', newline='\n').write(text)
    print(name, len(text) // 1024, 'KB', len(s.body), 'shapes')
