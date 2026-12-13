# Patris filesystem backups

`patris-export backup` manages a dedicated repository on the workstation. The project and `backup_p` have independent revision histories. A capture accepts either source or both. Its default process guard requires `patris81.exe` to be closed before scanning and again before publication.

## Sources

- `--project` captures the application files and the selected top-level account directories. Choose `--all-accounts` or repeat `--account` with the exact account directory names. Directory matching is case-insensitive and accepts `dataN`, `datan` and `datanN` as used for Patris data directories. A missing selected account fails the project capture.
- Each included account keeps its original `company.inf` bytes alongside its tables, indexes and other companion files. The revision lists each included account and the path to its company file when present. A root-level `company.inf` is archived like any other project file.
- `--backup-p` captures the entire explicitly selected directory, including pre-existing archives. The project account filter applies to the project scope. Inspect the custody of `backup_p` before selecting it if some of its prior backups contain other accounts.
- Repositories and mounted delivery directories must be outside the source trees. Source symlinks and special files encountered in scope fail the capture. Store the repository under a protected local directory. On Windows, set the parent ACL for the backup account before the first capture.

## Capture and schedule

```powershell
$vault = 'E:\PatrisBackups'
$project = 'D:\Applications\Patris'
$history = 'D:\Applications\backup_p'

patris-export backup --repository $vault capture --project $project --account data1 --backup-p $history
patris-export backup --repository $vault capture --project $project --all-accounts --trigger external
patris-export backup --repository $vault capture --project $project --all-accounts --trigger shutdown
patris-export backup --repository $vault tick --project $project --all-accounts --backup-p $history --timezone Asia/Tehran --window 22:00-03:00 --days sat,sun,mon,tue,wed,thu --weekly-full
patris-export backup --repository $vault watch --project $project --all-accounts --backup-p $history --timezone Asia/Tehran --window 22:00-03:00 --after-close
```

Substitute the approved paths and account selections. The example hours and days illustrate options. `tick` is a one-shot command for an external scheduler. It selects a full snapshot on the first eligible successful capture of each calendar month and optionally each ISO week. The first capture always establishes a full revision. Other daily checkpoints use deltas when files change. An overnight window belongs to the day it opens. The daily receipt records the year, month, ISO week, day and exact revision. Multiple checkpoints can point to the same full archive when the data is unchanged. The repository retains revisions and receipts without automatic expiration.

`watch` runs in the foreground. With `--after-close`, it additionally captures on an observed running-to-closed transition, including outside the scheduled window. A shutdown workflow can invoke `capture --trigger shutdown` with time for the scan and compression to finish. That flag records the trigger, and the caller supplies the shutdown hook. Graceful application exit remains a separate feature.

A full snapshot contains all files and directories within the chosen scope. Each delta contains added and changed files and an explicit deletion inventory. SHA-256 identifies actual changes, including replacements where size and timestamp are identical. Timestamp-only touches do not create new revisions. A second scan checks the inventory and contents before publication. `--allow-unconfirmed` permits a best-effort filesystem copy when Patris is running or cannot be observed. The manifest records both process observations. The format covers filesystem contents, empty directories, modification times and mode information visible to Go. It provides no VSS, Windows ACL, registry or BDE application-consistency capture.

## Inspect, transfer and restore

```powershell
patris-export backup --repository $vault list project
patris-export backup --repository $vault inspect project $revision
patris-export backup --repository $vault archive project $revision --to 'E:\exports\project.tar.gz'
patris-export backup --repository $vault send project $revision --directory '\\backup-host\protected\patris'
patris-export backup --repository $vault send project $revision --remote 'patris-crypt:workstation-one'
patris-export backup --repository $vault remote-list project --remote 'patris-crypt:workstation-one'

$recovery = 'E:\PatrisRecoveryRepository'
patris-export backup --repository $recovery fetch project $revision --remote 'patris-crypt:workstation-one'
patris-export backup --repository $recovery restore project $revision --to 'E:\PatrisRestored'
```

Use a revision ID from `list` or `remote-list`. Use the separate scope name `backup_p` to operate on those revisions. `archive` assembles a standard tar.gz for a single revision. For a delta, its tar.gz contains only changed members. Use `restore` to apply the whole chain, including deletions, into a new directory. Restore verifies archive parts, members and file bytes. Keep recovery separate from the live installation until an operator validates the restored data.

Archives use gzip level 9 and are stored as SHA-256-addressed parts of at most 8 MiB. Matching parts share storage. `send` publishes the required parts and ancestry before the requested revision manifest. `fetch` reconstructs a local repository from a selected remote revision. Retrying verifies completed parts and transfers the remaining parts. An unfinished part can be sent again. CLI transfer progress reports verified items and bytes, total items and bytes, and reused bytes on stderr as line-delimited JSON. Capture commands report scope, revision and schedule results on stdout. They can accept the same destination flags for automatic delivery. Pending automatic deliveries and verified receipts stay in the local repository. Explicit `send` rechecks the destination.

For a mounted directory or SMB share, grant access only to the backup and recovery accounts. For cloud or remote storage, configure a dedicated writable [rclone remote](https://rclone.org/docs/) behind [rclone crypt](https://rclone.org/crypt/) and keep the configuration and recovery key outside the vault. This path can use supported writable providers such as Dropbox, Google Drive, SFTP, WebDAV, FTP/FTPS and object storage. Run the task and configure rclone under the same service account. Use one writer per remote repository. Test the chosen backend with disposable data and a restore before transferring company data. Keep a stable destination alias after enabling delivery because queued transfers and receipts are keyed to the destination.

Private Telegram, email, generic HTTP uploads and direct rsync remain follow-up transports. Each needs its own delivery and recovery behavior. Provider credentials and company data stay out of commands committed to Git.
