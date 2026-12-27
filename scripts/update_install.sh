#!/bin/sh
# OpenS1 @VERSION@ non-destructive USB installer (executed by Kobra S1 channel.sh)
# NEVER touches uboot, kernel, system, or oem flash partitions!

UPDATE_DIR="/useremain/update_swu"
OPENS1_DIR="/userdata/opens1"
BACKUP_DIR="${OPENS1_DIR}/stock_backup"
GK_DIR="/userdata/app/gk"
SWU_USB="/mnt/udisk/aGVscF9zb3Nf/update.swu"

# 0. Dump live diagnostics to USB stick so we can inspect previous boot logs if needed
if [ -d /mnt/udisk ]; then
    DIAG="/mnt/udisk/opens1_diag.txt"
    {
        echo "=== OPENS1 DIAGNOSTICS $(date) ==="
        echo "--- UNAME ---"; uname -a
        echo "--- PS ---"; ps
        echo "--- IFCONFIG ---"; ifconfig -a 2>&1
        echo "--- LS /dev/fb* & /dev/input* ---"; ls -la /dev/fb* /dev/dri* /dev/input* 2>&1
        echo "--- LSMOD ---"; lsmod 2>&1
        echo "--- LS WIFI CFG ---"; ls -la /userdata/wifi_cfg /data/wifi_cfg 2>&1
        echo "--- /tmp/opens1_boot.log ---"; tail -n 80 /tmp/opens1_boot.log 2>&1
        echo "--- /tmp/opens1.log ---"; tail -n 80 /tmp/opens1.log 2>&1
        echo "--- /tmp/wpa.log ---"; tail -n 80 /tmp/wpa.log 2>&1
        echo "--- /tmp/udhcpc.log ---"; tail -n 80 /tmp/udhcpc.log 2>&1
        echo "--- /tmp/gklib.log ---"; tail -n 40 /tmp/gklib.log 2>&1
        echo "--- /userdata/opens1 ---"; ls -la /userdata/opens1 2>&1
    } > "${DIAG}" 2>&1
    sync
fi

echo "=== Installing OpenS1 @VERSION@ ==="
mkdir -p "${OPENS1_DIR}" "${BACKUP_DIR}" /useremain/app/gk/gcodes

# 1. Preserve original stock scripts once (never overwrite an existing stock backup)
for f in start.sh appCheck.sh restart_k3c.sh printer.cfg; do
    if [ -f "${GK_DIR}/${f}" ] && [ ! -f "${BACKUP_DIR}/${f}" ]; then
        cp -f "${GK_DIR}/${f}" "${BACKUP_DIR}/${f}"
    fi
done

# 2. Deploy OpenS1 statically-linked ARMv7 binary and scripts
cp -f "${UPDATE_DIR}/opens1/opens1-daemon" "${OPENS1_DIR}/opens1-daemon.tmp"
chmod +x "${OPENS1_DIR}/opens1-daemon.tmp"
mv -f "${OPENS1_DIR}/opens1-daemon.tmp" "${OPENS1_DIR}/opens1-daemon"

cp -f "${UPDATE_DIR}/opens1/watchdog.sh" "${OPENS1_DIR}/watchdog.sh"
cp -f "${UPDATE_DIR}/opens1/restore_stock.sh" "${OPENS1_DIR}/restore_stock.sh"
cp -f "${UPDATE_DIR}/opens1/hosts.sinkhole" "${OPENS1_DIR}/hosts.sinkhole"
chmod +x "${OPENS1_DIR}/watchdog.sh" "${OPENS1_DIR}/restore_stock.sh"

# 3. Install OpenS1 startup & watchdog scripts (replacing stock cloud launch)
cp -f "${UPDATE_DIR}/opens1/start_opens1.sh" "${GK_DIR}/start.sh.tmp"
chmod +x "${GK_DIR}/start.sh.tmp"
mv -f "${GK_DIR}/start.sh.tmp" "${GK_DIR}/start.sh"

cp -f "${UPDATE_DIR}/opens1/watchdog.sh" "${GK_DIR}/appCheck.sh.tmp"
chmod +x "${GK_DIR}/appCheck.sh.tmp"
mv -f "${GK_DIR}/appCheck.sh.tmp" "${GK_DIR}/appCheck.sh"

echo "@VERSION@" > "${OPENS1_DIR}/version"
rm -f "${OPENS1_DIR}/.ota_pending" "${OPENS1_DIR}/.crash_count"
sync

# 4. Clean up temporary update files (leave USB stick clean so it doesn't loop)
rm -rf "${UPDATE_DIR}" /useremain/update.swu
if [ -f "${SWU_USB}" ]; then
    rm -f "${SWU_USB}"
fi
sync

# 5. Audible success melody (2 long beeps, matching stock update.sh convention)
echo 1 > /sys/class/pwm/pwmchip0/pwm0/enable 2>/dev/null
sleep 0.6
echo 0 > /sys/class/pwm/pwmchip0/pwm0/enable 2>/dev/null
sleep 0.3
echo 1 > /sys/class/pwm/pwmchip0/pwm0/enable 2>/dev/null
sleep 0.6
echo 0 > /sys/class/pwm/pwmchip0/pwm0/enable 2>/dev/null

echo "OpenS1 @VERSION@ installation complete. Rebooting..."
reboot
