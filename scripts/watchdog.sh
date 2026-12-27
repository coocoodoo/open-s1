#!/bin/sh
# OpenS1 Watchdog — keeps gklib, opens1-daemon, and RTL8723DS Wi-Fi alive,
# enforces ZERO cloud daemons, and auto-rolls back bad Wi-Fi OTA updates!
[ -f /etc/profile ] && . /etc/profile
export PATH="/bin:/sbin:/usr/bin:/usr/sbin:/ac_lib/lib/third_bin:/ac_lib/lib/wireless_tools/bin:$PATH"
export USE_MUTABLE_CONFIG=1
export LD_LIBRARY_PATH="/userdata/app/gk:$LD_LIBRARY_PATH"

OPENS1_DIR="/userdata/opens1"
PENDING_FLAG="${OPENS1_DIR}/.ota_pending"
CRASH_FILE="${OPENS1_DIR}/.crash_count"
WIFI_TICK=0

while true; do
    sleep 3

    # 1. Ensure zero stock cloud processes are running
    for proc in gkapi gkcam K3SysUi logmain; do
        if ps | grep -w "$proc" | grep -v grep >/dev/null 2>&1; then
            killall "$proc" 2>/dev/null
        fi
    done

    # 2. Keep gklib running
    if ! ps | grep -w "gklib" | grep -v grep >/dev/null 2>&1; then
        cd /userdata/app/gk
        ./gklib -a /tmp/unix_uds1 printer.cfg >>/tmp/gklib.log 2>&1 &
        sleep 3
    fi

    # 3. Keep opens1-daemon running (with automatic Wi-Fi OTA crash-loop rollback!)
    if ! ps | grep -w "opens1-daemon" | grep -v grep >/dev/null 2>&1; then
        if [ -f "${PENDING_FLAG}" ] && [ -f "${OPENS1_DIR}/opens1-daemon.prev" ]; then
            c=0
            [ -f "${CRASH_FILE}" ] && c=$(cat "${CRASH_FILE}" 2>/dev/null)
            c=$((c + 1))
            echo "${c}" > "${CRASH_FILE}"
            if [ "${c}" -ge 3 ]; then
                echo "[watchdog] Wi-Fi OTA binary crashed 3x — auto-rolling back to opens1-daemon.prev!" >>/tmp/opens1.log
                cp -f "${OPENS1_DIR}/opens1-daemon.prev" "${OPENS1_DIR}/opens1-daemon"
                chmod +x "${OPENS1_DIR}/opens1-daemon"
                rm -f "${PENDING_FLAG}" "${CRASH_FILE}"
                sync
            fi
        fi

        "${OPENS1_DIR}/opens1-daemon" \
            -klipper /tmp/unix_uds1 \
            -gcodes /useremain/app/gk/gcodes \
            -config /userdata/app/gk/printer.cfg \
            -ota-dir "${OPENS1_DIR}" \
            -http :80 \
            -moonraker :7125 \
            >>/tmp/opens1.log 2>&1 &
    fi

    # 4. Self-healing Wi-Fi check every ~15 seconds (loads RTL8723DS.ko if missing!)
    WIFI_TICK=$((WIFI_TICK + 1))
    if [ "${WIFI_TICK}" -ge 5 ]; then
        WIFI_TICK=0
        if [ ! -d /sys/class/net/wlan0 ]; then
            [ -f /oem/usr/ko/cfg80211.ko ] && insmod /oem/usr/ko/cfg80211.ko 2>/dev/null
            [ -f /oem/usr/ko/RTL8723DS.ko ] && insmod /oem/usr/ko/RTL8723DS.ko 2>/dev/null
            sleep 1
        fi
        if [ -d /sys/class/net/wlan0 ]; then
            if ! ifconfig wlan0 2>/dev/null | grep -q "inet addr:"; then
                WPA_CFG="/userdata/wifi_cfg/wpa_supplicant.conf"
                if [ -f "${WPA_CFG}" ]; then
                    if ! ps | grep -w "wpa_supplicant" | grep -v grep >/dev/null 2>&1; then
                        ifconfig wlan0 up 2>/dev/null
                        wpa_supplicant -Dnl80211 -i wlan0 -c "${WPA_CFG}" >>/tmp/wpa.log 2>&1 &
                        sleep 2
                    fi
                    if ! ps | grep "udhcpc.*wlan0" | grep -v grep >/dev/null 2>&1; then
                        udhcpc -b -i wlan0 >>/tmp/udhcpc.log 2>&1 &
                    fi
                fi
            fi
        fi
    fi
done
