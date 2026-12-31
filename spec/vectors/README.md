# The shared vectors

`manifest.json` is what the Rust, Go and Swift libraries are held to, byte for byte. The format itself is `../FORMAT.md`. The Rust library makes this file (`tests/vectors.rs`), and its tests fail when the file and the library disagree. A library in another language reads the file and has to arrive at the same bytes.

Every hash and all bytes are written as lower-case hex. A root is also written as text, as it is shown to a person.

## The bytes of a file

No file's bytes are in the manifest. A file is described as parts, and each part is made from a seed and a length:

- block `k` is `SHA-256(seed + k)`, where the seed is its UTF-8 bytes and `k` is 8 bytes, big-endian, counted from 0;
- the blocks are joined, and cut to the length.

A file is its parts, joined. A file with no parts has no bytes.

## What is in it

- **`trees`:** whole trees. Each has a name, the hash algorithm (`hash`, `"sha2-256"` or `"sha3-512"`), the way it was chunked (`chunking`), the record's other extra values (`extra`), and what is on top (`top`): a file as its parts, or a folder as its entries, each with a name, its own extra values if it has any, and a file or folder under it. An extra value is given as text.
  - A library builds the tree from that, and must arrive at the `root`, the `record`, the totals (`size`, `chunks`, `chunk_bytes`, `list_bytes`), every list in `lists` with its hash, size and bytes, and every chunk in `chunk_list` with its hash and length.
  - `lists` and `chunk_list` are in canonical bundle order (preorder depth-first in byte-sorted entry order, each file's unemitted chunks immediately after its list, each unique object once). The bundle itself is given by its length and its SHA-256.
- **`branches`:** parts of the tree named in `tree`, as they are shown. Each gives the file or folder it is a part of (`of`, with `kind`, `alg`, `hash`, `size`), the items shown (`start` up to `end`), and the `frame`. A library makes the same frame, and checks it against `of`. For a file, the branch starts at byte `starts_at_byte`.
- **`names`:** one name of a folder, as it is answered. `found` says whether the folder has the name. Either way the frame proves it.
- **`answers`:** requests (including an unknown request tag answered with `Refusal::NotSupported`), and the frames that the holder of the tree named in `tree` answers with.
- **`connection`:** three of those requests as they are sent on a connection, and everything that comes back.
- **`refused`:** bytes that must be refused. `as` says what they are offered as:
  - `record`, `request`, `frame`: reading them is an error.
  - `file-list`, `folder-list`: reading them under `alg` is an error.
  - `file-list-chunking`: the list reads under `alg`, and does not fit the way of chunking in `chunking`.
  - `file-branch`, `folder-branch`: reading the branch, or checking it against the file or folder in `against`, is an error.
  - `folder-name`: the branch is offered as the answer for `name` in the folder in `against`, and is no answer for it.
  - `root`: `text` is no root.
  - `bundle`: streaming `import` under `root` (with `fixed` opt-in when `chunking` is `fixed-*`) refuses `bytes`.

## Where files are chunked

`../fastcdc-vectors/manifest.json` (`fastcdc-v1`, standard default) and `../fastcdc-256k-vectors/manifest.json` (`fastcdc-256k-v1`, poor-bandwidth backup) hold files that are chunked by content. Each case gives where every chunk ends (`boundaries`), every chunk's SHA-256 (`chunk_sha256`), and the hash of the file (`file_hash`).

- A case of the kind `corpus` is one part, made from its `seed` and `length` as above.
- `zeros` is that many zero bytes.
- `edit` takes the case named in `base`. Where `op` is `insert`, it puts `edit_length` bytes made from `payload_seed` in at `offset`. Where `op` is `delete`, it takes `edit_length` bytes out from `offset` on. A number that is left out is 0. `reused` says, for each of its chunks, whether the base has that chunk too.

## Making them again

When the format changes on purpose:

```sh
SCIONIC_WRITE_VECTORS=1 cargo test --locked --offline --test vectors
```

Then read what changed in the three manifest files (`vectors/manifest.json`, `fastcdc-vectors/manifest.json`, and `fastcdc-256k-vectors/manifest.json`; `fastcdc-vectors` keeps its frozen cut boundaries and rederives file hashes, while the other two are generated). A forged vector is written only once the library has refused it.
