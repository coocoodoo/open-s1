# Changelog

## 1.5.2 (2027-01-01)

**Critical fix.** The printer could keep the wrong material for a slot, and a flow test or a print would then use the wrong
temperature. If you changed a material on the touchscreen before, look at the slots once more. This version also holds
the critical fixes of 1.5.1 for the open engine; update the engine's files too if you have not yet.

- **Fixed: the material of a slot did not change on the touchscreen.** Tapping PETG at the top only showed the PETG
  materials, and Save kept the old one, for example PLA, with the new colour. Now the tap chooses PETG, and the row
  below is for special kinds such as PETG-CF. The web page did not have this fault.

## 1.5.1 (2027-01-01)

**Critical fix if you print with the open engine.** It could stop a print that was fine, again and again. Update Open S1
and also the engine's files on the web page. Until then, switch off "Notice a stuck spool". With Anycubic's engine this
fault does not happen.

Both faults were found in a real print of almost three hours with the open engine. The fixes have been tested on a computer,
partly with the readings of that print, but not in a print on a real printer yet. The same goes for the new winding.

- **Fixed in the open engine: false alarm "the filament is stuck or the spool is tangled".** The check went by a small
  wheel in the filament's way, and with silk that wheel stood still for metres. Now the ACE Pro has to push for ten seconds
  without a break as well, while the wheel does not move. With a spool on the holder there is only the wheel: it has to
  follow well first and then stand for half a metre.
- **Fixed: with the open engine a print stopped before layer 2** for the camera's check and did not go on by itself, and
  no screen said why. Pauses before a chosen layer were without a reason in the same way.
- **Unloading winds back faster and goes forward less.** The ACE Pro turns the spool too little when it pulls back, and
  the emptier the spool is, the more stays loose. Before, every spool got the same seven strokes forward. Now the pulls
  are longer and twice as fast, and a stroke forward takes up only what is loose. On a spool that is nearly full that
  is less than half as much forward, in about half the time. Stay near the spool the first time.
- **It follows how full the spool is.** Enter how much is left on each spool under the ACE Pro. Without that, a spool that
  is about half full is assumed.
- **Fixed:** on a spool with less than about 200 g the strokes were too short, and loops stayed loose.
- The licences of two libraries that came with 1.5.0 are named in THIRD_PARTY_NOTICES.md.

## 1.5.0 (2026-12-31)

Everything in this version has been tested on a computer, against a pretend printer and with real pictures from the
printer's camera. On a real printer, with Anycubic's engine, these have been tried so far: a print from the waiting
list, the camera's check of the first layer, the tune at the end, the light, the screen at rest and the backup. Stay near it the first time you use something else.

- **A password for the web page.** Until now everybody on your network could use the printer. Set a password on the web
  page under System or on the touchscreen under Settings, Network. OrcaSlicer and other programs then need the key that
  is shown there. Forgotten? The touchscreen takes the password away.
- **The camera checks the first layer.** Switch it on, and a print stops before its second layer for about a minute. The
  camera compares the plate with the print file. If the layer is there, the print goes on by itself. If a good part of
  it is missing, it stays paused and tells you. It works with coloured filament. White, grey and black look too much
  like the plate, and then the check is left out and says so.
- **Better failure detection.** The camera now looks for plastic on the plate where the print has none, such as strands
  or a part that was dragged away. Before, it only noticed when the whole picture changed a lot. On your own computer
  you can also run the trained network of the open source project Obico, which works with every colour. The guide says how.
- **Filament left on each spool.** Enter how much is on a spool, on the printer or on the web page. Every print is
  subtracted. A print that needs more than is left says so before it starts, and nothing is refused.
- **Pause before a layer.** Choose one or more layers in the print dialog or while it prints, to change the colour or to
  put something in. Pauses that were set in the slicer work now, too.
- **Backup and restore.** Settings, calibrated filaments, slots, spool amounts, counters and the list of prints in one
  file, on the web page under System. Passwords and the Wi-Fi are not in it.
- **Automatic refill and stuck spools.** The switch for the refill now really tells the motion engine, also after a
  restart. Before, the screen could say "on" while the printer had it off. A second switch lets the printer notice a
  spool that is stuck or tangled. A paused print says why it is paused.
- **A waiting list, and prints that start later.** Press "Later" at a file: put it on the list, or let it start by itself
  at a time you choose, with the filament dried before if you like. The next print of the list starts with one press once
  you say that the plate is empty. A planned print is dropped as soon as anything else is printed in the meantime.
- **Light and air by themselves.** The light can go on for a print and off some time after it. For ABS, ASA and other
  filaments that smell, the air filter can run for ten minutes after the print, or slowly during it as well. All of
  this is off until you switch it on.
- **The touchscreen rests.** After ten minutes without a touch it gets dark, and a touch or a message wakes it. You can
  change the time, the brightness, or have it go off. With a PIN it locks as well. The emergency stop works without the
  PIN.
- **A helper for a clogged nozzle.** Under Settings, Unclog or on the web page it leads you from a hot push over a needle
  to a cold pull. The printer heats, pushes and cools, and only moves after you have said that your hands are out.
- **The page on your phone, also from outside.** A code on the touchscreen opens the page on your phone, and from the home
  screen it looks like an app. If you switch it on, the page can also be reached from outside your home without a VPN,
  through a server on the internet. That needs the password, and updates, the password, the backup and printer.cfg stay
  closed from there.
