# Known Gaps

## Signal Action Type

The `SIGNAL` action type (Signal CLI integration) is not implemented.

The `notification.Execute()` function returns an error for this type.

Implementation requires: local Signal CLI installed, D-Bus or signal-cli REST API.

Planned for a future release.

## Web UI

The static web UI (HTMX frontend) is not included in this build.

The API server serves `/` from `./web/` directory — this directory does not exist yet.

The API is fully functional via CLI and curl.

## launchd / systemd Unit Files

OS service integration files are not included.

Planned for Phase 6.

## Full CLI `will edit` and `crypto rotate`

These commands are stubbed in `cmd/dw/main.go` for brevity in this build. Full interactive editor integration and multi-will key rotation transaction logic are production-ready patterns but were not expanded in this session to keep the core daemon and API complete.

## Backup encryption in `CreateBackup`

Fixed: encrypted backups keep the manifest next to the original backup path, and `RestoreBackup` accepts either the original path or the `.enc` path. All file/crypto errors are now checked.

## CLI backup/create/restore and action add

`dw backup create`, `dw backup restore`, and `dw action add` are still stubs that print a message. The library functions (`storage.CreateBackup`, `storage.RestoreBackup`, and the API) are implemented.

## API stubs

`PUT/DELETE /api/v1/wills/{id}/actions/{aid}` return `not_implemented_yet`. `GET /api/v1/audit/{id}` returns a placeholder response. `POST /api/v1/checkin` now checks in all active wills.

## SIGHUP config reload

Sending SIGHUP logs a notice; it does not reload configuration. Restart the daemon to apply config changes.

## Test coverage

Tests cover crypto round-trip/wrong passphrase, config validation, will state transitions/check-in, and scheduler CAS/retry/overdue logic. API, notification delivery, backup restore, and CLI flows still need integration tests.