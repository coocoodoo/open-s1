# Changes to the published Klipper-go source

This folder is Anycubic's published Klipper-go source (GPL-3.0, commit `02d4164`) with the changes
below, made in December 2026 so that it can drive an Anycubic Kobra S1 on its own. It stays under
the GPL-3.0, like Open S1 itself since its version 1.2.0. It is a program of its own: Open S1 only
starts it and talks to it over a socket.

Status: it has run on one Kobra S1, where it homed, heated, measured the bed, loaded from the ACE Pro
and printed 20 mm cubes. The flow test and the vibration test (see below) have so far **only run
against the pretend printer**.

## Why changes were needed

The published source is most of the printer's motion engine, but not all of it. Some parts were
held back (nozzle-touch leveling with automatic Z offset, the ACE Pro hub, flow calibration,
power loss recovery, time lapse, the light), and several published parts differ from what the
printer's own program does. Every change below either rebuilds a missing part from how the
printer behaves, or brings a published part in line with it.

## Changed files

| File | Change | Why |
|---|---|---|
| `project/Mcu.go`, `project/serialhdl.go`, `project/k3c.go` | A run without chips (`-d`), reading the chip's command list from a file; fix for the `PWM_MAX` constant | To check a config on the PC |
| `project/msgproto.go` | Numbered lists in the chip's command list are read as numbers | The Kobra S1's chips use them |
| `project/Webhooks.go` | `objects/list` no longer comes back empty | Front ends ask it first |
| `project/configfile.go` | Saved values can live in `printer_mutable.cfg` (see below); repeated options are tolerated | The printer keeps its calibration there, and its config repeats options |
| `project/extras_probe.go` | `weighted` way of combining touches | In the printer's config |
| `project/extras_resonance_tester.go` | `hz_per_sec` may be up to 4; a result is put to use at once; a stop ends the test within a second or two, and whatever ends it, the printer's limits and its vibration correction come back; a slanted axis no longer comes out empty | In the printer's config; as the printer's own program does; nothing could end the test |
| `project/extras_lis2dw12.go` | Knows the second vibration sensor that is built into some heads (SC7A20): its own registers and range, and the head's chip is told which one it reads | The published code refuses it |
| `project/extras_input_shaper.go` | `SET_INPUT_SHAPER` works: it had a form the program cannot call, refused a command that names no type, and took over a new value only when type, strengths and times all changed | A measured value was never used |
| `project/extras_shaper_calibrate.go`, `project/s1_background.go` | A calculation that fails ends its command. Before, it ended the whole program or left it waiting for ever | Long calculations run beside the program |
| `project/extras_cs1237.go` | Can pass on every single reading of the force gauge with its moment | For the flow test |
| `project/extras_fan_generic.go`, `project/importlib.go` | Rewritten: speed table, status | Chamber and filter fans of this printer |
| `project/extras_filament_tracker.go` | Takes the pin names of the printer's config | Would not load |
| `project/extras_ota.go` | Chip firmware updates are off unless `allow_update` is set; chip name read correctly | An engine under test must not flash chips |
| `project/extras_safe_z_home.go` | Homing in the printer's order: small step away, Y then X as separate moves, lowered acceleration, Z hop from the remembered height, `HOME_Y`, `HOME_XY` | Follows the printer's own program |
| `project/extras_homing.go`, `project/extras_cs1237.go` | The force sensor is switched and reset around every touch in the printer's order; settle time after each lift; sensor forced off after an error; a safety net that switches it on if a touch ever starts without it | Without the sensor on, nothing stops the nozzle at the bed |
| `project/extras_virtual_sdcard.go` | `white_lists`: a print file may only use G, M, T words and the listed commands | Print files for this printer are written with that in mind |
| `project/extras_virtual_sdcard.go`, `project/extras_pause_resume.go` | A print job tells the other parts when it starts, pauses, goes on, is cancelled, ends or fails (`virtual_sdcard:start_print`, `pause_print`, `resume_print`, `cancel_print`, `finish_print`, `error_print`, and `after_cancel`, `after_error` once those are through). What a start handler raises stops the job with that text; a job counts as complete once the finish handlers are through; a cancel always ends as cancelled | The filament hub loads at the start, helps the extruder while printing and pulls the filament back at the end |
| `project/importlib.go` | The config section `[filament_hub]` loads the new hub file | The printer's config names the hub that way |
| `project/Reactor.go` | The main loop runs as a task of its own, and `Run()` waits for its end | In the published code `Run()` never came back when the loop ended in another task than the one it began in. That is what happens at every restart (`FIRMWARE_RESTART`, a chip that must be set up anew), so the program hung there for good |
| `project/k3c.go` | A restart is a new process: the program starts itself anew in place, with the same number, folder and arguments (falls back to the restart inside the process if that is not possible) | Nothing of the ended run stays behind |
| `common/logger/logger.go` | A log flush that fails no longer ends the program | The console cannot be flushed when it is a pipe or `/dev/null`, which is how Open S1 starts the engine. The flush runs right before the program starts itself anew, so every restart ended the program instead |
| `project/Mcu.go` | A chip found shut down at the first connect is restarted once, instead of given up on | The engine before this one may have left the chips that way |
| `project/k3c.go`, `project/Mcu.go` | Started with `K3C_RESET_CHIPS=1`, the program only restarts the printer's chips and ends (0 when every chip got its restart command, 1 otherwise, never longer than 20 seconds) | A chip keeps the setup an engine gave it. The stock engine cannot take over a setup that is not its own, so the chips are restarted before it is started again |
| `project/extras_tmc_uart.go` | Unlock the UART mutex immediately via `defer` in `Get_register`; check `IFCNT` read errors in `Set_register` instead of storing `-1` and panic with a `string` on failure; safe type assertions and raw-byte debug logging in `reg_read`; read `"MCU"` constant in `build_config` | Prevents a transient read failure from poisoning subsequent TMC writes, prevents mutex deadlock on panic, and logs raw bytes on decode failures |
| `project/extras_tmc.go` | Restore configured `toff` (3) instead of hardcoded `1` in `_do_enable` and revert `toff` to `0` on failure; format panic values as `string` in `_do_enable`/`_do_disable`; write `GCONF` and `SLAVECONF` first (then sorted registers) in `_init_registers`; return early on `DRV_STATUS`/`GSTAT` read error in `Start_checks()`; check `_query_phase()` error and fix pointer format in `_handle_sync_mcu_pos`; return early in `TMCVirtualPinHelper` for non-matching endstops | Keeps driver init deterministic, avoids half-enabled state on UART failure, and fixes error/phase/endstop helper bugs |
| `project/k3c.go` | Check `in_shutdown_state` before `message_ready` in `get_state_message()`; format `msg` safely in `Invoke_shutdown` (and guard `reactor != nil`); wrap `Invoke_shutdown` in a closure in `Run()` | Ensures any shutdown trigger (whether `error`, `string`, or reactor callback) transitions to `"shutdown"` and runs all `project:shutdown` handlers instead of staying `"ready"` |
| `project/extras_homing.go` | `Check_no_movement()` reads a missing `debuginput` correctly; homing stops when the program is shut down; the motors are switched off after any failed homing, not only after some kinds of error. | A failed driver switch-on was followed by a homing that "succeeded" without moving. |
| `project/extras_safe_z_home.go` | `G28` stops at every step when the program is shut down, and switches the motors off when it fails. | Same fault: positions must not count as known after a homing that did not happen. |
| `project/extras_filament_tracker.go` | The two sensor pins are sampled every 15 ms from 3 samples (published: every 5 ms from 31). Filament counts as present when the detect pin reads high (above 0.70) and as gone when it reads low (below 0.30); the encoder pin only counts pulses, one per change from low to high. A detect reading stuck in the middle is reported by `Is_tracker_error`. | Proven on the printer: the published sampling kept the main chip busy without a pause, so the motor drivers' answers were lost and no motor could be switched on; and the published rule took an empty feed path for filament, so every print stopped with "unknown filament in tracker". |
| `project/extras_gcode_move.go` | `M221` is registered (its function had a name the registration could not find); `M73` is accepted and ignored. | The flow factor of a print was silently dropped. |
| `project/extras_fan.go` | A fan keeps the shutdown speed its caller asks for (the published code set it to 0 for every fan). | The hot end fan must keep running when the program shuts down with a hot nozzle. |
| `project/extras_bed_mesh.go` | `BED_MESH_CALIBRATE ADAPTIVE=1` takes its area from the running job's file (`; first_layer_print_min/max`), else from the file's objects; with neither it measures the whole bed. `MESH_MIN`, `MESH_MAX` and `PROBE_COUNT` of a command are read on a rectangular bed. | On the printer the area under a part in the middle came out as the front left corner (an empty list of points gave a box at X0 Y0), and an area in the command was ignored because the code asked whether a radius was set, which it always is (0). |
| `project/extras_probe.go`, `project/extras_s1_print.go`, `project/gcode.go`, `project/Webhooks.go` | New request `s1/abort`, and a cancel that is announced does the same: a script that the web interface sent ends between two of its commands ("Stopped: the rest of the commands was not run"), and a measurement of many points inside it ends at its next point with the nozzle lifted ("The measurement was stopped"). A command that has begun is not cut otherwise, and a print file's own commands are left alone. | Nothing gets past a running command, so a stop on the screen did nothing for minutes while the bed was measured. |
| `project/extras_filament_tracker.go` | Counts how far the wheel has turned (`wheel_length`). | For noticing filament that is stuck. |
| `project/extras_pause_resume.go`, `project/extras_idle_timeout.go`, `project/extras_gcode_move.go` | A pause is announced once the last move of the file is through; a print that was parked goes back by its own way instead of straight across the plate; a paused print never times out, so the bed stays warm and the motors stay on; the state of the coordinates can be read for the note about the place of a print. | For pauses, refills and power cuts. |
| `tools/pretend_printer.py` | Driver line faults can be switched on; the filament sensor pins read as measured on the printer; fan pins report when they switch. | Tests for the faults above. |

