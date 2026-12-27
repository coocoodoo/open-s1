"""Draws the Open S1 logo as SVG: the mark, and the wordmark made of single round-ended strokes,
like a line of filament. Uses only what the touchscreen's renderer (oksvg) supports."""
import math, re, sys
DARK, LIGHT = '#F3F3F2', '#1B1E18'
def f(v): return f'{v:.2f}'.rstrip('0').rstrip('.')
def pl(p, close=False): return 'M' + 'L'.join(f(x) + ' ' + f(y) for x, y in p) + ('Z' if close else '')
def unit(a, b): d = math.hypot(b[0] - a[0], b[1] - a[1]); return ((b[0] - a[0]) / d, (b[1] - a[1]) / d)

def rounded(points, r, n=10):
    """The polyline with its corners rounded; also says on which segment each point lies."""
    out = [points[0]]
    for a, b, c in zip(points, points[1:], points[2:]):
        u, v = unit(b, a), unit(b, c); cos = u[0] * v[0] + u[1] * v[1]; half = math.acos(cos) / 2; cut = r / math.tan(half)
        p, q = (b[0] + u[0] * cut, b[1] + u[1] * cut), (b[0] + v[0] * cut, b[1] + v[1] * cut)
        m = unit(b, ((p[0] + q[0]) / 2, (p[1] + q[1]) / 2)); o = (b[0] + m[0] * r / math.sin(half), b[1] + m[1] * r / math.sin(half))
        a0, a1 = math.atan2(p[1] - o[1], p[0] - o[0]), math.atan2(q[1] - o[1], q[0] - o[0]); d = (a1 - a0 + math.pi) % math.tau - math.pi
        out += [(o[0] + r * math.cos(a0 + d * i / n), o[1] + r * math.sin(a0 + d * i / n)) for i in range(n + 1)]
    return out + [points[-1]]

def offset(p, d):
    out = []
    for i in range(len(p)):
        a, b = p[max(0, i - 1)], p[min(len(p) - 1, i + 1)]; u = unit(a, b); out.append((p[i][0] - u[1] * d, p[i][1] + u[0] * d))
    return out

def bead(p, w):
    """Outline of a line of width w with round ends, as a filled shape: the renderer on the
    touchscreen does not scale line widths."""
    a, b = offset(p, w / 2), offset(p, -w / 2)
    def cap(c, q): t = math.atan2(q[1] - c[1], q[0] - c[0]); return [(c[0] + w / 2 * math.cos(t - math.pi * k / 12), c[1] + w / 2 * math.sin(t - math.pi * k / 12)) for k in range(1, 12)]
    return pl(a + cap(p[-1], a[-1]) + b[::-1] + cap(p[0], b[0]), True)

def ring(p, w):
    """Outline of a closed line: the last point is the first one again."""
    q = p[:-1]; n = len(q); side = lambda d: [(q[i][0] - unit(q[i - 1], q[(i + 1) % n])[1] * d, q[i][1] + unit(q[i - 1], q[(i + 1) % n])[0] * d) for i in range(n)]
    return pl(side(w / 2), True) + pl(side(-w / 2)[::-1], True)

