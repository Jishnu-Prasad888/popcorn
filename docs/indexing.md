# Indexing

The indexer is **persistent and incremental**. Its job is to keep the library
database in sync with the real filesystem without expensive repeated work and
without ever touching original files.

## Design contract

- The original file's content must never change because of indexing. This is
  verified by tests: scanning a file leaves its SHA-256 checksum identical
  before and after, and the file size is unchanged.
- Re-indexing an unchanged library is cheap: no content hashing unless size or
  mtime indicates a change.
- Missing files keep their metadata, tags, album memberships, memory links, and
  permissions. Deletions are reconciled, not silently forgotten.

## Architecture

```
Library root
    │
    ▼
Scanner (internal/indexer)
    │  walks filesystem, applies staged detection
    ▼
StateStore (internal/indexer)
    │  persists/queries indexed_files in per-library SQLite
    ▼
per-library library.db  (<root>/.popcorn/library.db)
```

Background jobs (`internal/jobs`) make scanning asynchronous and restart-safe.
The `IndexManager` (`internal/indexer`) is the entry point for HTTP handlers.

## Staged change detection

To avoid hashing every file on every scan, identity is decided in stages:

1. **Relative path** within the library root (normalised to forward slashes for
   portability).
2. **File size** and **modification time** — if both match the indexed record,
   the file is marked unchanged and no further work is done.
3. **SHA-256 content hash** — computed only when size or mtime has changed, or
   when the file is new and move detection is needed.

SHA-256 is not computed for unchanged files.

## Scan outcomes

Each file encountered in a scan is classified as one of:

| Outcome | Condition |
|---------|-----------|
| **unchanged** | Same path, size, mtime as indexed record |
| **modified** | Same path, different size or mtime (hash confirms change) |
| **new** | Path not in index, no matching hash found |
| **moved** | Path not in index, but hash matches an existing entry not yet seen in this scan |
| **missing** | Entry in index not encountered anywhere in the walk |

After the walk, all indexed entries that were not visited are marked `missing`.
Missing entries retain all application-level data (tags, album memberships,
memories, permissions).

A file is only marked missing when the scan could tell it is gone:

- an unreadable library root, or a `.popcorn` that vanishes mid-scan, fails the
  scan;
- files under a folder that could not be read are left as they were;
- a walk that finds no file at all, in a library that held two or more, is taken
  for an empty mount point and marks nothing.

Only rows that changed are written, and the follow-up work (catalog sync,
probes, thumbnails, photo details) runs only when the index changed, on a
manual scan, at start-up, or after six hours.

## Watching for changes

With automatic scanning on, Linux and Windows watch the library folders
(inotify) and scan about 10 seconds after they go quiet. The periodic scan
remains for what watching cannot see: network shares, and libraries with more
folders than the system's watch limit (`fs.inotify.max_user_watches`), which
fall back to it with a warning in the log.

## Move detection

When a new path is discovered, its SHA-256 hash is looked up in the index. If
an existing entry with the same hash has not yet been visited in this scan pass,
it is treated as a **moved** file rather than a new file. The old path is
replaced with the new path in-place; no new row is created.

Move detection works for:
- files renamed within the same directory
- files moved to a different directory
- files moved and renamed simultaneously (if content is identical)

## Reconciliation

When a library reconnects after being offline (see
[libraries.md](libraries.md)), the indexer reconciles instead of rebuilding.
Files with matching path + size + mtime are left untouched and counted as
`unchanged`. Only genuinely new, modified, or moved files incur the cost of
hashing.

## Ignore rules

Each library can leave things out of its index. Rules live in the library's
own `ignore_rules` table (in `.popcorn/library.db`), so they travel with it.

| Kind | Pattern | Leaves out |
|------|---------|------------|
| `path` | `2019/raw` | That folder and everything under it, or that one file. Stored relative to the root; an absolute path inside the library is accepted and converted. |
| `extension` | `xmp` | Every file with that extension, in any letter case. A leading `.` or `*.` is dropped. |
| `name` | `Thumbs.db`, `*.tmp`, `@eaDir` | Every file or folder with a matching name anywhere in the library (`*` and `?` wildcards, any letter case). |

An ignored folder is never walked. Files indexed before a rule covered them are
marked `missing` on the next scan, so their tags, albums and notes come back if
the rule is removed. The Libraries page edits rules under **Ignore rules**,
where paths can be typed or picked by browsing the library, and saving starts a
scan.

## Background jobs

Index scans run as background jobs in `index_jobs` (per-library SQLite table).

Job lifecycle:
```
queued → running → completed
              └──→ failed (with retry after backoff)
              └──→ cancelled
```

Jobs survive process restarts: any `running` job found when a library's worker
starts is reset to `queued`. Workers use exponential backoff for retries (10 s ×
3 × attempt). A job that used up its retries can be queued again after six
hours. Completed jobs are deleted after a day, failed ones after a week.

## HTTP API

| Method | Path | Description |
|--------|------|-------------|
| `POST` | `/api/v1/libraries/{id}/index` | Enqueue a scan job. Returns `job_id`. |
| `GET`  | `/api/v1/libraries/{id}/index/status` | Present/missing/deleted counts + active job. |
| `GET`  | `/api/v1/libraries/{id}/ignore` | The library's ignore rules: `{"rules": [{"kind", "pattern"}]}`. |
| `PUT`  | `/api/v1/libraries/{id}/ignore` | Replace the ignore rules; returns them normalized. `400` for an invalid rule. |
| `GET`  | `/api/v1/libraries/{id}/fs?path=rel` | Folders and files directly inside one folder of the library (relative paths, `.popcorn` hidden, at most 2000 files). |

All of these require admin authentication. Scanning an offline library returns
`409 Conflict`.

## File status values

| Status | Meaning |
|--------|---------|
| `present` | File exists at its indexed path |
| `missing` | File was not found on the last scan; metadata retained |
| `deleted` | File has been explicitly removed from the index |

## What the indexer never does

- Reads file content except for SHA-256 hashing (streaming, 32 KiB chunks)
- Writes to any original file
- Moves, renames, or copies original files
- Loads large files into memory (streaming I/O, bounded memory)
- Indexes files inside `.popcorn/` (the metadata directory is always skipped)