- **More than one ACE Pro.** The slots of a second ACE are 5 to 8. Both screens, the dryer, the refill and the open engine
  work with up to four of them. Tried with two pretend ones only.
- **Fixed:** the touchscreen could show another purge amount than the one the printer used at a colour change. Both screens
  show the engine's own number now, and a change stays after switching the printer off and on.
- **Fixed:** a message such as "Open S1 is updated" could lie over Pause and Stop on the touchscreen for a whole print.
  Good news waits there until the print is over now. Problems are still shown at once.
- **Fixed:** the tune at the end was never played after a real print, only with the test button. It plays as soon as the
  filament is out of the nozzle now. Files that are on the printer already are adjusted when they are printed the next
  time. After the tune the head stays where it is, so nothing moves while you take the part out.
- **Fixed:** the touchscreen said "Ready to print" for some seconds before "Finished".
- **The open engine caught up.** It pauses when a spool runs out, goes on with another slot that holds the same filament,
  notices filament that does not move, goes on after a power cut and pauses exactly before a chosen layer. Update the
  engine's files on the web page to get this. After a power cut Open S1 changes to that engine by itself when the print
  was running on it and you choose to continue.

## 1.4.2 (2026-12-30)

- **What you say is in a slot counts for both motion engines.** Each engine keeps a list of its own, and after switching
  the printer off and on it is always Anycubic's that runs: a slot that was set while the open engine ran had its old
  material and colour again. Open S1 remembers your choice now and tells the other engine.

## 1.4.1 (2026-12-30)

- **Say what is in each ACE slot, on the printer.** On the filament page every slot has a pencil: choose the material
  and one of 24 colours, make it lighter or darker, save. The web page has the same under **Change**, with any colour
  you like. A spool with a tag can go back to what the tag says.
- **OrcaSlicer's sync button works.** It takes over the material and colour of all four slots. With a 0.6 mm nozzle it
  takes the presets that come with Open S1, so silk gets the silk one. For that, set "Printer Agent" to Moonraker in
  the printer preset and import the filament presets again. The guide says how (docs/INSTALL.md, part 4).
- **A print finds its slot better.** A file sliced for silk goes to the silk spool, not to a plain one of the same
  material. A colour that is exactly the one of a slot goes before the spool that is already loaded: before, a pink
  part was printed in green when the green spool happened to be in the nozzle.
- **Fixed:** a name like "PLA Sparkle" was taken for nylon, because there is a "PA" in it, and heated to 270 °C for the
  test prints and for loading.
- **The motion engine on the touchscreen.** Settings, Print options has a second page: Anycubic's engine and the open
  one side by side, which of them runs, and a button to change over. It asks first, and it refuses while a print is
  running. A message says how it went. Until now this was on the web page only.
- **The open engine has a flow test and a vibration test now.** For the flow it pushes filament slowly and quickly in
  turns over the waste chute and feels with the force sensor in the head how late the pressure follows: that is the
  pressure advance, with no table and no factor for a nozzle. For the vibration it shakes the head and listens with
  the sensor in it, as Anycubic's engine does. Both are new and have only run against a pretend printer on a computer
  so far. Update the engine's files on the web page to get them.
- **Open S1 asks the engine that runs which tests it has.** With an older open engine the flow and vibration tests are
  left out by themselves. Before, they had to be switched off by hand.
- **Vibration values the open engine measured are kept for both engines.** The open engine works with a copy of the
  settings, and its values would have been gone after the next switch.
- **Fixed:** the dryer of the ACE showed a time left that was sixty times too long, and "Drying finished" could be left
  out.
- **Fixed:** the tune after a print was played where the head parks at the back, and there the head ran into the lever
  that clears the filament away. It is played at the very front now, above the print, and the head goes back to its
  place afterwards. When Open S1 does not know how tall the print on the plate is, it lifts the head all the way
  before it crosses the plate.

## 1.4.0 (2026-12-30)

- **Updates from GitHub.** Under Settings, Firmware, Updates on the touchscreen, or under System on the web page, Open
  S1 can look for a new version every day, show what it brings and install it. There are three choices. "Off" is how
  it comes: nothing is asked for. "Tell me" looks once a day and shows a message. "Install" also installs the version
  when nothing is printing, the heaters are off, every message has been read and nobody has used the printer for 30
  minutes.
- **Every update is signed.** A printer takes nothing from the release page that was not signed with the key of this
  project, so somebody who gets into the GitHub account cannot put a program on your printer. Nothing about the
  printer is sent.
- **The way back.** If a new version does not run well, the previous one comes back by itself, now together with its
  start scripts, and the bad version is not installed by itself again. "Go back" does the same by hand, on the
  touchscreen too, and says which version it leads to.