SHADE = '<linearGradient id="{}" x1="{}" y1="{}" x2="{}" y2="{}"><stop offset="0" stop-color="#FFC24F"/><stop offset="0.45" stop-color="#FF8A1F"/><stop offset="1" stop-color="#EE4E0C"/></linearGradient>'
def mark(cx, cy, R, w=.44, lines=3, r=.20, fill=.84, stagger=.12):
    """An S folded along the edges of a cube, laid down as three lines of filament that end one
    after the other, as if it were still being printed. Two edges stay open."""
    k = math.cos(math.pi / 6); V = lambda x, y: (cx + x * R, cy + y * R)
    path = rounded([V(k, -.5), V(0, -1), V(-k, -.5), V(k, .5), V(0, 1), V(-k, .5)], r * R)
    step = w * R / lines; o = [offset(path, (i - (lines - 1) / 2) * step) for i in range(lines)]
    for i, q in enumerate(o):                       # each line ends a little later than the last one
        d = stagger * R * (lines - 1 - i); u, v = unit(q[1], q[0]), unit(q[-2], q[-1]); dd = stagger * R * i
        q[0], q[-1] = (q[0][0] - u[0] * d, q[0][1] - u[1] * d), (q[-1][0] - v[0] * dd, q[-1][1] - v[1] * dd)
    xs = [x for q in o for x, _ in q]; ys = [y for q in o for _, y in q]; X0, X1, Y0, Y1 = min(xs), max(xs), min(ys), max(ys)
    defs = body = ''
    for i, q in enumerate(o):                       # one gradient across the whole mark, not per line
        a, b, c, e = min(x for x, _ in q), max(x for x, _ in q), min(y for _, y in q), max(y for _, y in q)
        defs += SHADE.format(f'm{i}', f((X0 - a) / (b - a)), f((Y0 - c) / (e - c)), f((X1 - a) / (b - a)), f((Y1 - c) / (e - c)))
        body += f'<path d="{bead(q, step * fill)}" fill="url(#m{i})"/>'
    return defs, body, path

def arc(cx, cy, r, a0, a1, n=28, ry=None):
    ry = ry or r; return [(cx + r * math.cos(math.radians(a0 + (a1 - a0) * i / n)), cy + ry * math.sin(math.radians(a0 + (a1 - a0) * i / n))) for i in range(n + 1)]

def word(x, y, h, ink, accent, sw=.150):
    """'Open S1' on the baseline y with capital height h. Returns the SVG and the right edge."""
    w = sw * h; out = ''; r = .5 * h - w / 2; xr = .355 * h - w / 2     # half heights of capitals and small letters
    def st(p, c, shape=bead): nonlocal out; out += f'<path d="{shape(p, w)}" fill="{c}"/>'
    gap = .175 * h; xc = y - w / 2 - xr                               # middle of the small letters
    c = x + w / 2 + r * .97; st(arc(c, y - h / 2, r * .97, -90, 270, 60, r), ink, ring); x = c + r * .97 + w / 2 + gap        # O
    s0 = x + w / 2; c = s0 + xr; st([(s0, xc - xr), (s0, y + .235 * h)], ink); st(arc(c, xc, xr, 0, 360, 48), ink, ring); x = c + xr + w / 2 + gap * .86   # p
    c = x + w / 2 + xr; st([(c - xr, xc), (c + xr, xc)], ink); st(arc(c, xc, xr, 0, -318, 48), ink); x = c + xr + w / 2 + gap * .95       # e
    s0 = x + w / 2; nr = xr * .90; st([(s0, xc - xr), (s0, y - w / 2)], ink); st([(s0, y - w / 2), (s0, xc - xr + nr)] + arc(s0 + nr, xc - xr + nr, nr, 180, 360, 30) + [(s0 + 2 * nr, y - w / 2)], ink); x = s0 + 2 * nr + w / 2 + gap * 2.5   # n
    sr = (h - w) / 4; rx = sr * 1.22; c = x + w / 2 + rx; t, b = y - h + w / 2 + sr, y - w / 2 - sr                          # S: two bowls
    st(arc(c, t, rx, -28, -270, 40, sr) + arc(c, b, rx, -90, 152, 40, sr)[1:], accent); x = c + rx + w / 2 + gap
    s0 = x + .20 * h; st([(x + w / 2 - .01 * h, y - h + w / 2 + .20 * h), (s0 + w / 2, y - h + w / 2)], accent); st([(s0 + w / 2, y - h + w / 2), (s0 + w / 2, y - w / 2)], accent); x = s0 + w                            # 1
    return out, x

