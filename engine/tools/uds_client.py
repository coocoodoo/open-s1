#!/usr/bin/env python3
"""Talk to the engine's socket the way a screen or web program does.

    uds_client.py <socket> <request> [<request> ...]

A request is one of
    gcode:<G-code line>            run a G-code line (gcode/script)
    query:<object>[,<object>...]   read status objects (objects/query)
    call:<method>[:<json params>]  any other method
    wait:<seconds>                 pause
    until:<object>.<key>=<value>[:<seconds>]   poll until a status value matches
                                   (also >= and <= for numbers)
    ready:<seconds>                wait until the engine says it is ready,
                                   connecting anew as often as it takes (the
                                   engine restarts as a new process)
    nowait:<G-code line>           send a G-code line and do not wait for the
                                   answer (for a line that restarts the engine)

Each answer is printed as one line of JSON, cut to WIDTH characters (env,
default 600).  G-code output the engine sends on its own is printed with
a leading "//".  The exit code is 1 if any request got an error back.
"""
import json
import os
import socket
import sys
import time

WIDTH = int(os.environ.get("WIDTH", "600"))


class Client:
    def __init__(self, path):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.connect(path)
        self.buf = b""
        self.next_id = 1

    def send(self, method, params=None):
        rid = self.next_id
        self.next_id += 1
        msg = {"id": rid, "method": method, "params": params or {}}
        self.sock.sendall(json.dumps(msg).encode() + b"\x03")
        return rid

    def read(self, rid, timeout):
        end = time.time() + timeout
        while True:
            while b"\x03" in self.buf:
                raw, self.buf = self.buf.split(b"\x03", 1)
                if not raw.strip():
                    continue
                try:
                    msg = json.loads(raw)
                except ValueError:
                    print("?? " + raw[:200].decode("utf-8", "replace"))
                    continue
                if msg.get("id") == rid:
                    return msg
                params = msg.get("params")
                if isinstance(params, dict) and "response" in params:
                    print("// " + str(params["response"])[:WIDTH])
            left = end - time.time()
            if left <= 0:
                return None
            self.sock.settimeout(left)
            try:
                chunk = self.sock.recv(65536)
            except socket.timeout:
                return None
            if not chunk:
                return None
            self.buf += chunk

    def call(self, method, params=None, timeout=120.0):
        return self.read(self.send(method, params), timeout)


def show(label, msg):
    if msg is None:
        print(f"{label} -> NO ANSWER")
        return False
    text = json.dumps(msg.get("result", msg.get("error")), sort_keys=True)
    bad = "error" in msg
    print(f"{label} -> {'ERROR ' if bad else ''}{text[:WIDTH]}")
    return not bad


def main():
    if len(sys.argv) < 3:
        print(__doc__)
        return 2
    c = Client(sys.argv[1])
    ok = True
    for req in sys.argv[2:]:
        kind, _, rest = req.partition(":")
        if kind == "wait":
            time.sleep(float(rest))
        elif kind == "gcode":
            ok &= show(rest, c.call("gcode/script", {"script": rest}, 600.0))
        elif kind == "query":
            objs = {name: None for name in rest.split(",") if name}
            ok &= show("query " + rest, c.call("objects/query", {"objects": objs}))
        elif kind == "until":
            cond, _, secs = rest.rpartition(":") if rest.count(":") else (rest, "", "")
            for op in (">=", "<=", "="):
                if op in cond:
                    path, _, want = cond.partition(op)
                    break
            obj, _, key = path.partition(".")
            end = time.time() + float(secs or 60)
            got, hit = None, False
            while time.time() < end and not hit:
                msg = c.call("objects/query", {"objects": {obj: None}}, 10.0)
                got = (((msg or {}).get("result") or {}).get("status") or {}).get(obj, {}).get(key)
                try:
                    hit = (float(got) >= float(want) if op == ">=" else
                           float(got) <= float(want) if op == "<=" else str(got) == want)
                except (TypeError, ValueError):
                    hit = str(got) == want
                if not hit:
                    time.sleep(0.5)
            print(f"until {cond} -> {got!r}{'' if hit else '  (NOT REACHED)'}")
            ok &= hit
        elif kind == "ready":
            end = time.time() + float(rest or 60)
            state, seen = None, []
            while time.time() < end and state != "ready":
                try:
                    msg = c.call("info", {}, 5.0)
                    if msg is None:
                        raise OSError("no answer")
                    state = (msg.get("result") or {}).get("state")
                except OSError:
                    state = "no connection"
                    try:
                        c = Client(sys.argv[1])
                    except OSError:
                        pass
                if not seen or seen[-1] != state:
                    seen.append(state)
                if state != "ready":
                    time.sleep(0.5)
            print("ready -> " + " > ".join(str(x) for x in seen))
            ok &= state == "ready"
        elif kind == "nowait":
            try:
                c.send("gcode/script", {"script": rest})
                print(rest + " -> sent")
            except OSError as e:
                print(f"{rest} -> NOT SENT ({e})")
                ok = False
        elif kind == "call":
            method, _, params = rest.partition(":")
            ok &= show(method, c.call(method, json.loads(params) if params else {}))
        else:
            print("unknown request: " + req)
            ok = False
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
