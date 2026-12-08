#!/usr/bin/env bash
# Nightly compressed dump, 14 days kept. Install as the postgres user's cron:
#   sudo -u postgres crontab -e
#   15 2 * * * /opt/paybill/deploy/backup.sh >> /var/log/paybill-backup.log 2>&1
# A backup on the same disk is not a backup: copy the directory off the VM as well
# (e.g. rclone to Oracle Object Storage, which has a free tier).
set -euo pipefail

DB="${PAYBILL_DB:-paybill}"
DIR="${BACKUP_DIR:-/var/backups/paybill}"
KEEP_DAYS="${KEEP_DAYS:-14}"

mkdir -p "$DIR"
file="$DIR/${DB}-$(date -u +%Y%m%dT%H%M%SZ).sql.gz"
pg_dump --no-owner "$DB" | gzip -9 > "$file.tmp"
mv "$file.tmp" "$file"
find "$DIR" -name "${DB}-*.sql.gz" -mtime +"$KEEP_DAYS" -delete
echo "$(date -u +%FT%TZ) backup ok: $file ($(du -h "$file" | cut -f1))"
