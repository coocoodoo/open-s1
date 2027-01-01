"""
OpenS1 Wi-Fi OTA Deployment Manager
Builds opens1-daemon for ARMv7 (Rockchip RV1106), packages a verified .tar.gz
update bundle, pushes it over local Wi-Fi to the Kobra S1, and verifies the live
SHA-256 and Build ID after the printer restarts the daemon.

Usage:
    python deploy_wifi.py --ip 192.168.1.50
    python deploy_wifi.py --ip 192.168.1.50 --port 80 --token mysecret
"""

import argparse
import hashlib
import io
import json
import os
import subprocess
import sys
import tarfile
import time
import urllib.error
import urllib.request
from datetime import datetime

OPENS1_DIR = os.path.dirname(os.path.abspath(__file__))
SCRIPTS_DIR = os.path.join(OPENS1_DIR, "scripts")
BUILD_DIR = os.path.join(OPENS1_DIR, "build")


def read_lf(path: str) -> bytes:
    with open(path, "rb") as f:
        return f.read().replace(b"\r\n", b"\n")


def build_arm_binary(build_id: str) -> tuple[str, str]:
    os.makedirs(BUILD_DIR, exist_ok=True)
    out_bin = os.path.join(BUILD_DIR, "opens1-daemon-arm")
    env = os.environ.copy()
    env["GOOS"] = "linux"
    env["GOARCH"] = "arm"
    env["GOARM"] = "7"
    env["CGO_ENABLED"] = "0"

    print(f"[1/4] Cross-compiling opens1-daemon (ARMv7, build_id={build_id})...")
    cmd = ["go", "build", "-trimpath", "-ldflags", f"-s -w -X main.BuildID={build_id}", "-o", out_bin, "."]
    res = subprocess.run(cmd, cwd=OPENS1_DIR, env=env, capture_output=True, text=True)
    if res.returncode != 0:
        raise RuntimeError(f"go build failed:\n{res.stdout}\n{res.stderr}")

    with open(out_bin, "rb") as f:
        bin_sha = hashlib.sha256(f.read()).hexdigest()
    print(f"      Built {out_bin} ({os.path.getsize(out_bin):,} bytes, sha256={bin_sha[:16]}...)")
    return out_bin, bin_sha


def make_ota_bundle(arm_bin: str, include_scripts: bool) -> tuple[bytes, str]:
    print("[2/4] Packing Wi-Fi OTA bundle (.tar.gz)...")
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tf:
        def add(name: str, data: bytes, mode: int):
            ti = tarfile.TarInfo(name=name)
            ti.size = len(data)
            ti.mode = mode
            tf.addfile(ti, io.BytesIO(data))

        with open(arm_bin, "rb") as f:
            add("opens1-daemon", f.read(), 0o755)
        if include_scripts:
            add("start_opens1.sh", read_lf(os.path.join(SCRIPTS_DIR, "start_opens1.sh")), 0o755)
            add("watchdog.sh", read_lf(os.path.join(SCRIPTS_DIR, "watchdog.sh")), 0o755)
            add("restore_stock.sh", read_lf(os.path.join(SCRIPTS_DIR, "restore_stock.sh")), 0o755)
            add("hosts.sinkhole", read_lf(os.path.join(SCRIPTS_DIR, "hosts.sinkhole")), 0o644)

    bundle = buf.getvalue()
    sha = hashlib.sha256(bundle).hexdigest()
    out_bundle = os.path.join(BUILD_DIR, "opens1_wifi_ota_latest.tar.gz")
    with open(out_bundle, "wb") as f:
        f.write(bundle)
    print(f"      Packed {out_bundle} ({len(bundle):,} bytes, sha256={sha[:16]}...)")
    return bundle, sha


def push_bundle(ip: str, port: int, bundle: bytes, bundle_sha: str, token: str, key: str = ""):
    url = f"http://{ip}:{port}/opens1/ota/bundle"
    print(f"[3/4] Uploading OTA bundle over Wi-Fi to {url}...")
    headers = {
        "Content-Type": "application/gzip",
        "X-OpenS1-SHA256": bundle_sha,
    }
    if token:
        headers["X-OpenS1-Token"] = token
    if key:
        headers["X-Api-Key"] = key

    req = urllib.request.Request(url, data=bundle, headers=headers, method="POST")
    with urllib.request.urlopen(req, timeout=60) as resp:
        body = json.loads(resp.read().decode("utf-8"))
        print("      Printer response:", body)


def verify_live(ip: str, port: int, expected_build_id: str, expected_bin_sha: str, key: str = ""):
    url = f"http://{ip}:{port}/opens1/ota/status"
    print(f"[4/4] Waiting for Kobra S1 to restart opens1-daemon and verifying live status...")
    time.sleep(2.5)
    headers = {"X-Api-Key": key} if key else {}
    deadline = time.time() + 30
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(urllib.request.Request(url, headers=headers), timeout=4) as resp:
                st = json.loads(resp.read().decode("utf-8"))
                if st.get("build_id") == expected_build_id or st.get("binary_sha256") == expected_bin_sha:
                    print(f"[SUCCESS] Printer is LIVE on Wi-Fi update! build_id={st.get('build_id')} sha256={st.get('binary_sha256','')[:16]}...")
                    # Also sync printer local clock from this PC (it has no clock battery)
                    try:
                        treq = urllib.request.Request(
                            f"http://{ip}:{port}/opens1/time",
                            data=json.dumps({"unix": int(time.time())}).encode("utf-8"),
                            headers={"Content-Type": "application/json", **headers},
                            method="POST",
                        )
                        urllib.request.urlopen(treq, timeout=4).read()
                    except Exception:
                        pass
                    return
        except Exception:
            pass
        time.sleep(1.5)
    raise RuntimeError("Timed out waiting for printer to come back online with new build_id")


def main():
    ap = argparse.ArgumentParser(description="Push OpenS1 firmware update to Kobra S1 over local Wi-Fi")
    ap.add_argument("--ip", required=True, help="Local IP address of your Kobra S1")
    ap.add_argument("--port", type=int, default=80, help="HTTP port (80 or 7125)")
    ap.add_argument("--token", default="", help="Optional X-OpenS1-Token if configured")
    ap.add_argument("--key", default="", help="The key from System, Password for this page, when the web page has a password")
    ap.add_argument("--binary-only", action="store_true", help="Only update opens1-daemon (skip scripts)")
    args = ap.parse_args()

    build_id = datetime.now().strftime("wifi-%Y%m%d-%H%M%S")
    arm_bin, bin_sha = build_arm_binary(build_id)
    bundle, bundle_sha = make_ota_bundle(arm_bin, include_scripts=not args.binary_only)
    push_bundle(args.ip, args.port, bundle, bundle_sha, args.token, args.key)
    verify_live(args.ip, args.port, build_id, bin_sha, args.key)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print(f"[ERROR] {exc}", file=sys.stderr)
        sys.exit(1)
