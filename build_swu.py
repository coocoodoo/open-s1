"""
Builds everything for a release into dist/:

    python build_swu.py

    OpenS1_v<version>_KS1.swu            installer for a USB stick
    Restore_Stock_KS1.swu                goes back to the stock firmware
    opens1_wifi_ota_v<version>.tar.gz    update for a printer that already runs OpenS1
    update.json                          tells printers about it; signed, see tools/signupdate

The printer only accepts update files packed with the manufacturer's password. It is not part of
this repository: put it in swu_password.txt next to this script or in the environment variable
SWU_PASSWORD. Without it, only the Wi-Fi update is built.
"""

import io
import os
import re
import shutil
import subprocess
import tarfile
import zipfile
import tempfile
from datetime import datetime

import deploy_wifi

OPENS1_DIR = os.path.dirname(os.path.abspath(__file__))
SCRIPTS_DIR = os.path.join(OPENS1_DIR, "scripts")
OUT_DIR = os.path.join(OPENS1_DIR, "dist")


def seven_zip() -> str:
    for c in ("7z", "7zz", r"C:\Program Files\7-Zip\7z.exe"):
        if shutil.which(c):
            return c
    raise FileNotFoundError("7-Zip is needed to pack the .swu files")


def swu_password() -> str:
    path = os.path.join(OPENS1_DIR, "swu_password.txt")
    if os.path.exists(path):
        with open(path, encoding="utf-8") as f:
            return f.read().strip()
    return os.environ.get("SWU_PASSWORD", "")


def version() -> str:
    with open(os.path.join(OPENS1_DIR, "main.go"), encoding="utf-8") as f:
        return re.search(r'OpenS1Version\s*=\s*"([^"]+)"', f.read()).group(1)


def read_lf(path: str) -> bytes:
    with open(path, "rb") as f:
        data = f.read()
    return data.replace(b"\r\n", b"\n")


def add_bytes(tf: tarfile.TarFile, arcname: str, data: bytes, mode: int):
    info = tarfile.TarInfo(name=arcname)
    info.size = len(data)
    info.mode = mode
    info.uid = 0
    info.gid = 0
    info.uname = "root"
    info.gname = "root"
    tf.addfile(info, io.BytesIO(data))


def build_swu(swu_out_path: str, setup_entries: list[tuple[str, bytes, int]]):
    os.makedirs(os.path.dirname(swu_out_path), exist_ok=True)
    if os.path.exists(swu_out_path):
        os.remove(swu_out_path)

    with tempfile.TemporaryDirectory() as tmp:
        upd_dir = os.path.join(tmp, "update_swu")
        os.makedirs(upd_dir, exist_ok=True)

        tar_path = os.path.join(upd_dir, "setup.tar.gz")
        with tarfile.open(tar_path, "w:gz") as tf:
            for arcname, data, mode in setup_entries:
                add_bytes(tf, arcname, data, mode)

        # Match stock archive layout (update_swu/setup.tar.gz + .gitkeep)
        with open(os.path.join(upd_dir, ".gitkeep"), "wb") as f:
            f.write(b"")

        # Pack with ZipCrypto (exact cipher required by BusyBox/Info-ZIP unzip on RV1106)
        cmd = [
            seven_zip(),
            "a",
            "-tzip",
            "-mem=ZipCrypto",
            f"-p{swu_password()}",
            swu_out_path,
            "update_swu",
        ]
        res = subprocess.run(cmd, cwd=tmp, capture_output=True, text=True)
        if res.returncode != 0:
            raise RuntimeError(f"7z failed:\n{res.stdout}\n{res.stderr}")
    print(f"Built {swu_out_path} ({os.path.getsize(swu_out_path):,} bytes)")


def sign_update(ver: str):
    """update.json tells printers that look on GitHub about this version. Without the key there is
    none, and printers do not see the release; everything else works."""
    out = os.path.join(OUT_DIR, "update.json")
    if os.path.exists(out):
        os.remove(out)  # one of an older version would offer that one
    key = os.environ.get("OPENS1_UPDATE_KEY") or os.path.join(OPENS1_DIR, "..", "keys", "open-s1-update.key")
    if not os.path.exists(key):
        print("No update key (see tools/signupdate): update.json was not made. Printers will not see this release.")
        return
    subprocess.run(["go", "run", "./tools/signupdate", "-key", os.path.abspath(key), "-version", ver,
                    "-bundle", os.path.join(OUT_DIR, f"opens1_wifi_ota_v{ver}.tar.gz"), "-out", OUT_DIR], cwd=OPENS1_DIR, check=True)


def main():
    os.makedirs(OUT_DIR, exist_ok=True)
    ver = version()
    arm_bin, _ = deploy_wifi.build_arm_binary(datetime.now().strftime("%Y%m%d-%H%M%S"))
    bundle, _ = deploy_wifi.make_ota_bundle(arm_bin, include_scripts=True)
    with open(os.path.join(OUT_DIR, f"opens1_wifi_ota_v{ver}.tar.gz"), "wb") as f:
        f.write(bundle)
    sign_update(ver)
    with zipfile.ZipFile(os.path.join(OUT_DIR, f"OrcaSlicer_presets_v{ver}.zip"), "w", zipfile.ZIP_DEFLATED) as z:
        for folder, _, names in os.walk(os.path.join(OPENS1_DIR, "profiles")):
            for name in sorted(names):
                path = os.path.join(folder, name)
                z.write(path, os.path.relpath(path, os.path.join(OPENS1_DIR, "profiles")))
    if not swu_password():
        print("No SWU password (see the top of this file): the .swu files were not built.")
        return

    def script(name: str) -> bytes:
        return read_lf(os.path.join(SCRIPTS_DIR, name)).replace(b"@VERSION@", ver.encode())

    with open(arm_bin, "rb") as f:
        daemon_bytes = f.read()
    build_swu(os.path.join(OUT_DIR, f"OpenS1_v{ver}_KS1.swu"), [
        ("./update.sh", script("update_install.sh"), 0o755),
        ("./opens1/opens1-daemon", daemon_bytes, 0o755),
        ("./opens1/start_opens1.sh", script("start_opens1.sh"), 0o755),
        ("./opens1/watchdog.sh", script("watchdog.sh"), 0o755),
        ("./opens1/restore_stock.sh", script("restore_stock.sh"), 0o755),
        ("./opens1/hosts.sinkhole", script("hosts.sinkhole"), 0o644),
    ])
    build_swu(os.path.join(OUT_DIR, "Restore_Stock_KS1.swu"), [("./update.sh", script("update_restore.sh"), 0o755)])


if __name__ == "__main__":
    main()
