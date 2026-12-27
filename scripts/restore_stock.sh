#!/bin/sh
# OpenS1 Safe Stock Rollback Script — restores original Anycubic startup scripts cleanly
BACKUP_DIR="/userdata/opens1/stock_backup"
GK_DIR="/userdata/app/gk"

echo "[opens1] Restoring stock startup configuration..."
if [ -f "${BACKUP_DIR}/start.sh" ]; then
    cp -f "${BACKUP_DIR}/start.sh" "${GK_DIR}/start.sh"
    chmod +x "${GK_DIR}/start.sh"
fi
if [ -f "${BACKUP_DIR}/appCheck.sh" ]; then
    cp -f "${BACKUP_DIR}/appCheck.sh" "${GK_DIR}/appCheck.sh"
    chmod +x "${GK_DIR}/appCheck.sh"
fi
if [ -f "${BACKUP_DIR}/restart_k3c.sh" ]; then
    cp -f "${BACKUP_DIR}/restart_k3c.sh" "${GK_DIR}/restart_k3c.sh"
    chmod +x "${GK_DIR}/restart_k3c.sh"
fi

umount /etc/hosts 2>/dev/null
sync

# Audible 3-beep confirmation
for i in 1 2 3; do
    echo 1 > /sys/class/pwm/pwmchip0/pwm0/enable 2>/dev/null
    sleep 0.2
    echo 0 > /sys/class/pwm/pwmchip0/pwm0/enable 2>/dev/null
    sleep 0.15
done

reboot
