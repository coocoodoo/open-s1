# Installing Open S1

## 1. Before you start

- Use an **Anycubic Kobra S1**. Other models are not supported.
- Connect the printer to your Wi-Fi with the stock firmware first. Open S1 uses the same settings.
- Download the newest `OpenS1_v..._KS1.swu` **and** `Restore_Stock_KS1.swu` from the release page.
- Do not install while something is printing.

## 2. Prepare the USB stick

1. Format it as **FAT32** with an **MBR** partition table (not GPT). This erases the stick.
2. Create a folder on it named exactly `aGVscF9zb3Nf`.
3. Copy `OpenS1_v..._KS1.swu` into that folder and rename it to `update.swu`.

The result is `aGVscF9zb3Nf/update.swu`.

## 3. Install

1. Plug the stick into the printer while it is switched on.
2. You hear one beep when it begins and two longer ones when it is done. The printer then restarts.
3. The Open S1 logo appears, then the new interface. The home page shows the printer's address.

The installer keeps a copy of the stock start scripts in `/userdata/opens1/stock_backup`. It does not write to the
bootloader, kernel or system partitions, so the first picture after switching on is still the original one.

To change the Wi-Fi, open **Settings, Network, Choose a network** on the touchscreen. The printer sees 2.4 GHz
networks with a WPA2 password or none. To change it without the touchscreen or web page, put a file named `opens1_wifi.conf` on a FAT32 stick and
switch the printer on. Use [opens1_wifi.conf.example](../opens1_wifi.conf.example) as a template.

## 4. Connect OrcaSlicer

1. **File, Import, Import Configs:** choose the profile for your nozzle from the [profiles](../profiles) folder.
2. Click the connection symbol next to the printer name:
   - Host Type: `Octo/Klipper`
   - Hostname, IP or URL: `<printer address>:7125`
   - Device UI: `http://<printer address>`
   - API Key: leave it empty, or enter the key from the web page when you have set a password (part 8)
3. Press **Test**, then print with **Print plate**.
4. For the 0.6 mm nozzle, import all files from [profiles/0.6_nozzle](../profiles/0.6_nozzle) the same way. You can
   select them all at once. Then choose for example *0.30mm Standard @OpenS1 0.6* and *PLA @OpenS1 0.6*. For ABS and ASA choose one of the two *with brim*, and keep lid and door closed.

For the 0.4 mm nozzle, OrcaSlicer already has presets under the printer *Anycubic Kobra S1*.

**Several filaments in one print:** since version 1.1.14 the printer preset leaves the change of filament to the
printer, which takes the filament out, loads the next one and flushes by itself. If you imported the preset before,
import it again. A file that takes the filament out by itself, as the older preset did, is refused with a message that
says so.

If you use another filament preset, turn **Pressure advance** off in it. A value in the file takes precedence over the
one the printer has measured.

Files sliced for a *Generic Klipper Printer* also work: Open S1 replaces their `PRINT_START` and `PRINT_END` macros,
which this printer does not have.

On the web page, under **Calibrate**, check that the fitted nozzle is the one in the printer. Files sliced for another
size are refused.

### What is in each ACE slot, and OrcaSlicer's sync button

The ACE only knows spools that have a tag it can read. For every other spool, say what it is:

- **On the printer:** the spool symbol on the left, then the pencil under the slot. Choose the material and the
  colour, and press **Save**. *Darker* and *Lighter* change the colour a little at a time.
- **On the web page:** **Device**, ACE Pro, **Change** under the slot.

OrcaSlicer takes both over from the printer with the sync button next to **Filament** (tested with OrcaSlicer 2.5.5).
The button is only there when the printer preset has **Printer Agent** set to *Moonraker*. The profiles of version
1.4.1 and later have it. With an older one, either import it again and enter the address again, or set it yourself:
printer settings, **Basic information**, with the settings of the *Advanced* mode shown.

With a 0.6 mm nozzle OrcaSlicer takes the filament presets of [profiles/0.6_nozzle](../profiles/0.6_nozzle), for
example *PLA Silk @OpenS1 0.6*. Import those of version 1.4.1 or later: the ones before have no id that OrcaSlicer
could find them by, and it takes its own *Generic* ones then and says so. Materials that have no preset there, and all
of them with another nozzle, get the *Generic* one.

### Which ACE slot is used?

