#!/bin/sh
# OpenS1 local-only startup script for Anycubic Kobra S1
# Replaces stock /userdata/app/gk/start.sh (original safely backed up to /userdata/opens1/stock_backup/)

[ -f /etc/profile ] && . /etc/profile
export PATH="/bin:/sbin:/usr/bin:/usr/sbin:/ac_lib/lib/third_bin:/ac_lib/lib/wireless_tools/bin:$PATH"
export USE_MUTABLE_CONFIG=1
export LD_LIBRARY_PATH="/userdata/app/gk:$LD_LIBRARY_PATH"

OPENS1_DIR="/userdata/opens1"
GK_DIR="/userdata/app/gk"

echo "[opens1] start_opens1.sh boot $(date)" >/tmp/opens1_boot.log

# 1. Stop any stock cloud / telemetry / Agora video / closed UI processes
for proc in gkapi gkcam K3SysUi logmain adbd; do
    killall "$proc" 2>/dev/null
done

# 2. Apply the vendor cloud DNS sinkhole to /etc/hosts (bind-mount safe on ro SquashFS)
if [ -f "${OPENS1_DIR}/hosts.sinkhole" ]; then
    cp "${OPENS1_DIR}/hosts.sinkhole" /tmp/opens1_hosts
    mount --bind /tmp/opens1_hosts /etc/hosts 2>/dev/null || cp /tmp/opens1_hosts /etc/hosts 2>/dev/null
fi

# 3. Initialize USB controller (camera & ACE Pro)
cd "${GK_DIR}"
if [ -x ./checkUsbStatus.sh ]; then
    ./checkUsbStatus.sh >/tmp/usb_init.log 2>&1 &
fi

# 4. Load Kobra S1 Wi-Fi driver (cfg80211 + RTL8723DS, matching stock K3SysUi!) & connect locally
start_local_network() {
    mkdir -p /userdata/wifi_cfg /var/run/wpa_supplicant

    # Load Wi-Fi kernel modules (stock K3SysUi loaded these explicitly!)
    if [ ! -d /sys/class/net/wlan0 ]; then
        echo "[opens1] loading cfg80211.ko and RTL8723DS.ko..." >>/tmp/opens1_boot.log
        [ -f /oem/usr/ko/cfg80211.ko ] && insmod /oem/usr/ko/cfg80211.ko >>/tmp/opens1_boot.log 2>&1
        sleep 1
        [ -f /oem/usr/ko/RTL8723DS.ko ] && insmod /oem/usr/ko/RTL8723DS.ko >>/tmp/opens1_boot.log 2>&1
    fi

    # Optional USB Wi-Fi override -> else reuse existing /userdata or /data config
    WPA_CFG="/userdata/wifi_cfg/wpa_supplicant.conf"
    if [ -f /mnt/udisk/opens1_wifi.conf ]; then
        cp -f /mnt/udisk/opens1_wifi.conf "${WPA_CFG}"
        chmod 600 "${WPA_CFG}"
        sync
    elif [ ! -s "${WPA_CFG}" ] && [ -s /data/wifi_cfg/wpa_supplicant.conf ]; then
        cp -f /data/wifi_cfg/wpa_supplicant.conf "${WPA_CFG}"
    fi

    # Wait up to 20s for wlan0 to appear
    i=0
    while [ $i -lt 20 ]; do
        if [ -d /sys/class/net/wlan0 ]; then
            break
        fi
        sleep 1
        i=$((i + 1))
    done

    if [ -d /sys/class/net/wlan0 ]; then
        echo "[opens1] wlan0 ready, starting wpa_supplicant + udhcpc" >>/tmp/opens1_boot.log
        ifconfig wlan0 up 2>/dev/null
        killall wpa_supplicant 2>/dev/null
        killall udhcpc 2>/dev/null
        sleep 1
        if [ -f "${WPA_CFG}" ]; then
            wpa_supplicant -Dnl80211 -i wlan0 -c "${WPA_CFG}" >/tmp/wpa.log 2>&1 &
            sleep 3
            udhcpc -b -i wlan0 >/tmp/udhcpc.log 2>&1 &
        else
            echo "[opens1] WARNING: no wpa_supplicant.conf found!" >>/tmp/opens1_boot.log
        fi
    else
        echo "[opens1] WARNING: wlan0 still missing after insmod" >>/tmp/opens1_boot.log
    fi

    # Also support USB Ethernet adapters if plugged in
    if [ -d /sys/class/net/eth0 ]; then
        ifconfig eth0 up 2>/dev/null
        udhcpc -b -i eth0 >/tmp/udhcpc_eth0.log 2>&1 &
    fi
}

start_local_network &

# 5. Start OpenS1 Open-Source Daemon FIRST so Touch UI & HTTP/OTA come up immediately
"${OPENS1_DIR}/opens1-daemon" \
    -klipper /tmp/unix_uds1 \
    -gcodes /useremain/app/gk/gcodes \
    -config "${GK_DIR}/printer.cfg" \
    -ota-dir "${OPENS1_DIR}" \
    -http :80 \
    -moonraker :7125 \
    >/tmp/opens1.log 2>&1 &

# 6. Start gklib (local-only MCU/motion engine on /tmp/unix_uds1, ZERO cloud endpoints)
start_gklib() {
    ./gklib -a /tmp/unix_uds1 printer.cfg >/tmp/gklib.log 2>&1 &
    local pid=$!
    sleep 4
    if ! kill -0 "$pid" 2>/dev/null; then
        echo "[opens1] gklib retry..." >> /tmp/opens1_boot.log
        ./gklib -a /tmp/unix_uds1 printer.cfg >/tmp/gklib.log 2>&1 &
        sleep 4
    fi
}

start_gklib

# 7. Start lightweight watchdog (keeps gklib, opens1-daemon, and Wi-Fi alive)
"${OPENS1_DIR}/watchdog.sh" >/dev/null 2>&1 &

# Short boot-ready beep
echo 1 > /sys/class/pwm/pwmchip0/pwm0/enable 2>/dev/null
sleep 0.1
echo 0 > /sys/class/pwm/pwmchip0/pwm0/enable 2>/dev/null
