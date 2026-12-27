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

> [!WARNING]
> This is an unofficial project, not made or supported by Anycubic. Installing it is at your own risk and may
> affect your warranty. The features new in v1.0 have passed automated tests and a simulator, but this exact build
> has **not yet run on a printer**. Stay near the printer for the first prints.

![Web page while printing](docs/images/web_printing.jpg)

| Boot splash | Touchscreen |
| --- | --- |
| ![Boot splash](docs/images/boot_splash.gif) | ![Touchscreen while printing](docs/images/touch_printing.png) |

## What it does

- **Touchscreen and web page** with the same functions: temperatures, motion, fans, speed, bed mesh, nozzle and
  flow calibration, ACE Pro slots and dryer, files, health.
- **3D view** of the part in the colour of the loaded spool. It fills in layer by layer while printing.
- **OrcaSlicer** connects as an Octo/Klipper printer (Moonraker and OctoPrint interfaces).
- **ACE Pro:** picks the slot by material and colour, or lets you choose.
- **First layer height** can be adjusted while printing and kept for every print.
- **Continue after a power cut**, print history, timelapses that play in the browser, and a camera check that can
  pause a failed print.
- **Updates over Wi-Fi**, with a way back to the previous version, and a USB file that restores the stock interface.

## Install

You need a Kobra S1 that is already connected to your Wi-Fi, and a USB stick. Download the files from the
[latest release](../../releases) and follow [docs/INSTALL.md](docs/INSTALL.md). Keep `Restore_Stock_KS1.swu` at hand:
it brings the stock interface back, even without Wi-Fi.

Developed against stock firmware 2.7.3.7. Other models and firmware versions are untested. The installer does not
write to the bootloader, kernel or system partitions.

## Security

The web page and its interfaces have no password, as is usual for Moonraker. Anyone on your network can control the
printer. Do not forward its ports to the internet.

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
| `preview_*.go`, `web/viewer3d.js` | 3D previews |
| `touch_*.go`, `boot_splash.go`, `fbui_linux.go` | touchscreen |
| `web/` | web page |
| `scripts/` | start, watchdog, installer and restore scripts on the printer |
| `tools/` | generators for the logo and the drawing of the printer |

## License

Open S1 is available under the [MIT License](LICENSE). The libraries and the typeface it uses have their own licenses, see
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

## Credits

Built with [oksvg](https://github.com/srwiley/oksvg), [rasterx](https://github.com/srwiley/rasterx) and the Go
project's libraries, and the Roboto typeface. See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

Anycubic, Kobra and ACE Pro are names of their owner and are only used to say what this works with.
