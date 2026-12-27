#!/bin/sh
# OpenS1 USB Stock Restore Package (executed by Kobra S1 channel.sh)
UPDATE_DIR="/useremain/update_swu"
SWU_USB="/mnt/udisk/aGVscF9zb3Nf/update.swu"

rm -rf "${UPDATE_DIR}" /useremain/update.swu
if [ -f "${SWU_USB}" ]; then
    rm -f "${SWU_USB}"
fi
sync

if [ -x /userdata/opens1/restore_stock.sh ]; then
    /userdata/opens1/restore_stock.sh
else
    BACKUP_DIR="/userdata/opens1/stock_backup"
    GK_DIR="/userdata/app/gk"
    [ -f "${BACKUP_DIR}/start.sh" ] && cp -f "${BACKUP_DIR}/start.sh" "${GK_DIR}/start.sh" && chmod +x "${GK_DIR}/start.sh"
    [ -f "${BACKUP_DIR}/appCheck.sh" ] && cp -f "${BACKUP_DIR}/appCheck.sh" "${GK_DIR}/appCheck.sh" && chmod +x "${GK_DIR}/appCheck.sh"
    sync
    reboot
fi