The slot is chosen by material, then by colour. Silk and matte count as well when the name of the filament preset says
so. A colour that is exactly the one of a slot, as after the sync button, goes before the spool that is already loaded.
If a slot has no material set, it cannot be checked: a print with one
colour then uses the spool that is already loaded, otherwise the first filled slot. You can choose another slot in the
print dialog.

## 5. Calibration

Before each print the printer does what is needed and nothing else:

| Step | When | About |
| --- | --- | --- |
| Bed leveling | every print, with a clean nozzle | 3 to 4 min for the points under the part, 2 of them for cleaning. About 7 min for the whole bed, 7 x 7 points |
| Flow | once for each filament, colour, nozzle and temperature | 4 min |
| Vibration | the first time, then every 100 print hours or 60 days | 2 min |

- **Skip calibration** appears on both screens while it runs. The step in progress is finished, the rest is left out.
- In the print dialog, choose **Skip** for one print, or **My choice** to decide yourself what runs before every print.
- Single steps can be turned off under **Print options**.
- **Print options** on the touchscreen has a last page to change between Anycubic's motion engine and the open one.
  With an open engine from before 2026-12-30, flow and vibration are left out by themselves.

Before leveling the printer cleans the nozzle: it wipes it hot over the brush, moves quickly to the back of the plate,
presses it down lightly and lets it cool there with a few slow strokes. That place is in the middle, between the area for prints and the purge line. Marks
on it are normal. A bed measurement that cannot be right is repeated once and never used.

The bed is measured only where the print needs it: under the part, under the purge line and where the printer sets its
height. The next print of a part in the same place only checks a few of those points. The whole bed is measured for a
part that fills most of the plate, for a print from the spool holder, when filament is still in the toolhead, and with
**Level the bed** under **Calibrate**. To measure the whole bed before every print, turn off **Measure the bed only
under the part** under **Print options**.

**First layer test** (under **Calibrate**) finds the best height for your plate and nozzle. It prints seven pads, one
layer each. The marks in front of a pad are its number. Rough or see-through means too close to the plate, gaps between
the lines mean too far away. Choose the best pad, and every later print starts at that height.

**Ghosting test** (under **Calibrate**) shows how hard the printer may accelerate before waves appear behind the
corners. It prints a hollow tower with seven sections, separated by a fine groove; count them from the bottom. The front
wall is printed from left to right, so look right of its left corner, with light from the side. Choose the highest section
without waves and enter its value in OrcaSlicer: **Process, Speed, Acceleration, Outer wall**.

**Flow calibration** (under **Calibrate**) measures one filament whenever you like. Choose a slot or the external spool;
the printer loads it, heats up and measures by itself in about 8 minutes. The build plate must be empty. For the external
spool it asks you to push the filament in.

**Flow test print** (under **Calibrate**) finds the exact amount of plastic for a filament. It prints seven pads. The
marks in front of a pad are its number. Gaps between the lines mean too little plastic, ridges mean too much. Choose the
smoothest pad, then repeat with fine steps if you want it exact. The filament list shows all saved values. There you can
change them or have a filament measured again.

## 6. Good to know

- **First layer:** if there are gaps between the lines, go lower. If it is rough or see-through, go higher. **Keep for
  all prints** saves the value.
- **Unloading** pulls the filament back in two to four long, fast pulls. After each it goes forward a little, because the
  ACE Pro turns the spool too little, and the loose part would catch on the other spools. How far it has to go forward
  depends on how full the spool is: enter how much is left on each spool, and it does no more than it has to. A print
  unloads at its very end. It can be turned off under **Filament options** or **ACE Pro**.
- **3D previews** are prepared for the newest 40 files, and for any other when you open it, but never while a print is
  running.
- **After a power cut** both screens offer to continue. Check first that the part is still stuck to the plate. If the
  open engine was printing, the printer changes to it first, which takes about a minute.
- **Pause before a layer:** in the print dialog under "Pause before layer", or while it prints, on both screens. The head
  parks at the back and the bed stays warm. Resume when you are done. The open engine
  stops exactly between two layers. Anycubic's engine has to be stopped from outside, a few lines into the layer.
- **Filament left on a spool:** on the web page under **Change** next to a slot, on the touchscreen behind the pencil. The
  spool on the holder has its own field. Prints are subtracted with the weight the slicer has worked out. Enter a new
  amount when you put in another spool.
- **Refill and stuck spools:** two switches in the filament options. Refill needs a second slot with the same material and
  colour.
- **Backup:** on the web page, **System**, **Backup**. "Put one back" shows what is in the file before it changes anything.
- **Boot logo:** tap the screen to skip it.