def svg(w, h, defs, body): return f'<svg xmlns="http://www.w3.org/2000/svg" width="{f(w)}" height="{f(h)}" viewBox="0 0 {f(w)} {f(h)}"><defs>{defs}</defs>{body}</svg>\n'
def nozzle():
    """Heater block, brass hexagon and cone; the tip is at the bottom centre."""
    lg = lambda i, *st: f'<linearGradient id="{i}" x1="0" y1="0" x2="1" y2="0">' + ''.join(f'<stop offset="{o}" stop-color="{c}"/>' for o, c in st) + '</linearGradient>'
    defs = lg('b', (0, '#8E9299'), (.22, '#F4F5F6'), (.6, '#B9BCC2'), (1, '#6C7077')) + lg('h', (0, '#9A6A1E'), (.24, '#F9D88A'), (.27, '#FFE9B0'), (.72, '#E0A53C'), (.75, '#A8741F'), (1, '#7E5413')) + lg('c', (0, '#A8741F'), (.35, '#FFE3A0'), (1, '#8A5D17')) + lg('t', (0, '#5B5F66'), (.3, '#C9CCD1'), (1, '#4A4D53'))
    P = lambda d, c: f'<path d="{d}" fill="{c}"/>'
    return svg(72, 104, defs, P('M26 0H46V18H26Z', 'url(#t)') + ''.join(P(f'M24 {y}H48V{y + 3}H24Z', 'url(#b)') for y in (1, 7, 13))
        + P('M13 18H59C62 18 64 20 64 23V49C64 52 62 54 59 54H13C10 54 8 52 8 49V23C8 20 10 18 13 18Z', 'url(#b)') + P('M12 21H60V23H12Z', '#FFFFFF')
        + P('M14 54H58V70L55 74H17L14 70Z', 'url(#h)') + P('M20 74H52L41 99H31Z', 'url(#c)') + P('M31 99H41V104H31Z', '#D9A441'))

ACCENT = {'dark': '#FF8A1F', 'light': '#E8650A'}
def extent(R, **kw):
    """Half width and half height of the mark; it is symmetric around its centre."""
    n = [abs(float(v)) for v in re.findall(r'-?[\d.]+', ' '.join(re.findall(r' d="([^"]+)"', mark(0, 0, R, **kw)[1])))]
    return max(n[0::2]), max(n[1::2])

TWO = dict(w=.50, lines=2, fill=.86, stagger=.14)      # two thick lines stay readable at 16 px
def files():
    yield 'logo_nozzle.svg', nozzle()
    hw, hh = (math.ceil(v) + 2 for v in extent(170))
    g, m, _ = mark(hw, hh, 170); yield 'logo_mark.svg', svg(2 * hw, 2 * hh, g, m)
    print('R / height =', round(170 / (2 * hh), 5))    # logoRadius in boot_splash.go
    g, m, _ = mark(196, 196, 138, **TWO); yield 'logo_icon.svg', svg(392, 392, g, '<path d="M88 0H304C364 0 392 28 392 88V304C392 364 364 392 304 392H88C28 392 0 364 0 304V88C0 28 28 0 88 0Z" fill="#17181A"/>' + m)
    lw, lh = extent(60)
    for name, ink in (('dark', DARK), ('light', LIGHT)):
        s, x = word(2, 112, 108, ink, ACCENT[name]); yield f'logo_word_{name}.svg', svg(x + 2, 150, '', s)
        g, m, _ = mark(lw + 2, 76, 60); s, x = word(2 * lw + 26, 112, 76, ink, ACCENT[name]); yield f'logo_{name}.svg', svg(x + 2, 152, g, m + s)

if __name__ == '__main__':
    """Usage: python draw_logo.py <folder>=<name>,<name>... """
    made = dict(files())
    for a in sys.argv[1:]:
        d, _, names = a.partition('=')
        for n in names.split(',') if names else made: open(f'{d}/{n}', 'w', newline='\n').write(made[n]); print(d.split('/')[-1], n, len(made[n]), 'bytes')
