# OCI Bundle Format

This page describes the OCI artifact AICR writes for a bundle, so that other
tools can build, mirror or verify one. It records what AICR produces today.

The same format is written by:

- `aicr bundle` with an `oci://` or `oci-layout:` output, for every deployer
  except `argocd-helm`
- the recipe catalog publisher
- the recipe evidence push

The `argocd-helm` deployer writes a Helm chart artifact instead. That is a
different format and is not described here. Signatures and attestations are
separate referrer manifests and are not part of it either.

## Manifest

The artifact is one OCI image manifest
(`application/vnd.oci.image.manifest.v1+json`), packed as ORAS image manifest
version 1.1.

| Field | Value |
|-------|-------|
| `schemaVersion` | `2` |
| `artifactType` | `application/vnd.nvidia.aicr.artifact` |
| `config` | The OCI empty descriptor, see below |
| `layers` | Exactly one, see [Layer](#layer) |
| `subject` | Absent |

The config is the empty descriptor, including its inline `data`:

```json
{
  "mediaType": "application/vnd.oci.empty.v1+json",
  "digest": "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a",
  "size": 2,
  "data": "e30="
}
```

### Manifest annotations

`org.opencontainers.image.created` is always `1970-01-01T00:00:00Z`. The other
annotations depend on what produced the artifact.

| Producer | Annotations besides `created` |
|----------|-------------------------------|
| `aicr bundle` | `org.opencontainers.image.version` (the AICR version), `org.opencontainers.image.vendor` (`NVIDIA`), `org.opencontainers.image.title` (`AICR Bundle`), `org.opencontainers.image.source` (`https://github.com/NVIDIA/aicr`) |
| Recipe evidence | `version`, `vendor` and `source` as above, `org.opencontainers.image.title` (`AICR Recipe Evidence`), `org.opencontainers.image.description` |
| Recipe catalog | `org.opencontainers.image.version`, `aicr.run/catalog-aicr-versions`, `aicr.run/catalog-schema` |

### Serialization

The manifest digest is taken over these bytes: JSON with no insignificant
whitespace and no trailing newline, members in the order `schemaVersion`,
`mediaType`, `artifactType`, `config`, `layers`, `annotations`, descriptor
members in the order `mediaType`, `digest`, `size`, then `annotations` or
`data`, and annotation keys sorted.

## Layer

| Field | Value |
|-------|-------|
| `mediaType` | `application/vnd.oci.image.layer.v1.tar+gzip` |
| `digest`, `size` | Of the compressed bytes |

The layer descriptor carries three annotations:

| Annotation | Value |
|------------|-------|
| `io.deis.oras.content.digest` | `sha256:` digest of the uncompressed tar |
| `io.deis.oras.content.unpack` | `true` |
| `org.opencontainers.image.title` | `.` |

The `title` and `unpack` annotations let an ORAS file store unpack the archive
into its destination directory. Without a title the store writes nothing.

Packaging does not enforce a size limit on the layer. A consumer sets its own,
see [Reading a bundle](#reading-a-bundle).

## Archive

### Which files

The archive holds regular files and the directories that lead to them.

- A symbolic link or other non-regular file is an error, not skipped.
- An empty directory is left out.
- `aicr bundle` rejects two paths that differ only in letter case, a path with a
  backslash or a control character, and a path that is not a clean relative
  path.

### Entry order and names

Entries are in ascending byte order of their names, where a directory name ends
in `/`. A directory entry comes before the first file inside it. Names are
relative, use `/`, and have no `./` prefix. There is no entry for the root.

Byte order is not the order of a directory walk. `component.txt` comes before
`component/`, because `.` sorts before `/`.

### Headers

| Field | Directory | Regular file |
|-------|-----------|--------------|
| Type flag | `5` | `0` |
| Mode | `0755` | The file's permission bits |
| Size | `0` | Content length |
| uid, gid | `0` | `0` |
| uname, gname | Empty | Empty |
| mtime | `0` | `0` |
| devmajor, devminor | `0` | `0` |

**File permission bits are part of the artifact's identity.** The same content
with mode `0600` and with mode `0644` gives different layer and manifest
digests. Only the nine permission bits are kept; set-user-ID, set-group-ID and
sticky bits are dropped. Git records only the executable bit, so a tree checked
out from git can have other modes than the tree that was packaged.

### Encoding

The archive is written with Go's `archive/tar` without forcing a format. Each
entry uses USTAR when USTAR can hold it. A name that is not ASCII, or that does
not fit USTAR's 155-byte prefix and 100-byte name, gets a PAX extended header.

Numeric fields are octal, padded with leading zeros and ended by a NUL,
`devmajor` and `devminor` included. Some writers, Python's `tarfile` among them,
leave those two empty for regular files and directories, which changes the tar
digest. The checksum is six octal digits, a NUL and a space. File content is padded with
zeros to a multiple of 512 bytes. The archive ends with two zero blocks and is
not padded further to a record size, unlike the default output of GNU tar.

## Compression

The tar is compressed as a single gzip member at level 9 (best compression),
with no name, comment or extra field, a modification time of zero and OS byte
`255`. The ten header bytes are `1f 8b 08 00 00 00 00 00 02 ff`.

The compressed bytes also depend on the DEFLATE encoder. AICR uses Go's
`compress/gzip` from the toolchain that built it. Another encoder, or another Go
release, can produce a valid gzip stream of the same tar with different bytes.
The tar digest in `io.deis.oras.content.digest` then still matches, but the layer
and manifest digests do not. A tool that must reproduce AICR's digests should
check itself against the [test vectors](#test-vectors).

## Reading a bundle

The recipe catalog puller in
[`pkg/oci/recipe_pull.go`](https://github.com/NVIDIA/aicr/blob/main/pkg/oci/recipe_pull.go)
reads this format and is the reference for a strict consumer. It requires:

- an OCI image manifest with `schemaVersion` `2`, the `artifactType` above and no
  `subject`
- the empty config exactly as shown, including `data`
- exactly one `tar+gzip` layer whose descriptor has no `urls`, `data`,
  `platform` or `artifactType`
- one gzip member with nothing after it
- only directory and regular-file entries, with clean relative paths, no
  duplicates and no sparse files

It does not check annotations, and it does not restore file modes.

Its size limits belong to the puller, not to the format: 1 MiB for the manifest,
64 MiB for the compressed layer, 128 MiB expanded, 10 MiB for one file, and 4096
files and directories. They are defined in
[`pkg/defaults/timeouts.go`](https://github.com/NVIDIA/aicr/blob/main/pkg/defaults/timeouts.go).

## Test vectors

The vectors are in
[`pkg/oci/testdata/bundle-format`](https://github.com/NVIDIA/aicr/blob/main/pkg/oci/testdata/bundle-format):

| File | Content |
|------|---------|
| `tree/` | The source files |
| `vector.json` | The mode of each source file, the expected archive entries, and the tar, layer and manifest digests and sizes |
| `manifest.json` | The expected manifest. The trailing newline of the file is not part of it |

Set each file's mode from `vector.json` before packaging. Do not rely on the
modes of a checkout.

[`pkg/oci/format_vector_test.go`](https://github.com/NVIDIA/aicr/blob/main/pkg/oci/format_vector_test.go)
packages the tree with AICR's own code and compares the result with these files.