## New files

| File | What it is |
|---|---|
| `project/configfile_mutable.go` (+ test) | Reading and saving `printer_mutable.cfg`. With `USE_MUTABLE_CONFIG=1`, `SAVE_CONFIG` writes only there, never rewrites `printer.cfg`, never restarts |
| `project/extras_last_z.go` | Remembers the last bed height in the same file and form as the printer's own program |
| `project/extras_s1_print.go` (+ test) | Print start `G9111`, brush `G9112`, `M900`, `M117`, `SNAPSHOT`, `SDCARD_RESUME_PRINT`, the web requests a front end sends before a print, and the chamber light (`led/set_led`, `M1011`). After a cancelled or failed job: heaters and part fan off, nozzle lifted 5 mm. `TOUCH_CHECK` watches the nozzle's touch sensor without moving, to prove it before the first touch. Loaded for the config sections `[printer_marco]` and `[led_pin]` |
| `project/extras_s1_hub.go` (+ test) | The ACE Pro as the printer's own program runs it, for the config section `[filament_hub]`: finds and opens the hub's port, status object `filament_hub`, web requests `filament_hub/*`, loading and unloading (`FEED_FILAMENT`, `UNWIND_FILAMENT`, `UNWIND_ALL_FILAMENT`), the cut (`CUT_FILAMENT`), purging (`EXTRUDE_FILAMENT`, `CLEAN_PIPE`), `TEST_HUB ACTION=14/15`, drying, tool changes `T0`..`T15` inside a print with the slot choice from `<file>.acm`, feed assist while printing, pull-back at the end of a job. Uses the port, checksum and frame marks of the published `extras_ace_commun.go`; the published `[ace]` object is untouched. Saved hub settings are read from the printer's file but only written to `ams_config.cfg` in the engine's own folder |
| `project/extras_s1_watch.go` (+ test) | Watching the filament in a print. The spool ran out: the print pauses, or goes on with another slot that holds the same material in the same colour (`auto_refill`). Filament that a command takes out on purpose does not count until the extruder goes on forward. The filament is stuck or tangled: the ACE reports that it has been pushing for ten seconds without a break (`cont_assist_time`; the idea is from the project ACEPRO), and the wheel of the filament sensor stands still meanwhile. The wheel alone is a poor witness, so without an ACE it has to follow first and then stand for half a metre (`stuck_detect`). In a pause the head parks over the chute, only the nozzle cools down after a while, and on resume the nozzle is heated and cleared before it goes back to the part. `RUNOUT_PAUSE`, `REFILL_FILAMENT`. The status object says under `features` which of all this the engine can do |
| `project/extras_s1_power.go` | Going on after a power cut. About every two seconds the place of the print is written down, only for moves that are finished: position in the file, height, temperatures, fans, limits, bed map, filament. After the cut the bed is heated, the nozzle lifted off the part, X and Y homed beside it, and the print goes on at that line. The height is taken from the note, because Z cannot be homed with a part on the plate |
| `project/extras_s1_layers.go` (+ test) | Counts the layers of a print file and pauses exactly before a chosen one (request `s1/pause_at`). `PAUSE`, `M600`, `M601`, `M0`, `M1` and `M226` in a file pause the print |
| `project/extras_s1_box.go` (tests with the hub's) | The links to the ACE Pros, up to four. Each has a number, which goes by the USB socket it is plugged into: the one with the shorter way to the printer comes first, and the place is written down with its number (`ace_places` in `ams_config.cfg`), so that slots do not change from one day to the next. A slot is one number everywhere, `ace * 4 + index`. Two ACEs with the same name in `/dev/serial/by-id` are both found through `/sys/class/tty`. Tried with two pretend ACEs only |
| `project/extras_s1_flow.go` (+ test) | The flow test, `PA_AUTO_CALIBRATE`: finds pressure advance with the force gauge in the head. Over the waste chute the extruder changes between a slow and a fast speed with pressure advance off, the gauge is read 250 times a second, and the time constant is looked for with which the steps the extruder really made explain the readings. A second way to work it out must agree, or the result is refused. No table and no factor for a nozzle is needed. The method is our own; that the gauge can do this was shown by the printer's own program and by [Jupsi/flow_calibration](https://github.com/Jupsi/flow_calibration). The last measurement stays in `/tmp/open-s1-flow.csv`. Asked for with `flow/flow_cali`, it runs at the start of a print once the nozzle is full |
| `project/extras_vibration_test.go` | Unit tests of the vibration test with a frame that rings at a known frequency |
| `project/tmc_uart_test.go` | Unit tests for TMC UART mutex unlock on panic, transient `IFCNT` recovery and 5-failure panic/reset, deterministic `_init_registers` order, `_do_enable` `toff` restore/revert, `Invoke_shutdown` message-type handling, and homing zero-movement / string-panic handling |
| `tools/` | Build scripts for WSL (`build_wsl.sh`), the pretend printer (`pretend_printer.py` with opt-in TMC UART fault/overlap injection, `pretend_run_wsl.sh`), the pretend ACE Pro with its model of where the filament is (`pretend_ace.py`, switched on with `ACE=1`), a vibration sensor on a frame that rings and a nozzle whose pressure lags behind the extruder (`RING_X`, `ACCEL`, `PA_TRUE` ...), test clients and config checkers |

## Not in this program yet

- Of the ACE Pro: slot recalibration, switching the tag reader, the slicer's own
  flush table (a simple rule by colour distance decides how much is pushed out after a change),
  a second-generation ACE. Each refuses or is skipped with one line.
- Time lapse and object detection.
- A separately measured Z offset after the touch: zero is where the nozzle touches the bed.

## Trying it

    tools/build_wsl.sh test          # unit tests
    tools/build_wsl.sh x64           # PC build      -> dist/x64
    tools/build_wsl.sh arm           # printer build -> dist/arm
    tools/pretend_run_wsl.sh <printer.cfg> <chip command list> <requests file>

The chip command list and the printer's config are not part of this folder: they come from the
printer and are not ours to publish.
