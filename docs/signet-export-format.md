# Signet export format, version 1

`mandalore signet export` writes a whole 3.0 signet to one archive, and
`mandalore signet import` loads one into a new, empty signet. The format is
versioned apart from the database schema, so an archive from 3.0 imports into
later versions, and it can be read without Mandalore: it is a zstd-compressed
tar of JSON and plain files.

```sh
mandalore signet export /srv/mandalore/signets/primary/signet.db --out primary.tar.zst
mandalore signet import primary.tar.zst --into /srv/mandalore/signets/copy
```

Export reads one consistent snapshot, so it can run while the server serves
the signet. It refuses an existing output file and creates the archive `0600`.
Import creates `DIR/signet.db` and refuses if it exists: it never merges into
a signet.

## Contents

| Entry | What it holds |
| --- | --- |
| `manifest.json` | First, always. Described below. |
| `tables/<table>.jsonl` | One file per exported table, in table-name order: one JSON object per row, in the table's insertion (rowid) order. |
| `blobs/<sha256>` | Each blob's bytes, named by their SHA-256, in hash order. |

Every entry is a regular file, and the entries after the manifest come in the
order its `files` list gives. There are no directories, links or other
entries.

### `manifest.json`

```json
{
  "format": "mandalore-signet-export",
  "format_version": 1,
  "signet_id": "signet-…",
  "name": "Example",
  "schema_version": 2,
  "exported_at": "2026-12-01T12:00:00Z",
  "tables": {
    "writes": {
      "file": "tables/writes.jsonl",
      "rows": 42,
      "columns": [{"name": "write_id", "type": "TEXT"}, {"name": "at", "type": "INTEGER"}]
    }
  },
  "files": [
    {"name": "tables/writes.jsonl", "size": 9120, "sha256": "…"},
    {"name": "blobs/9f86…", "size": 4, "sha256": "9f86…"}
  ],
  "blobs": 1,
  "left_out": ["adoption_runs", "blob_unreferenced", "embed_queue"]
}
```

- **`schema_version`** is the source database's schema version. An import
  maps rows by column name onto its own schema, and takes an archive from
  schema 8 (every 3.0 and 3.1 release) or later; see the tables rule below.
- **`tables`** names every exported table, with its file, row count and its
  columns in order.
- **`files`** lists every entry after the manifest, in archive order, with
  its size in bytes and SHA-256. A blob's name is its SHA-256.
- **`blobs`** is the number of blob files.
- **`left_out`** lists the tables an export never carries (below).
- **`warnings`**, present only when there are any, lists what the export couldn't be sure
  of, as text: for example that it can't tell whether the write-ahead log it read belongs
  to the signet, or that the log is damaged and the archive lacks the saves after the
  damage. Import ignores it; 4.0.0 and later accept it.

### Rows

Each line of a table file is one JSON object with every column of the
manifest's list, at most 256 MiB. A value is `null`, or by the column's type:

- **`INTEGER`**: a JSON number, a 64-bit integer. Times are Unix nanoseconds.
- **`TEXT`**: a JSON string. Export refuses text that isn't valid UTF-8,
  which JSON couldn't carry exactly, and names the table and column.
- **`BLOB`**: a base64 string (standard alphabet, with padding).

A `blobs` row has `sha256`, `size` and `created_at`; its bytes are the file
`blobs/<sha256>`.

## What an export carries, and leaves out

It carries the whole signet: every history table, withdrawn and superseded
content included, the blobs, adopted items and sources (which hold portable
locators only, never a credential or local path), the migration that brought
it from 2.x, and that migration's archived 2.x files. It leaves out:

| Left out | Why |
| --- | --- |
| `record_state`, `item_ids` | Derived from history; import rebuilds them. |
| `search_items`, `search_fts`, `embeddings`, `embed_queue` | The search index and embeddings; rebuilt and recomputed. |
| `blob_unreferenced` | The blob sweep's marks; the sweep marks again. |
| `requests` | Request keys answer one server's retries for 30 days. |
| `adoption_runs` | One server's sync log; its errors can name local paths. |
| `import_files` rows under `state_dir/` | The 2.0 cutover receipt, which is server state: the slug, the server device and the operator's reasons for lost devices. |
| A migration receipt's server fields | `slug`, `remote_check` and `server_state` (what `server.db` received), and `error`, which can name local paths. The receipt keeps `signet_id`, `migration_id`, `source_commit`, `files_archived`, `verification` and `result`. |
| Everything in `server.db` | OAuth clients, tokens, passkeys, sessions, client devices, backup state: server state, never part of a signet. |

## What import checks

An import writes nothing unless every check passes:

- the format and version, and the manifest first;
- the manifest's `files`: each named once, a known name, a bounded size
  (4 GiB an entry, 64 GiB in all), one per table and one per blob;
- free space beside the target for twice the declared total;
- each entry, before it is written: the next declared file, a regular file
  of the declared size, and, as it streams, the declared SHA-256 (a blob's
  is its name);
- no entry the manifest doesn't declare;
- the tables: exactly the exported tables of the importing schema, less
  those a later schema step added (an archive from schema 8 has no
  `record_links` or `link_events`, which schema 9 added in 3.2), each with
  exactly its columns and types. An archive older than schema 8, or newer
  than the importing build, is refused;
- each blob at most 100 MiB, the blob ceiling, in the manifest and in its
  row, its file's size against the row before it is read, and one blob file
  per row;
- each row a single JSON object, with nothing after it;
- `signet_meta` naming the manifest's signet;
- after loading, each table's row count against the manifest, and every
  foreign key;
- after rebuilding the derived tables, the whole revision graph by the 2.x
  rules: every revision, its device and sources, and every record's
  visibility events and moves, and every record link and its events by the
  rules `memory_link` applies. An archive of a signet with a graph fault,
  such as a parent in another record, is refused (#301).

It builds the new `signet.db` in one transaction, rebuilds the derived tables,
and only then links the file into place; it also refuses a target with a
stale `-wal` or `-shm` file beside it. `mandalore signet check` passes on the
result. Nothing is queued for embedding: embeddings arrive with the 3.0
retrieval work, which fills them from the imported history.
