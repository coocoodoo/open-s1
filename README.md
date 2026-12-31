<p align="center">
  <picture>
    <source media="(prefers-color-scheme: light)" srcset="docs/images/logo_light.svg">
    <img src="docs/images/logo_dark.svg" alt="Open S1" width="420">
  </picture>
</p>

Open S1 replaces the interface and the cloud services of the **Anycubic Kobra S1** with a local touchscreen and
web interface. Print from OrcaSlicer over your own network, with a live 3D view of the part, the ACE Pro, camera,
timelapses and calibration. No account and no cloud.

It runs next to the printer's own motion software (`gklib`), which stays in place and is not part of this repository.
Since 1.2.0 there is also an **open motion engine** to try in its place, built from the source Anycubic published: see
[The open engine](#the-open-engine).

> [!WARNING]
> This is an unofficial project, not made or supported by Anycubic. Installing it is at your own risk and may
> affect your warranty. It is developed and used on one Kobra S1, with automated tests behind every change, and
> **only one other printer is known to run it so far**. Stay near the printer for the first prints.

![Web page while printing](docs/images/web_printing.jpg)

| Boot splash | Touchscreen |
| --- | --- |
| ![Boot splash](docs/images/boot_splash.gif) | ![Touchscreen while printing](docs/images/touch_printing.png) |

## What it does

- **Touchscreen and web page** with the same functions: temperatures, motion, fans, speed, bed mesh, nozzle and
  flow calibration, ACE Pro slots and dryer, files, health.
- **3D view** of the part in the colour of the loaded spool. It fills in layer by layer while printing.
- **OrcaSlicer** connects as an Octo/Klipper printer (Moonraker and OctoPrint interfaces). Presets for it are in
  [profiles](profiles) and in every release. Its sync button takes over the material and colour of every ACE slot.
- **ACE Pro:** say what is in each slot, on the printer or on the web page. A print gets its slot by material and
  colour, or you choose. Prints with several filaments, each at its
  own temperature and flow value. Unloads without leaving loose loops on the spools.
- **Automatic calibration:** each print starts with what it needs and nothing else. The nozzle is cleaned
  every time. The bed is measured only under the part and its purge line: about a minute for a small part, where the
  whole bed takes six. After that a few touches around the part show whether that map still fits, and only a bed that
  has changed is measured again. A new filament is measured once and remembered, vibration is measured now and then.
  You can skip it.
- **Flow test print:** choose the smoothest of seven pads, and every later print with that filament uses its value.
- **First layer test:** choose the best of seven pads, and every later print starts at its height.
- **Ghosting test:** a tower shows how hard the printer may accelerate before waves appear behind the corners.
- **First layer height** can be adjusted while printing and kept for every print.
- **Continue after a power cut**, print history, timelapses that play in the browser, and a camera check that can
  pause a failed print.
- **Errors in plain words:** every error the printer's motion software reports comes with what it means and what to
  do, on the touchscreen and on the web page.
- **Looks after itself:** keeps the logs in memory short, switches forgotten heaters off, reports a motion system
  that does not answer, and starts its own screen anew if it ever gets stuck. The web page shows the printer's screen,
  and a click there is a tap.
- **Messages to your phone** through your own [ntfy](https://ntfy.sh) server or Home Assistant, with a picture from the
  camera: the first layer begins, a print is done, stopped or waits for you. Off until you set it up, and only to a
  server on your own network. The **?** on the web page and the [install guide](docs/INSTALL.md#7-messages-to-your-phone)
  say how.
- **Wi-Fi from the touchscreen:** choose a network from a list and type its password on a screen keyboard. If it does
  not connect, the printer goes back to the network from before.
- **Updates from GitHub**, if you switch them on: a daily look for a new version, what it brings, and a signed
  update that installs itself when the printer is not in use. This is the only time Open S1 talks to the internet.
- **Updates over Wi-Fi**, with a way back to the previous version, and a USB file that restores the stock interface.
- **A tune when a print is done:** if you like, the motors play Ode to Joy, Für Elise or Jingle Bells after a print
  that ended well. The switch is on the web page and on the touchscreen.

## The open engine

The printer's motion software, `gklib`, is closed. Anycubic published most of its source as
[Klipper-go](https://github.com/ANYCUBIC-3D/Klipper-go) under the GPL. The folder [`engine/`](engine/) holds that
source with the changes it needed to run a Kobra S1 by itself: the parts that were left out of the published code
(homing in the printer's order, the touch of the nozzle on the bed, the ACE Pro) and the faults the real printer
showed. [`engine/OPEN_S1_CHANGES.md`](engine/OPEN_S1_CHANGES.md) lists every change and why.

**It is an experiment.** On the one printer it has run on, it homes, heats, loads from the ACE Pro, printed 20 mm
cubes from start to end and pulled the filament back, with Open S1's nozzle clean and the bed measured only under the
part before the print. Since 2026-12-30 it also has a flow test with the force sensor in the head and a vibration
test, which so far have only run against a pretend printer. Continuing after a power cut is not in it. A print in two
colours has not been tried with it.

- Nothing starts it by itself. Under **System → Motion engine** on the web page you upload the engine's files
  (`open-s1-engine_arm.tar.gz` of the release holds them: `gklib`, `libc_helper.so`, `VERSION`) and switch. Once the
  files are there, the touchscreen can switch, too: **Settings → Print options**, second page.
- The stock engine is never changed and always one step away: "Use stock engine", or switching the printer off and
  on, brings it back. If the open engine stops for any reason, the stock engine starts again within seconds.
- After an emergency stop the printer needs a full power cycle (off at the switch, 15 seconds, on): see
  [Troubleshooting](docs/INSTALL.md#10-troubleshooting).
- To build it: `engine/tools/build_wsl.sh arm` on Linux or in WSL (Go and a C cross compiler for ARM). It needs the
  list of commands of the printer's chips to run against a pretend printer on a computer; that list comes from the
  printer's firmware and is not in this repository.

## Install

You need a Kobra S1 that is already connected to your Wi-Fi, and a USB stick. Download the files from the
[latest release](../../releases) and follow [docs/INSTALL.md](docs/INSTALL.md). Keep `Restore_Stock_KS1.swu` at hand:
it brings the stock interface back, even without Wi-Fi.

The current version is **1.4.1**, of 2026-12-30. [CHANGELOG.md](CHANGELOG.md) lists every version with its
date and what changed.

Developed against stock firmware 2.7.3.7. Other models and firmware versions are untested. The installer does not
write to the bootloader, kernel or system partitions.

## Security

The web page and its interfaces have no password, as is usual for Moonraker. Anyone on your network can control the
printer. Do not forward its ports to the internet.

The printer sends nothing on its own. Two things talk to somebody else, and both are off until you switch them on:

- **Messages to your phone** go, with pictures from the camera, to the one server you enter, and only when that has an
  address on your own network. The access token stays on the printer.
- **Updates from GitHub** ask the release page of this project for a newer version. Nothing about the printer is sent.

## Build it yourself

You need Go 1.26 or newer, Python 3 and, for the USB files, 7-Zip.

```
go test ./...
python build_swu.py
```

The results are in `dist/`. The printer only accepts USB update files packed with the manufacturer's password, which
is not in this repository; see the top of `build_swu.py`. Without it you still get the Wi-Fi update.

To build and send an update to a printer that already runs Open S1:

```
python deploy_wifi.py --ip <printer address>
```

| Files | Part |
| --- | --- |
| `main.go`, `klipper.go`, `moonraker.go`, `websocket.go` | program start, connection to `gklib`, interfaces for slicers |
| `gcode_prep.go`, `print_start.go`, `job_status.go`, `resume.go` | checking and starting prints, status, power cuts |
| `calibrate_*.go`, `nozzle_clean.go`, `bed_area.go`, `bed_check.go` | automatic calibration, clean nozzle, bed leveling under the part, quick bed check, filament memory, flow calibration |
| `flowtest.go`, `layertest.go`, `ghosttest.go` | test prints with seven pads or sections |
| `tasks.go`, `idle_heat.go` | long jobs in the background and the messages at their end, forgotten heaters |
| `notify.go` | messages to a phone, the first layer, a print that pauses by itself |
| `saved_files.go`, `file_cache.go`, `log_cap.go` | saving settings safely, small files kept in memory, logs kept short |
| `preview_*.go`, `web/viewer3d.js` | 3D previews |
| `touch_*.go`, `boot_splash.go`, `fbui_linux.go`, `screen_routes.go` | touchscreen, and its picture for the web page |
| `web/` | web page |
| `scripts/` | start, watchdog, installer and restore scripts on the printer |
| `engine/` | the open motion engine: Klipper-go with our changes, a program of its own |
| `tools/` | generators for the logo, the drawing of the printer and the OrcaSlicer presets |

## License

Open S1 is free software under the [GNU General Public License, version 3](LICENSE), from version 1.2.0 on (earlier
versions were published under the MIT License). The engine in `engine/` is Klipper-go, which is Klipper translated
to Go: copyright of their authors and of Anycubic, GPL-3.0, with our changes under the same licence. The libraries and
the typeface Open S1 uses have their own licenses, see
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

## Credits

The 0.6 mm presets start from the values of the official Kobra S1 and Kobra S1 Max profiles in
[OrcaSlicer](https://github.com/OrcaSlicer/OrcaSlicer), the filament presets also from its generic ones.

Built with [oksvg](https://github.com/srwiley/oksvg), [rasterx](https://github.com/srwiley/rasterx) and the Go
project's libraries, and the Roboto typeface. See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

Anycubic, Kobra and ACE Pro are names of their owner and are only used to say what this works with.