### Waiting list, and prints for later

Open a file and press **Later**, on either screen.

- **On the waiting list:** when a print is done, the message and both screens show what comes next. Take the finished
  part off and press **Next** or **Print it**. Nothing on the list ever starts by itself, because the printer cannot know
  whether the plate is empty.
- **At a time you choose:** you say that the plate is empty now, and the printer starts by itself. If anything else is
  printed before, the planned print is dropped and a message says so. After a power cut it still starts if the printer
  is on again at that time. If the printer was off, it does not start later.
- **Dry the filament before:** the dryer of the ACE Pro runs for 4 to 12 hours before the print. If the time you chose is
  too early for that, the print starts right after the drying. All spools in an ACE are dried together, so the one that
  takes the least heat decides: 45 °C as soon as PLA is in it.

### Light, air filter and screen

- **Settings, Light and air** on the touchscreen or **System** on the web page. All of it is off at first.
- The filter blows warm air out. During a print with ABS that can make large parts come loose, so "After the print" is the
  careful choice.
- **Settings, Screen:** brightness, how long until the screen gets dark or goes off, and the PIN. Forgotten the PIN? Take
  it away on the web page, or put an empty file named `open-s1-unlock.txt` on a USB drive, plug it in, type any PIN and
  press OK.

### A clogged nozzle

**Settings, Unclog** on the touchscreen, or **Calibrate, Clogged nozzle** on the web page. Stay with the printer: it asks at
every step and switches the heater off when nobody answers for 20 minutes. No print can start in the meantime. Useful to
have: the thin cleaning needle, 30 cm of PLA, pliers or a glove.

### More than one ACE Pro

The slots of the second ACE are 5 to 8, of the third 9 to 12. With the open engine the ACE with the shorter way to the
printer is the first one, and it keeps its number as long as it stays in the same socket. Anycubic's engine counts them in
its own way. Check after the first start that slot 5 on the screen is slot 1 of the second ACE. This has been tried with
pretend ACEs only.

### What the camera looks after

Both checks are off until you switch them on: on the web page under **Failure detection and timelapse**, on the
touchscreen under **Settings, Print options**, page 2. The light in the printer has to be on.

- **Check the first layer:** the print stops before layer 2, the camera compares the plate with the print file, and the
  print goes on by itself after about a minute. It stays paused only when a good part of the layer is missing.
- **Watch for failed prints:** every 12 seconds the camera looks for plastic on the plate where the print has none. A
  higher sensitivity needs less of it. It cannot see what the head or a tall part hides.
- Coloured filament only. White, grey and black look like the plate and its reflections. Orange is left out of the watch
  because the print head is orange. There the older way is used, which only notices when the picture changes a lot.

