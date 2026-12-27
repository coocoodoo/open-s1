# Installing Open S1

## 1. Before you start

- Use an **Anycubic Kobra S1**. Other models are not supported.
- Connect the printer to your Wi-Fi with the stock firmware first. Open S1 uses the same settings.
- Download `OpenS1_v1.0_KS1.swu` **and** `Restore_Stock_KS1.swu` from the release page.
- Do not install while something is printing.

## 2. Prepare the USB stick

1. Format it as **FAT32** with an **MBR** partition table (not GPT). This erases the stick.
2. Create a folder on it named exactly `aGVscF9zb3Nf`.
3. Copy `OpenS1_v1.0_KS1.swu` into that folder and rename it to `update.swu`.

The result is `aGVscF9zb3Nf/update.swu`.

## 3. Install

1. Plug the stick into the printer while it is switched on.
2. You hear one beep when it begins and two longer ones when it is done. The printer then restarts.
3. The Open S1 logo appears, then the new interface. The home page shows the printer's address.

The installer keeps a copy of the stock start scripts in `/userdata/opens1/stock_backup`. It does not write to the
bootloader, kernel or system partitions, so the first picture after switching on is still the original one.

To change the Wi-Fi without the touchscreen or web page, put a file named `opens1_wifi.conf` on a FAT32 stick and
switch the printer on. Use [opens1_wifi.conf.example](../opens1_wifi.conf.example) as a template.

## 4. Connect OrcaSlicer

1. **File, Import, Import Configs:** choose the profile for your nozzle from the [profiles](../profiles) folder.
2. Click the connection symbol next to the printer name:
   - Host Type: `Octo/Klipper`
   - Hostname, IP or URL: `<printer address>:7125`
   - Device UI: `http://<printer address>`
   - API Key: leave it empty
3. Press **Test**, then print with **Print plate**.

Files sliced for a *Generic Klipper Printer* also work: Open S1 replaces their `PRINT_START` and `PRINT_END` macros,
which this printer does not have.

On the web page, under **Calibrate**, check that the fitted nozzle is the one in the printer. Files sliced for another
size are refused.

### Which ACE slot is used?

The slot is chosen by material, then by colour. If a slot has no material set, it cannot be checked: a print with one
colour then uses the spool that is already loaded, otherwise the first filled slot. You can choose another slot in the
print dialog.

## 5. Good to know

- **First layer:** if there are gaps between the lines, go lower. If it is rough or see-through, go higher. **Keep for
  all prints** saves the value.
- **3D previews** are prepared for the newest 40 files, and for any other when you open it, but never while a print is
  running.
- **After a power cut** both screens offer to continue. Check first that the part is still stuck to the plate.
- **Boot logo:** tap the screen to skip it.

## 6. Updates

On the web page, open **System** and upload `opens1_wifi_ota_v1.0.tar.gz` of the new version. If a new version crashes
three times in a row, the printer goes back to the previous one by itself.

## 7. Back to the stock interface

- On the web page: **System**, **Restore Stock Firmware**.
- With a USB stick: copy `Restore_Stock_KS1.swu` to `aGVscF9zb3Nf/update.swu` as in step 2 and plug it in. After three
  beeps the printer restarts with the stock interface.
