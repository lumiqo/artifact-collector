# artifact-collector

Discover and validate files anywhere under a directory using a single YAML
Artifact Set. Use the JSON result as a manifest for downstream programs. The CLI
has no runtime service dependencies and opens artifact contents only when their
type declares a schema.

## Build and run

With Go 1.25 or later:

```sh
go test ./...
CGO_ENABLED=0 go build
./artifact-collector scan examples/artifacts --definition examples/definition.yaml
./artifact-collector scan examples/artifacts -d examples/definition.yaml --json
```

`scan` takes a directory argument and a `--definition <file>` option (alias
`-d`). Flags may appear before or after the directory. An explicit path takes
precedence over its environment variable. At startup the CLI fills each omitted
path independently from `LUMIQO_ARTIFACT_DIR` and
`LUMIQO_ARTIFACT_DEFINITION`, respectively. For a typed Lumiqo Worker issue,
these point to `results/<issue_number>/` and `.lumiqo/artifacts/<type>.yaml`
in the issue repository. The CLI selects the definition by path and ignores
the Worker's `LUMIQO_ARTIFACT_TYPE` metadata.

```sh
export LUMIQO_ARTIFACT_DIR="$PWD/examples/artifacts"
export LUMIQO_ARTIFACT_DEFINITION="$PWD/examples/definition.yaml"
./artifact-collector scan
./artifact-collector
./artifact-collector --json
./artifact-collector scan examples/artifacts --json
```

If a required path is missing or empty, the CLI reports it on stderr and exits
with code 2 before scanning. Use `--help` or `scan --help` for usage.

Use `--verbose` to list valid files in the text
report, and `--max-errors N` to set the global detailed diagnostic limit.
The default is 20. Set it to 0 to keep only result summaries and error counts.

## Artifact Set definition

```yaml
version: 1
name: research
description: Optional description of the expected deliverables
artifacts:
  observation:
    suffixes: [.observation.jsonl, .observation.ndjson]
    min_count: 1
    schema:
      type: object
      required: [source]
      properties:
        source: {type: string}
      additionalProperties: false
  report:
    suffixes: [.report.md]
    min_count: 1
    max_count: 1
```

- The definition is one YAML document. It requires `version: 1`, a nonblank
  `name`, and an `artifacts` mapping keyed by nonblank artifact type names.
  `description` is an optional string. Unknown definition fields and duplicate
  mapping keys are errors.
- Each type declares a nonempty list of literal filename endings in
  `suffixes`. Matching is case-sensitive and applies to the base filename.
  `.observation.jsonl` is a single suffix. Overlapping suffixes within a type
  count once per file. Equal or overlapping endings across types are errors.
- `min_count` defaults to zero. An omitted `max_count` allows any number of
  matches. Counts are non-negative integers. Both limits apply to all matching
  files, including invalid ones.
- `schema` is an optional inline JSON Schema Draft 2020-12 object or boolean.
  Additional properties are allowed by default. Internal references such as
  `#/$defs/observation` work. Resource loading from the network and local
  filesystem is disabled. The compiler uses the draft's standard annotation
  behavior for `format`.
- With a schema, the suffix must end in `.json`, `.jsonl`, `.ndjson`,
  `.yaml`, or `.yml` (extension detection is case-insensitive).
  JSON accepts one complete value. YAML accepts one document containing
  JSON-compatible values with string keys. Quote timestamps to use them as
  strings. YAML merge keys, custom tags, binary scalars, and non-finite
  numbers are outside the supported data model.
- For JSONL and NDJSON, each physical line must contain one JSON value.
  Blank lines containing only spaces, tabs or carriage returns are skipped.
  The scan accepts LF, CRLF, and a final line without a newline. An empty
  file contributes zero records and may pass. Invalid lines count as
  failures and scanning continues.
- Without a schema, any suffix and file content are accepted. Only regular
  file existence, metadata and count limits are checked.

## Results

The text report shows per-type file and JSONL line counts, failed files and
available diagnostic details. `--verbose` adds successful files and their JSONL line counts.

With `--json`, standard output contains one JSON object when scanning starts.
CLI and definition errors are reported on standard error with empty standard
output. Scan I/O failures produce an invalid manifest with partial results
and a diagnostic on standard error.

| Field | Meaning |
| --- | --- |
| `valid`, `name` | Overall result and Artifact Set name |
| `definition_sha256` | Hex SHA-256 of the exact definition bytes |
| `types` | Type name, match count, valid and invalid file counts, configured limits, and any `count_violation`. An unlimited maximum is `null`. |
| `files` | All matches, including failures, in relative path order using slash separators. Each includes `path`, `type`, `format`, `size_bytes`, `valid`, `errors` and `error_count`. The format is the lowercased final extension or `unknown`. Size can be `null` if metadata could not be read. |
| `parsed_lines`, `validated_lines`, `failed_lines` | Present for schema-checked JSONL and NDJSON files. Schema failures count as both parsed and failed. Parse failures count only as failed. |
| `ignored_files` | Regular files whose names match no configured suffix |
| `errors` | Retained scan and count diagnostics. File diagnostics appear under their files, with one-based `line` where applicable. |
| `error_count`, `omitted_errors` | Total failures and number of diagnostic details omitted by the global limit |

One error is counted per failed JSON/YAML document, failed JSONL line, count
violation or I/O failure. A schema diagnostic can contain several reasons.
Type entries are sorted by name and file diagnostic details are allocated
in relative path and line order before count diagnostics.

| Exit code | Meaning |
| --- | --- |
| 0 | All checks passed |
| 1 | An artifact or count check failed |
| 2 | An invalid command, definition or I/O failure prevented a complete scan |

## Safety and limits

The scan reads the definition and artifacts in place. It does not modify,
copy, or transform them. Symlink entries and special files are skipped.
The scan directory itself cannot be a symlink. Use a stable tree during the
scan because results are not an atomic filesystem snapshot.

JSONL is streamed with a maximum of 16 MiB per physical line, including any
carriage return and excluding the newline. A longer line is reported as a
failed line, drained without retaining the excess, and scanning resumes at
the next line. JSON and YAML inputs are validated in memory. YAML conversion is
limited to 512 levels and 1,000,000 expanded nodes. The manifest retains one
entry per matched file. Validation is limited to the configured per-file
schemas and per-type counts.