- **Messages to your phone.** Every message Open S1 shows, such as "Print finished" or "The print stopped", can also
  go to an [ntfy](https://ntfy.sh) server on your own network, all of them or only problems. Three more go only to the
  phone: the first layer begins, after all the heating and calibration, a print paused by itself, and the camera takes
  a print for failed. It is off until you set it up on the web page under System. Messages about a print bring a
  picture from the camera. The printer sends to local addresses only, also when a name leads elsewhere, and a server
  that does not answer never holds up a print. The **?** next to it says how to set it up. Written by
  [ryan-v2ts](https://github.com/ryan-v2ts), like the next two.
- **Or to Home Assistant.** The same messages can start an automation there through a webhook, which sends them on or
  does anything else with them. The help on the web page has the automation ready to copy.
- **A server with a certificate of its own** can be accepted. The printer remembers that one certificate and refuses any
  other.
- **The privacy check names what you switched on.** The line "Switched on by you" on the web page lists the daily look
  for updates and the messages to your own server, or says "Nothing".

## 1.3.0 (2026-12-30)

- **A Wi-Fi wizard on the touchscreen.** Settings, Network, "Choose a network" lists the networks nearby with their
  signal. Tap one, type its password on a screen keyboard, and the printer connects. If that does not work, it goes
  back to the network from before and the password is still there to be corrected. A hidden network can be typed by
  its name. Networks the printer cannot join (a personal login, WPA3 only, WEP) are listed and say why.
- **A screen keyboard** with capitals, digits and every sign a password may have. The password is shown as dots until
  "Show" is tapped, is forgotten when the page is left, and never gets into the log.
- **A wrong password is noticed sooner,** after about 20 seconds and no longer after a minute, and the message says so.
  This holds for the web page, too.
- **Fixed:** on a printer that never had a network, nothing had started the Wi-Fi, so a search found nothing.
- **Fixed:** networks with accented letters in their name were listed wrongly and could not be joined.
- **Fixed:** the touchscreen drew accented letters as "~", in the names of files, too.

## 1.2.1 (2026-12-30)

- **The tune's switch is on the touchscreen too.** Settings, then "Print options", has a line "Tune when a print is
  done" with its switch. The button next to the switch shows the chosen tune; a tap steps to the next one.

## 1.2.0 (2026-12-30)

- **Open S1 is now under the GNU General Public License, version 3.** Versions up to 1.1.17 were published under the
  MIT License and stay so. The reason is the next point: the open motion engine is built from GPL code, and one
  licence for the whole project is easier for everyone than two.
- **An open motion engine can be tried.** Anycubic published most of the source of the printer's motion software. An
  engine of our own is built from it. Its source is the folder [`engine/`](engine/) of this repository, and
  [`engine/OPEN_S1_CHANGES.md`](engine/OPEN_S1_CHANGES.md) lists every change to the published code. It stays a
  program of its own: Open S1 takes the engine's files, starts it in place of the stock engine and talks to it the
  same way. The box "Motion engine" under System on the web page shows which engine runs, takes the files and
  switches.
  - It is a test, switched by hand. Nothing starts the open engine by itself, and there is no switch during a print.
  - The stock engine is always one stop away. When the open engine ends, for whatever reason, the stock engine starts
    again within seconds, and Open S1 says so. After every restart of the printer the stock engine runs.
  - On the way back the printer's two chips are restarted while no engine runs. A chip keeps the setup the last engine
    gave it, and the stock engine does not get along with a setup that is not its own. The restart is done by the open
    engine's program in a mode of its own; its log is at `/opens1/logs?name=engine-reset`.
  - The open engine works on its own copies of the printer's settings, taken fresh at every switch. It never writes to
    the stock engine's files.
  - Its log can be read at `/opens1/logs?name=engine`, and what it says when it falls over at `name=engine-err`.
    `/opens1/logs` takes `bytes=` for more than the last 32 KB.
  - `/opens1/engine/settings` shows the settings files a switch would hand to the engine. It only reads.
  - What it has done on the one printer it was tried on: homing, heating, loading from the ACE Pro, 20 mm cubes in
    PLA from start to end, cutting the filament and pulling it back, and Open S1's preparation before a print: the
    nozzle clean on the plate and the bed measured only under the part (20 points in 1:44, where the whole bed takes
    almost six minutes). Not yet tried on it: a print in two colours, and a stop in the middle of a bed measurement
    (that one ran on a simulated printer only). Not in it yet: flow calibration with the force sensor, continuing
    after a power cut, the vibration measurement. Switch "flow" and "vibration" off in the automatic calibration
    while it runs.
  - Measuring the bed only under the part is simpler with it than with the stock engine: Open S1 names the area in
    the command itself. No helper job, and filament in the print head does not matter. (The published code measured
    the front left corner instead and ignored an area in the command; both are fixed, see the engine's change list.)
  - Stop ends a bed measurement at its next point, with the nozzle lifted and the heaters off. With the stock engine
    a measurement runs to its end. A stop while the printer homes takes effect when it has homed.
  - After an emergency stop while the open engine ran, the stock engine did not come back until the printer's power
    was switched off for 15 seconds: see Troubleshooting in `docs/INSTALL.md`.
- **A tune when a print is done.** The motors can play half a minute of music after a print that ended well: the
  print head moves left and right where the print left it, at the back, and the speed of each move is a note. Three tunes to choose
  from: Ode to Joy, Für Elise, Jingle Bells. Off until you switch it on, next to "Forgotten heaters" on the web page,
  where "Play" also plays it at once. Never after a cancelled or failed print, and only when the filament has been
  pulled back and the printer has nothing else to do. The head plays 10 mm above the highest point of the
  print and never moves down; when the printer is too low for 5 mm of room above the print, or the print was not
  watched from its start, there is no tune. A tune that is cut short gives the printer its print acceleration
  back. `/opens1/tune` lists the tunes, `POST /opens1/tune/play` plays.
- **Fixed:** the engine's files (8 MB) were refused by the upload, which allowed 4 MB.

## 1.1.17 (2026-12-28)

Found with the first print on 1.1.16.

- **Measuring the bed under the part measures all that the print needs.** In the first print on 1.1.16 the printer
  measured 9 points under the part in 55 seconds, as planned, but in a square of 100 mm, where the print also needs the
  strip for the purge line at the back. Open S1 saw that the map did not reach, did not use it and measured the whole
  bed, with a note. The cause was the area Open S1 named: 25 mm smaller on every side than needed, in the belief that
  the printer's motion software adds that much around it. It adds nothing. It measures the named area as it stands, and
  only an area smaller than 100 mm both ways is widened to that size. That is read from its program now, not guessed
  from one trial, and Open S1 names the whole area. For a small part in the middle that is 12 to 15 points.

## 1.1.16 (2026-12-28)

- **The bed is measured only under the part.** Bed leveling before a print measured the whole bed: 49 points, almost
  six minutes. A part in the middle of the plate needs about a dozen of them: under the part, under the purge line at
  the back and where the printer sets its height. Tried on the printer: 9 points took 48 seconds, and agreed with the
  map of the whole bed to 0.02 mm. This is the default now. The nozzle is cleaned on the plate first, as before.
  - The printer's motion software takes an area only from the file of a running job. So Open S1 starts a small job of
    its own that names the area, homes and waits, has the bed measured, and ends the job. The plan before a print
    says "Bed leveling under the part" and how long it takes.
  - The small map is kept next to the map of the whole bed, which stays as it is. The quick bed check works on the
    small map too: the next print of a part in the same place touches a few points and keeps it. A part somewhere else
    is measured anew.
  - The whole bed is measured as before when the part needs most of it, when the print comes from the spool holder,
    when filament is still in the toolhead (the motion software would cut it at the end of the small job; after a
    print from the ACE the toolhead is empty), when "Level the bed" is started by hand, and whenever the motion
    software does not do what is expected. The print start then says so and goes on.
  - A print that is started without leveling runs on the map of the whole bed, not on the small one of the print
    before.
  - It can be switched off: "Measure the bed only under the part" on the web page, "Only under the part" under
    Settings, Bed leveling on the touchscreen. The switch there that was called "Only under the part" is named for
    what it does: "Level before each print", in manual mode.
- The note "The last bed measurement covers another part of the plate" goes by the bed map the printer has in use,
  not by what Open S1 had asked for.

## 1.1.15 (2026-12-28)

Found with the first print of two materials, PLA below PETG, on 1.1.14. It printed each at its own temperature and with
its own flow value.

- **Every error of the printer is said in plain words.** The motion software reports about seventy errors, as a number
  and a few words of English, such as "filament hub unwind filament timeout" or "the leivQ2 button may be damaged".
  Thirteen of them were explained so far. Now each one comes with what it means and what to do, on the touchscreen and
  on the web page, and what the printer said stands behind it with its number.
- **A print that stops says why in the same way.** The message "The print stopped" showed the line of the motion
  software as it came, with "typ = WebRequestError" in front.
- **No false "the printer kept its own flow value".** After a change of filament Open S1 sets the flow value of the new
  filament and looks whether the printer took it. It looked ten seconds later. The printer was still busy loading the
  filament and took the value two minutes later, so the note was wrong. Open S1 now looks after the printer has
  answered.
- **The quick bed check passes when the bed is the same.** It ran in three prints and failed in all three, by 0.03 to
  0.04 mm, so the whole bed was measured anyway and the check only cost a minute. Measured on the printer since: two
  touches at one spot differ by 0.002 mm, and two whole maps, half an hour apart with the plate taken off in between,
  by 0.02 mm. The check compared every point with the one it began with, so that one point decided for all, and its
  limit of 0.03 mm was closer than two fresh maps of the same bed are. It now compares every point with the middle of
  all of them and allows 0.05 mm. A real change, like a crumb under the plate, is 0.1 mm and more, and ends the check
  after a few points.
- **The first layer follows the bed under the part.** A print set its first layer by one point of the bed map, the
  one where the printer sets its height. In today's check that point was 0.017 mm off while the bed around it agreed
  with the map, so the first layer was that much lower than it should be. The check now touches the plate at that
  spot too, and a print that keeps the saved map goes by the 12 to 28 touches around its part. A part in a corner
  gains the most, because the bed leans a little more or less from one hour to the next. The log shows every point
  of each check.
- The history shows how many layers a test print of Open S1 has. The flow test stood there with "6 of 0 layers".
- The note about heaters that were switched off says "1 minute" where it said "1 minutes".

## 1.1.14 (2026-12-28)

Found with the first prints on 1.1.13 and the first file with two filaments from the real slicer.

- **The printer preset for OrcaSlicer leaves the change of filament to the printer.** With the preset up to 1.1.13 a
  print with several filaments pulled the filament 94 mm back before every change, out of the extruder, and pushed 90
  mm in after it, 63 mm of that in about two seconds: four times what the nozzle can melt. OrcaSlicer does that for
  printers that have nobody else to do it. Here the printer takes the filament out, loads the next one and flushes, so
  the preset now switches all of it off, as the profile of Anycubic does. **If you imported the preset before, import
  it again.**
- **A file that takes the filament out by itself is not printed.** A print with several filaments that pulls the
  filament more than 25 mm back in one move is refused, with a message that says how to slice it. This protects a
  printer whose owner still has the old preset.
- **Each filament of a file from OrcaSlicer keeps its own temperature.** OrcaSlicer lists the temperature of every
  filament and then ends its settings with one more line for the first filament alone. That last line replaced the
  list, so the fix of 1.1.13 did nothing for a real file: a PETG next to a PLA was still looked up, measured and saved
  as a filament of 220 degrees. The tests of 1.1.13 used files without that line.
- **Switching pressure advance off is not a value of the file's own.** A file that sets its own pressure advance is
  printed with it, and none of its filaments is measured. A file that only switches it off, as OrcaSlicer does while it
  rams the filament, counted as one of those.
- **The first pictures of the camera are not used.** The camera rests until someone wants a picture. Its first picture
  after a long rest was far too bright, and for two seconds its pictures are soft. A timelapse and the check of the
  print take one picture at a time, so these were the only ones they got. Pictures are now held back for two seconds
  after the camera wakes; a single picture from the web page takes that much longer.
- **The install guide names the file of the current release.**

## 1.1.13 (2026-12-28)

- **An update is all or nothing.** The files of an update were put in place one after the other, so an update that
  failed half way could leave a new start script next to the old program. Now every file is checked and written to the
  side first, and only then are they swapped, the program last. A start or watchdog script that is empty, cut off or
  not a script is refused. The running program is kept as the way back before anything changes; when that is not
  possible, nothing is installed. All of it is written through to the flash memory, so a power cut during an update
  leaves either the old version or the new one.
- **A fresh update has to prove itself.** After an update the new program used to count as good as soon as it had run
  for a while, also when its web page never came up. Now it asks its own web page and looks at the screen, for about a
  minute. When they do not answer it ends itself, and when that happens twice in a row the watchdog goes back to the
  previous version. It does not end itself in the middle of a print or an upload. A web address that is still taken
  at the start is waited for instead of given up at once.
- **One update at a time.** Two updates sent at the same moment, a second click on the page or a script that tries
  again, were prepared in the same files. That could leave the previous version, the way back from a bad update, with
  a hole in it, and nobody would have noticed until it was needed. A second one is now turned away until the first is
  done, and *Go back to the previous version* checks that version before it puts it in place.
- **Each filament of a multi-colour print is looked up with its own temperature.** The saved flow and pressure values
  of a filament belong to a material, colour, nozzle and temperature. A print with several filaments looked all of them
  up with the temperature of the first, so a PLA and a PETG in one print could miss their saved values or measure anew.
  A file that prints with the second filament from the spool holder is now also taken as that filament.
- **Only print files are stored, and only when they fit.** An upload of any kind of file was accepted, and one larger
  than the free space filled the memory before it failed. Now only G-code is taken, at most 2 GB, and a file that does
  not fit is refused with a message that says how much room there is.
- **A timelapse no longer holds up the pages.** While a picture of the timelapse was written to the flash memory, the
  camera page and the list of videos waited for it. The small preview picture is written every 25 pictures instead of
  with every one, and a finished video shows its last picture.
- **A camera that stops sending pictures is noticed.** Reading from the camera could wait for ever. Now a camera that
  sends nothing for 5 seconds is opened again. A viewer who closes the page no longer leaves a waiting request behind,
  and the camera stays on for 4 seconds between two viewers instead of being started anew for each picture.
- **A Wi-Fi change survives a power cut.** While a new network is tried, the one from before is kept on the flash
  memory. A printer that is switched off in that moment takes it back at the next start, instead of staying on a
  network it could not join.
- **The pads of a test can be chosen as soon as the test is printed.** Any job counted as "the test is being printed":
  another print, or the spool being rolled up after the test. Both screens now wait for the test itself only.
- **The first layer test asks for another test only when one can reach further.** At the lowest height the printer
  allows, choosing the first pad asked for one more test every time.
- **No print on a bed measurement that went wrong.** A measurement that comes out more than 2.5 mm off, with a plate
  that is not seated for example, was turned down with "it was not used". The motion software kept it all the same,
  and a print that skipped the calibration followed a map that was millimetres wrong. Such a print is now refused
  with a message, until the bed is measured again. A leveling from the menu that fails or is stopped puts the map
  from before back instead of leaving the printer with none.
- **A stop in the very last moment is carried out.** A stop that came in the second after the motion software took the
  file was confirmed, and the print ran.
- **The offer to continue after a power cut stays.** Loading a spool, leveling the bed or a flow calibration before
  answering took the offer away until the printer was switched off and on. And a print that cannot go on after all,
  when the nozzle is hot, now says so instead of leaving the printer standing there.
- **Half a vibration measurement does not stay in use.** The first axis is put to use as soon as it is measured. A
  skip or a stop before the second left it so, unchecked.
- **More commands are held back during a print.** From the console or a slicer, while printing: `TO_THROW_POSITION`,
  whose way leads through the part, and `G91`, `G92`, `M82`, `M83`, which make a print count its moves differently.
  During the whole job: `BED_MESH_PROFILE`, `SET_STEPPER_ENABLE`, `M26` and `SDCARD_RESET_FILE`.
- **A print from the USB stick is copied with care.** While the file was copied the home page still said "Ready to
  print", so the same file could be started a second time. The two copies then wrote into each other, and the first
  print began from a file with a hole in it. Now there is one copy at a time, a file that is being printed is not
  replaced, and a file that does not fit is refused, as with files from the slicer.
- **A slow USB stick no longer holds up the printer's own files.** On the file page, *Printer* showed "Looking for
  files" until a slow or stuck stick was done. A list that is asked for again while it is read, after deleting a file
  for example, is read once more instead of showing the older one.
- **"Print is done" only when it is.** After a print, a file of the same name that was sliced again and is longer
  showed "Print is done, rolling up the spool" with 100 % from the place where the older file had ended.
- **Two test prints cannot be started at the same moment.** The one that lost replaced the file the other one was
  printing from and took away the note its pads are judged by.
- **"Print" from the slicer while the printer is busy says so.** OrcaSlicer reports "sent" whatever happens next. When
  the printer could not start the print, because a job was running for example, the file was stored and nothing on
  either screen said why nothing happened. Now a message does.
- **A web page that stands still is noticed.** A printer that was switched off or left the network never answered,
  and the page waited for minutes with "Connected" and the last temperatures. Every question now has a time limit.
  The picture of the screen goes on after an answer that was lost, and a message whose confirmation did not arrive
  comes up again instead of staying hidden and holding back every message after it.
- **Wi-Fi: one change at a time.** A double click on *Save & Connect* with a wrong password could leave the printer on
  a network it had never reached, with nothing to go back to.
- **Emergency stop on the web page tells the truth.** It said "sent" also when the printer did not get it.
- **Filament is counted once.** A print that passed through a state between printing and paused added everything it
  had used so far to the lifetime total a second time.
- **Small things.** The same file can be uploaded again after slicing it anew, which did nothing before. Text in the
  printer.cfg editor that is not saved yet stays when the tab is opened again. A request to the printer may be 4 MB at
  most, apart from print files and updates, so that a broken program on the network cannot use up the memory.
  The file that tells the motion software which spool a print uses is written in one step.
  *Clear previews* while a preview is being made no longer leaves one whose 3D view is missing. The part of a log
  that is kept when it is shortened is not overwritten after a quiet minute. The video file of a timelapse is made
  without holding up the screen at the first layer, and a picture the camera did not deliver in time is asked for
  again. Switching between dark and light does not wait for the flash memory.
  Rolling up a spool no longer wipes the message that says why a print did not start. The file list
  of the touchscreen cannot show the files of the USB stick under "Printer" any more after switching quickly. A file
  without a picture is not looked for again with every drawing. The printer's own address is asked for every 3 seconds
  instead of with every request. The picture of the screen on the web page is packed only when the screen changed, and
  a page that has it already is told so.

## 1.1.12 (2026-12-27)

- **The touchscreen does not freeze any more.** Four causes were found and removed. When the motion software stopped
  reading, every picture of the screen waited for it, for as long as it took. The logs of the motion software are kept
  in memory, and nothing shortened them or took the old copies away, so they grew for as long as the printer was on;
  Open S1 now keeps each one under 2 MB and only the newest copy. A touch panel that failed was read again at once and
  for ever, which took the whole processor. And every change that is saved waited for the flash memory, for seconds
  while a big file was being stored; saving now happens in the background.
- **A screen that is stuck gets going again by itself.** When one step of the screen takes more than 5 seconds, a
  report is saved. After 20 seconds, and only when nothing is printing, being prepared, uploaded or updated, Open S1
  starts anew, which takes about 3 seconds, and says so. `/opens1/screen` shows how long a picture takes and how often
  the screen was stuck; `/opens1/logs?name=faults` shows the reports, which survive switching off.
- **A faster screen.** Small files are read when they change instead of for every picture, letters and round shapes
  are drawn once and kept, only the rows that changed go to the display, the pictures of the part and of the files
  and the list of parts are made next to the screen instead of in it, and taps that piled up while the screen was
  busy no longer all fire at once. On the printer a page is drawn in 25 to 50 ms.
- **The printer's screen on the web page.** *System* shows what the touchscreen shows, and a click is a tap.
- **Forgotten heaters go off.** Heaters that are on for an hour with no print and no job are switched off, with a
  message. The time is set on the touchscreen under *Control, Preheat* and on the web page (30 minutes to 4 hours, or
  never). Never during a print or a pause.
- **Stop means stop.** A stop in the last moment before a print began was confirmed, and the print ran anyway. An
  emergency stop that did not reach the motion software was reported as done; now the motion software is ended, and
  if that fails too the screen says to switch the printer off.
- **A motion system that does not answer is said to be so.** After 20 seconds of silence both screens show it and
  offer the restart, instead of a "Ready" and temperatures from memory. *Restart* tapped twice no longer ends a
  motion system that had just come back.
- **Test prints leave the printer as it was.** The flow, first layer and ghosting tests set their own acceleration,
  and the printer kept it until it was switched off, so every print after a test ran with the limits of the test.
  They are put back when the test ends, however it ends.
- Moves typed without a space (`G1X10`) and probing are refused while a print runs, like the same commands with a
  space were. At the end of a print the heaters are switched off before the head moves away, so a move that the
  printer refuses on a very tall part cannot leave them on.
- After Open S1 has started anew, a print that had finished showed the time since it began instead of the time it
  took.
- A file that is being prepared or printed cannot be replaced or deleted, also not by the slicer sending a file of
  the same name. File names with a quote or a semicolon are changed when they come in.
- The saved bed map is in use again after a calibration that was skipped or cancelled. The flow percentage is back
  at 100 before a calibration print. A test print that does not start leaves no half test behind. The temperature
  for cleaning the nozzle is no longer taken from a comment in the file.
- Two saves at the same moment could leave half a settings file, and a settings file that could not be read was
  replaced by the defaults without a word. Now saves take turns, and a damaged file is kept as `.bad` and reported.
- A fault inside a job (leveling, calibration, starting a print) no longer ends Open S1 or leaves the printer "busy":
  the heaters go off, a message says what happened, and a report is saved.
- A move from the web page that the printer refuses no longer leaves it in relative mode. Half-finished files of an
  upload or a preparation that was cut off are cleared away at the start.
- Web page: names of Wi-Fi networks and of parts are shown as text and cannot become part of the page. The page asks
  one thing at a time, so a slow printer is not asked again before it has answered, and a printer that does not
  answer gives an error instead of a button that stays switched off.

## 1.1.11 (2026-12-27)

- **A print starts about five minutes sooner.** Every print measured all points of the bed, which took nearly six
  minutes. Now the nozzle is cleaned on the plate as before, and then the printer touches only the points around the
  part and under the purge line and compares them with the bed map it saved. If they agree to 0.03 mm, that map is
  used again. The whole bed is measured as before when one point has changed, when the bed is more than 7 °C warmer
  or colder than it was for the saved map, or when something else measured that map. On the real printer one touch
  takes 2.5 seconds and repeats to 0.005 mm. **Quick bed check** can be switched off on both screens, and *Level the
  bed now* always measures everything.
- **The nozzle finds the plate after homing on plastic.** When a thread of plastic hung under the nozzle while the
  printer homed, the plate lay deeper than the printer may go. The nozzle was then not pressed clean, the bed came out
  wrong and was measured a second time, seven minutes later. Now the nozzle goes on down until it finds the plate.
- **"Print is done" as soon as it is.** While the filament was pulled back and the spool rolled up, both screens
  showed "Printing" for two to three more minutes. They now say *Print is done, rolling up the spool*.
- The numbers of finished and cancelled prints on the health page were wrong: every finished print counted as
  cancelled. They are counted right now, and the old numbers are set right once from the list of prints.
- The switch *Clean the nozzle before leveling* on the web page was not saved. It is now. The web page also showed the
  switches for calibrating by hand next to the automatic ones; now only the group that applies is shown.

## 1.1.10 (2026-12-27)

- **The right slot by itself.** A file for ABS is printed from the slot with ABS, even if another slot holds ABS-GF in a
  color closer to the one in the file, or is loaded. Filaments with glass or carbon
  fiber, wood or metal in them are only used for a plain material when there is no other.
- **The brim holds the part.** The two presets with brim left a gap of 0.1 mm between brim and part, so an ABS cube came
  out of its brim. Now they are joined, and the first layer is printed at half the speed. ABS and ASA start on 105 °C,
  without fan for 15 layers, and with 20 % at most from layer 60.

## 1.1.9 (2026-12-27)

- **ABS and ASA stick to the plate.** The presets heat the bed for ABS to 100 °C instead of 90 °C, leave the fan off for
  the first five layers and run it at 25 % at most, instead of 80 %. Two new print presets, **Fine with brim** and
  **Standard with brim**, add an 8 mm brim. Test prints and the flow calibration with ABS use 100 °C as well.
- The message that a print is finished disappears when the next print starts.

## 1.1.8 (2026-12-27)

- **Ghosting test.** Prints a hollow tower with seven sections, each with more acceleration on the outer wall than the
  one below, from 1000 to 8000 mm/s². Choose the highest section without waves behind the corners. Both screens then say
  where to enter its value in OrcaSlicer, and remember it. The test is under **Calibration** on the touchscreen and under
  **Calibrate** on the web page. It takes about 15 minutes after leveling and 11 g.
- **OrcaSlicer presets:** the outer wall accelerates with 2000 instead of 3000 mm/s², the highest section without clear
  waves in the first ghosting test. The first solid layer above the infill is no longer printed with lines as thick as
  the nozzle: that put too much plastic below the top, which came out rough.

## 1.1.7 (2026-12-27)

- **A motion system that hangs during its restart is started anew.** The printer's own motion software sometimes stops
  working when it restarts, for example after a change of the nozzle or of some settings. It still says "ready" then, but
  carries out nothing, and only turning the printer off and on helped. Now it has to prove after every restart that it
  works. If it does not, Open S1 ends it, and a new one is running a few seconds later. Whatever was waiting for the
  restart goes on. This covers the buttons, the web page, other programs and typed commands.
- Commands that were sent to a hanging motion system no longer wait for ever.

## 1.1.6 (2026-12-27)

- **No more loose turns on the spools of the ACE Pro.** When the ACE pulls filament back it turns the spool too little:
  watched with a camera, about a fifth to a quarter of the length stays loose, at any speed. Those turns slip off the
  spool and get caught on the others. Open S1 now unloads in short pieces and pulls the spool tight after each one, so
  no more than a single small loop ever forms. That takes about two minutes, as before. It works for all slots: when you
  unload, when another slot is loaded, and at the end of a print, which waits for it. It can be turned off under
  **Filament options**. Colour changes during a print are still done by the printer itself.

## 1.1.5 (2026-12-27)

- **The nozzle is really pressed on the plate.** In 1.1.4 it stopped as soon as the force sensor felt the plate, which
  is far too light to clean anything. Now it goes 0.2 mm further. Tried on a real printer: a drop of plastic under the
  nozzle was gone, and three measurements after that were equal to 0.001 mm.
- It presses and strokes at the back in the middle of the plate, X105 to X145 at Y252: between the area for prints and
  the purge line.
- A test print that was cancelled no longer asks for the best pad.

## 1.1.4 (2026-12-27)

- **Every print takes out what the bed measurement is off.** The measurement has to be zero where the printer homes, and
  the rest is wrong by the same amount. After cleaning it was still 0.06 mm too low on the real printer.
- **Cleaning the nozzle in the way a Bambu Lab X1 does it.** The bed is heated and the printer homed first. Then the hot
  nozzle is wiped over the brush, moves fast to the back of the plate and is pressed down at once, so that nothing can
  hang from the tip. It cools down there, with a few slow strokes left and right every 10 seconds, and is lifted when
  the plastic is solid. Marks there are normal.
- **The nozzle stays clean until the print has set its height.** The printer used to heat it to 205 C again before that
  and only brushed it. The flow of a new filament is now measured before the cleaning, not after it.
- In 1.1.3 the nozzle moved up again after touching the plate, because the printer does not allow moves below zero.

## 1.1.3 (2026-12-27)

- **The nozzle is cleaned before every bed leveling:** wiped hot over the brush at the back, pressed lightly on the edge
  of the plate and cooled down there. The nozzle is also the probe, so plastic on it makes the measurement wrong. The
  force sensor finds the plate, and the nozzle goes only 0.05 mm further. Can be turned off under **Bed leveling**.
- **A wrong bed measurement is no longer used.** It has to be zero where the printer homes. If it is more than 0.08 mm
  off, the printer cleans the nozzle and measures again. If that does not help, the print does not start and the
  message says why. Before, one print was squeezed because the measurement was 0.19 mm too low.
- **First layer test:** prints seven pads at different heights. Choose the best one, and every later print uses its height.
- The time shown for leveling was wrong. The printer measures the whole grid, about 6 seconds for each point.

Tested with a simulated printer. Not yet run on a real one: cleaning the nozzle and the first layer test.

## 1.1.2 (2026-12-27)

- The flow calibration heats the nozzle completely before it loads a slot. The first run on a real printer stopped with
  "Extruder must heat up first", and the print went on without a measured value.
- A finished print is recorded as finished, with its message. The engine shows "standby" for a moment first, which was
  taken for a cancelled print.
- When a slot cannot be loaded, the message includes the reason the printer gives.
- The 3D view on the web page turns with the mouse when you drag left or right. It used to turn the other way.

## 1.1.1 (2026-12-27)

- **Flow calibration for the filament you choose:** one of the ACE slots or the external spool, on the touchscreen and
  the web page. The printer loads it, heats the nozzle to suit the material, measures, saves the value and switches
  the heaters off. It used to stop with "load a filament first".
- With the external spool the printer asks for the filament and notices by itself when it arrives.
- **A message at the end of everything that takes a while**, on both screens, until you press OK: bed leveling, flow,
  vibration, heater tuning, loading and unloading, preheating, drying, nozzle change, restart of the motion system,
  Wi-Fi, updates, the flow test and prints. It also says when something did not work, and why.
- While one of these runs, the home page shows what the printer is doing.
- **Loading and unloading heat the nozzle by themselves** and first take out whatever is in the toolhead. The load
  button on the web page did nothing outside a print but reported success.
- A new filament is now also measured before a print when it is not in the nozzle yet. 1.1 left that out.
- Slots are measured inside a small job, because only then does the ACE push the filament along.
- Values for the external spool are kept per material and found again whatever colour the slicer is set to.
- The flow calibration and the flow test use the same temperatures as the OrcaSlicer presets.

Tested with a simulated printer. Not yet run on a real one: the flow calibration and loading with automatic heating.

## 1.1 (2026-12-26)

- **Automatic calibration before each print**, only what is needed: leveling of the area under the print every time,
  flow for a new filament or nozzle, vibration the first time and then every 100 print hours or 60 days. It can be
  skipped while it runs, left out for one print, limited to single steps or turned off.
- **Memory for each filament.** Flow is measured until two results agree, then saved and used for every later print.
  Impossible or contradicting results are never used.
- **Flow test print:** seven small pads with different amounts of plastic. You choose the smoothest one.
- **OrcaSlicer presets for the 0.6 mm nozzle:** four qualities and seven filaments.
- The measured area now includes the purge line and the whole first layer, also for files with a very detailed one.
- The message about an uneven bed says which side is higher and can be confirmed. It used to suggest measuring again,
  which cannot make a bed level.
- **Done** on the touchscreen puts a finished print away for good, and its print time no longer keeps running.
- Manual flow calibration heats the nozzle for the loaded filament and saves its result.

The first print after the update changes `enable_dyna_PA` in `printer.cfg` to `false` and restarts the motion software
once. In the other mode the printer does not report what it measured. A copy is kept in `printer.cfg.bak`, and choosing
**My choice** with **Calibrate flow** brings the original setting back.

Not yet run on a printer.

## 1.0 (2026-12-26)

First public version.

- Touchscreen and web interface, boot splash, light and dark theme.
- Print from OrcaSlicer over the local network; files are checked and prepared for this printer before they start.
- Live 3D view of the print, previews prepared ahead.
- ACE Pro slots, dryer and purge settings.
- Bed mesh from 5x5 to 9x9 points, flow, vibration and temperature calibration.
- First layer height that is kept for every print.
- Continue after a power cut, print history, timelapses, failure detection.
- Updates over Wi-Fi with automatic return to the previous version, USB restore of the stock interface.

Not yet run on a printer in this exact build: continuing after a power cut, the boot splash, print history, storage
display, and the return to the previous Wi-Fi network when a new one does not connect.