**A trained server** works with every colour. You need a computer on your network that runs while you print, with
[Docker](https://docs.docker.com/get-docker/). It is the part "ml_api" of the project Obico, and it runs alone, without the
rest of it and without an account:

```
git clone -b release https://github.com/TheSpaghettiDetective/obico-server.git
cd obico-server/ml_api
docker build -t obico-ml .
docker run -d --restart unless-stopped --name obico-ml -p 3333:3333 obico-ml gunicorn --bind 0.0.0.0:3333 --workers 1 --timeout 120 wsgi
```

Open `http://<computer>:3333/hc/` in a browser: it says "ok". Then enter `http://<computer address>:3333` on the web page
under **Help from a trained server** and switch on **Watch for failed prints**. The server loads each picture from the
printer, so it has to reach the printer's address. If something does not work, the web page shows what the server
answered last. Open S1's side of this has been tested with a stand-in for that server, not with the real one yet.

## 7. Messages to your phone

Open S1 can send its messages to your phone: a print is done, stopped, or paused by itself, the camera sees a failed
print, a calibration is over. It uses [ntfy](https://ntfy.sh), a small program that you run on a computer in your network
that is always on. The printer sends to local addresses only and refuses the public server ntfy.sh.

1. Start the server, for example with Docker:
   `docker run -d --name ntfy --restart unless-stopped -p 2586:80 -e NTFY_BASE_URL=http://<server address>:2586 -e NTFY_ATTACHMENT_CACHE_DIR=/var/cache/ntfy binwiederhier/ntfy serve`
2. In the ntfy app, subscribe to a topic such as `printer` and choose your own server, `http://<server address>:2586`.
3. On the web page of the printer, open **System**, **Messages to your phone**, enter the same server and topic, tick
   **Send messages** and press **Save and send a test**.

- **The first layer begins** comes when the part itself is started, after heating, cleaning and leveling, so that you can
  go and watch it. It has a switch of its own and also comes with **Only problems**. For a file whose 3D preview is not
  ready yet it may come a little early, at the purge line.
- **Pictures:** messages about a print bring a picture from the camera. The server keeps it for three hours, and whoever
  can read the topic can see it. ntfy takes pictures only with `NTFY_ATTACHMENT_CACHE_DIR` and `NTFY_BASE_URL` set, as
  above. Without them the text arrives alone. Pictures can be switched off.
- **Tailscale or another VPN:** the printer is not part of it, so it needs the address of the server in your own network,
  such as `http://192.168.1.20:2586`. The phone may use the address of the VPN, such as
  `https://server.example.ts.net`, with the same topic. Set `NTFY_BASE_URL` to that one, or pictures do not open away
  from home.
- The **?** on the web page has the short version of all this.
- Enter the address as a number. Names that end in `.local` are not found by the printer.
- Without further settings, everybody in your network can read and write the topics of an ntfy server. If you give it
  users, enter an access token that may write to the topic.
- **Android:** the app gets the messages straight from your server. Away from home it needs a VPN to your network.
- **iPhone:** Apple delivers messages only through its own servers. For messages at once, your ntfy server needs
  `NTFY_UPSTREAM_BASE_URL=https://ntfy.sh`. It then tells ntfy.sh *that* there is a message, not what it says; the phone
  fetches the text from your server. Without it a message can take hours.

### Through Home Assistant

If you run Home Assistant, it can take the messages instead of ntfy. Nothing has to be installed there. The **?** on the
web page of the printer shows these steps with your addresses and a new webhook ID already filled in.

1. **A camera for the pictures.** Open **Settings**, **Devices & services**, **Add integration**, **Generic Camera**.
   Enter `http://<printer address>/opens1/notify/picture.jpg` as the still image URL and leave the stream empty. The
   camera is named after the address, for example `camera.192_168_1_50`.
2. **An automation.** Open **Settings**, **Automations & scenes**, create a new one, choose **Edit in YAML** in its menu
   and put this in, with your own webhook ID, phone and camera. Type `notify.` under **Developer tools**, **Actions**, to
   see the name of your phone.

```yaml
alias: Messages from the printer
mode: queued
triggers:
  - trigger: webhook
    webhook_id: choose-a-long-random-id
    allowed_methods: [POST]
    local_only: true
actions:
  - action: notify.mobile_app_your_phone
    data:
      title: "{{ trigger.json.title }}"
      message: "{{ trigger.json.message }}"
      data: >-
        {% set link = {'url': trigger.json.url | default(''),
                       'clickAction': trigger.json.url | default('')} %}
        {% set picture = {'attachment': {
                            'url': '/api/camera_proxy/camera.192_168_1_50',
                            'content-type': 'jpeg'}} %}
        {{ dict(link, **picture) if trigger.json.image is defined else link }}
```

3. **The printer.** Choose **Home Assistant** under **Messages to your phone**, enter its address as you open it at home,
   such as `http://192.168.1.20:8123`, and the webhook ID. The whole address of the webhook works too. Tick
   **Send messages** and press **Save and send a test**.
4. **Only with https:** if nobody the printer knows vouches for the certificate, as with one of your own or an origin
   certificate of Cloudflare, press **Accept and try again**. The printer remembers the certificate the server shows at
   that moment and refuses any other. After you renew it, take the tick away at **Accept this server's own certificate**,
   save, and accept the new one. The same goes for an ntfy server with https.

- **The test does not arrive:** Home Assistant does not say when the webhook ID is wrong. Look at **Traces** of the
  automation: nothing there means that the ID differs, an error means that the name of the phone is wrong.
- **iPhone:** press and hold the message to see the picture. App version 2026.12.0 does not show the small one.
- **Android:** `attachment` is tried on an iPhone only. If no picture comes, put
  `'image': '/api/camera_proxy/<your camera>'` in its place.
- The camera has the newest picture only, so an older message may show a newer one.
- The printer and Home Assistant have to keep their addresses. Reserve them in your router.
- A tap on the message opens the web page of the printer, which works at home or through a VPN.
- For automations of your own: `trigger.json.problem` is true for anything that needs attention, `trigger.json.print` for
  a message about a print, and `trigger.json.image` is there when it has a picture.
- The printer talks only to Home Assistant. The Home Assistant app usually gets its messages through the servers of
  Google or Apple, with their text.

## 8. A password for the web page

Without one, everybody on your network can use the printer.

- **Set it** on the web page under **System**, **Password for this page**, or on the touchscreen under **Settings, Network**.
  A browser stays logged in for 90 days.
- **OrcaSlicer** needs the key that is then shown on the web page: enter it as **API Key** in the connection of the
  printer. Other programs send it as `X-Api-Key`. A program that shows the camera adds it to the address:
  `http://<printer address>/webcam/?action=stream&key=<key>`.
- **`deploy_wifi.py`** takes it as `--key <key>`.
- **Forgotten?** Take it away on the touchscreen: **Settings, Network**. After five wrong tries a device has to wait a minute.
- The touchscreen itself never asks for it.

## 9. On your phone, and from outside

**At home:** open **Settings, On your phone** on the touchscreen and point the phone's camera at the code. Then add the page
to the home screen: on an iPhone **Share**, **Add to Home Screen**, on Android the menu of the browser, **Add to Home
screen**. It then opens like an app.

**From outside your home**, without a VPN and without opening a port in the router: set a password first (part 8), then
switch on **The way from outside** on that page, or on the web page under **System**, **On your phone**. The printer calls
[localhost.run](https://localhost.run), a free service, and holds the line. After some seconds the address and its code
appear.

- The free address changes from time to time. The newest one is always on the touchscreen and on the web page at home.
- The service in the middle can read what passes, the camera and your password included. If you do not want that, use a
  VPN or a server of your own.
- From outside, these stay closed: the password, updates, the motion engine, the backup, printer.cfg, the Wi-Fi, the PIN of
  the screen, and restarting the printer. OrcaSlicer only works at home.
- This has been tested with a stand-in for that service, not with the real one yet.

**A server of your own** is any computer with SSH that can be reached from the internet. On the web page open **Through a
server of your own**, enter server, user and the address the page will have, and save. Put the printer's key, which is
shown then, into `~/.ssh/authorized_keys` of that user, best with
`restrict,port-forwarding,permitlisten="localhost:8710"` in front of it. The page then arrives at port 8710 of that
server. Let your web server pass it on, for example with nginx:

```
server {
  listen 443 ssl;
  server_name printer.example.com;
  # ssl_certificate ...
  location / {
    proxy_pass http://127.0.0.1:8710;
    proxy_set_header Host $host;
    proxy_buffering off;
  }
}
```

## 10. Updates

**From GitHub.** On the touchscreen open **Settings, Firmware, Updates**, on the web page **System**. "Check now" looks for
a new version and shows what it brings; "Install" installs it. To have this done for you, choose "Tell me" (a look
every day and a message) or "Install" (also installs it when nobody has used the printer for 30 minutes). Your settings
stay. If the new version does not run well, the one from before comes back by itself, and "Go back" does it by hand.
Besides the way from outside (part 9), this is the only thing the printer needs the internet for.

**From a file.** On the web page, open **System** and upload `opens1_wifi_ota_v....tar.gz` of the new version. If a new version crashes
three times in a row, the printer goes back to the previous one by itself.

## 11. Back to the stock interface

- On the web page: **System**, **Restore Stock Firmware**.
- With a USB stick: copy `Restore_Stock_KS1.swu` to `aGVscF9zb3Nf/update.swu` as in step 2 and plug it in. After three
  beeps the printer restarts with the stock interface.

## 12. Troubleshooting

### "Waiting for the motion system" after an emergency stop

**What you see:** after an emergency stop (the stop button, `M112`, or `POST /printer/emergency_stop`), the screen and the
web page keep saying "Waiting for the motion system", also after a restart from the screen. The motion software's log
(`/opens1/logs?name=gklib`) ends with `mcu 'nozzle_mcu': Timeout on connect`.

**Why:** an emergency stop halts the printer's two chips (the main board's and the print head's) at once: heaters and
motors off, and the chip refuses everything else until it is started anew. A restart from the screen restarts the
printer's small computer, but the chips keep their power and stay halted, so the motion software cannot connect.

**What to do:**

1. Switch the printer off at the power switch on its back.
2. Wait 15 seconds, so that the chips lose their power.
3. Switch it on again. The motion software connects within about a minute.

Nothing is written to the chips by an emergency stop: it is a state, and power off clears it.

This was met on 2026-12-29 while the [open engine](../README.md#the-open-engine) was running. After a power cycle the
stock engine is the one that starts, as always.

