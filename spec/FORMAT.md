# The Scionic tree format (3.0)

This is the format that the Rust, Go and Swift libraries write and check. It says what every hash covers, what a receiver checks, and the bytes of every request, answer, and bundle. The code in `src/` is held to it by the tests, and the three libraries are held to each other by the vectors in `spec/vectors/`, `spec/fastcdc-vectors/`, and `spec/fastcdc-256k-vectors/`.

## In short

- A tree holds a folder of files, or one file, under one Nostr-native Bech32 root (`nsci1...`).
- **One hash algorithm per tree**, named by its 1-byte algorithm code inside the root and record:
  - **`sha2-256`** (code `0x12`, digest length `L = 32`, **standard default**): root text begins `nsci1qyf` (66 characters).
  - **`sha3-512`** (code `0x14`, digest length `L = 64`, **NIST Category 5 post-quantum backup**): root text begins `nsci1qy2` (117 characters).
- Every hash inside a tree — chunks, classic list Merkle leaves and forks, file and folder owner hashes, and the record root — uses that tree's hash function `H` and digest length `L`. The tree structure is identical across algorithms.
- **A chunk** is a range of a file's bytes. Its hash is `H(bytes)` and nothing else.
- **A file** is the list of its chunks, in the file's order. A chunk's number is its place in that list.
- **A folder** is the list of its entries, sorted by name. An entry holds a name, and the file or folder under it.
- **The record** says the tree's hash algorithm, what is on top of the tree, and how much the tree holds. **The root** is `H(record)`.
- A thing's hash covers what the thing is. Its parent's hash covers where it sits. So a file has no name of its own and a chunk has no number of its own, and identical chunks, files and folders have identical hashes wherever they are (within the same hash algorithm).

## Conventions

- Every tree chooses one hash function `H` with algorithm code `alg` (`0x12` for SHA-256, `L = 32`; or `0x14` for SHA3-512, `L = 64`). No other hash algorithm is accepted. Mixing algorithms inside a tree or matching a record against a root of another algorithm is an error.
- Numbers are big-endian, and as wide as the number in brackets says: `size (8)` is eight bytes; `hash (L)` is 32 bytes for SHA-256 or 64 bytes for SHA3-512.
- `+` joins bytes.
- Reading is strict. Bytes that could be written in two ways are read in one way only, and bytes left over at the end are an error.

## A chunk

- A chunk holds 1 byte to 8 MiB (8,388,608 bytes).
- **Its hash:** `H(bytes)`.

## A file

- **An item of a file's list:** `chunk hash (L) + length (4)`, `L + 4` bytes (36 bytes for SHA-256, 68 bytes for SHA3-512). The length is that of the chunk, 1 to 8,388,608.
- **A file's list** is its items one after the other. A file with no bytes has no items, and its list is no bytes.
- **A file's size** is the sum of its chunks' lengths.
- **A file's hash:** `H(0x10 + count (8) + size (8) + list hash (L))`. The count is how many items the list has. The list hash is the top of the list's tree ("The tree of a list").
- A chunk may be listed more than once, in one file or in several. It always has the same length.

## A folder

- **An entry,** an item of a folder's list: `kind (1) + size (8) + hash (L) + name length (2) + name + extra data`.
  - The kind is 1 for a file and 2 for a folder.
  - The size and the hash are those of the file or folder under the name.
- **A name** is 1 to 255 bytes of UTF-8. It holds no `/` and no zero byte, and it is not `.` or `..`.
- **Extra data:** `how many (2)`, then for each value `name length (2) + name + value length (2) + value`.
  - There are 32 values at most.
  - A value's name is 1 to 64 bytes of UTF-8. A value is 0 to 1,024 bytes.
  - The values come in the order of their names' bytes, and no name comes twice.
  - Names starting with `scionic.` are reserved in an entry as they are in the record ("The record and the root"): a builder writes no entry that holds one, and a reader passes over it and loses nothing.
- **A folder's list** is its entries one after the other, in the order of their names' bytes, with no name twice. A folder with no entries has a list of no bytes.
- **A folder's size** is the sum of its entries' sizes. A sum that does not fit in 64 bits is an error.
- **A folder's hash:** `H(0x11 + count (8) + size (8) + list hash (L))`.

A file's extra data, such as its type, sits beside its name in the folder. So the same bytes under two names are one file with one hash.

## The tree of a list

A list's hash is the top of a classic Merkle tree over its items. Every node of the tree has a hash (`L` bytes) and a size (`8` bytes).

- **A leaf of a file's tree:** `H(0x00 + item)`. Its size is the item's length.
- **A leaf of a folder's tree:** `H(0x02 + entry)`. Its size is the entry's size.
- **A fork of a file's tree:** `H(0x01 + left hash (L) + left size (8) + left items (8) + right hash (L) + right size (8) + right items (8))`. The items are how many items of the list are under that side. The fork's size is the sum of the two sizes.
- **A fork of a folder's tree:** the same with `0x03` in place of `0x01`, and at the end the name of the first entry under the right side, as its bytes with no length before them.
- **The shape.** The node over `m` items that start at item `o`, written `node(o, m)`:
  - if `m` is 1, it is the leaf of item `o`;
  - otherwise `k` is the largest power of two that is less than `m`, and it is the fork of `node(o, k)` and `node(o + k, m - k)`.
- **The list hash** of a list of `n` items is the hash of `node(0, n)`. A list of one item has its leaf's hash. An empty list has `L` zero bytes, and a size of 0.
- A list has 2^40 items at most (the bound for list trees and branch proofs). A whole list sent as one length-prefixed frame (`length (4)`) cannot exceed 4,294,967,294 bytes of body: at most 119,304,647 items for a SHA-256 file list or 63,161,283 items for a SHA3-512 file list (and a folder list whose entries carry maximum extra data reaches that frame limit around 122,000 entries).

The first bytes differ for every kind of node, so a leaf is never taken for a fork, nor a file's node for a folder's. A fork covers sizes and counts, so a list of another length never has the same hash. A folder's fork covers a name, so a name has one place in a folder: the one a search for it ends at ("Showing a part").

## The record and the root

- **The record:** `0x20 + alg (1) + kind (1) + size (8) + hash (L) + chunks (8) + chunk bytes (8) + list bytes (8) + extra data`.
  - **`alg`** is the tree's 1-byte algorithm code: `0x12` for SHA-256 (`L = 32`) or `0x14` for SHA3-512 (`L = 64`).
  - The kind, the size and the hash are those of the file or folder on top.
  - **Chunks** is how many different chunks the tree has, each counted once however often it is listed.
  - **Chunk bytes** is how many bytes those chunks hold.
  - **List bytes** is how many bytes the lists of the tree's different files and folders take: `L + 4` for each item of each different file's list, and each entry's length for each different folder's list.
- **The record's extra data must hold `chunking`,** which says how the tree's files were chunked ("Chunking"). A builder may add `timestamp`: when the tree was built, in UTC to the second, as `2026-11-12T10:00:00Z` (a builder convention; readers do not validate its text). Names starting with `scionic.` are reserved for future specification keys: 3.0 builders refuse writing `scionic.*` names, while 3.0 readers pass over unknown `scionic.*` keys. Any other value is the tree author's own.
- **The totals must be possible:** no more chunks than chunk bytes; no more chunk bytes than the size on top, nor than 8 MiB a chunk; at least `L + 4` list bytes a chunk; and with a file on top, list bytes that are a multiple of `L + 4`. A record that fails this is refused before anything else of the tree is taken.
- A record is 35,013 bytes at most for SHA-256 and 35,045 bytes at most for SHA3-512.
- **The root:** `H(record)` (`L` bytes), using the record's `alg`.
- **The root as binary bytes:** `0x01 (version) + alg (1) + root (L)` — 34 bytes for SHA-256, 66 bytes for SHA3-512.
- **The root as text:** canonical lowercase Bech32 (checksum constant `1`, fixed length 66 or 117 characters; same lowercase convention as NIP-19 without BIP-173's 90-character cap) with human-readable prefix `nsci` over the binary root bytes (`0x01 + alg + root`):
  - **SHA-256:** `nsci1qyf...` — 66 characters (`34` payload bytes -> `55` 5-bit data chars + 6-char BCH checksum).
  - **SHA3-512:** `nsci1qy2...` — 117 characters (`66` payload bytes -> `106` 5-bit data chars + 6-char BCH checksum).
  - Reading is strictly canonical: lowercase only, exact HRP `nsci`, valid Bech32 checksum, the trailing 5-to-8 padding bits after the last whole byte (3 for SHA-256, 2 for SHA3-512) are zero, version byte `0x01`, supported `alg` (`0x12` or `0x14`), and exact digest length `L`. No other version, prefix, algorithm code, or spelling is accepted.
  - The BCH checksum is a transcription aid, not content authentication (always authenticate the expected root independently): every substitution of up to 4 characters is guaranteed to be caught in a 66-character SHA-256 root, and every substitution of up to 3 characters is guaranteed to be caught in a 117-character SHA3-512 root (fixed exact lengths reject any insertion or deletion).

## Chunking

A tree's record says how its files were chunked, and every file in the tree is held to it. Chunking is independent of the tree's hash algorithm: the same file cuts at the exact same chunk boundaries under both SHA-256 and SHA3-512.

- **`fastcdc-v1`** (**standard default**) chunks by content for maximum deduplication across the network. Use this profile by default.
  - The constants: `MIN` is 524,288 (512 KiB), `TARGET` is 2,097,152 (2 MiB) and `MAX` is 8,388,608 (8 MiB). The strict mask is `0xFFFFFE0000000000` (top 23 bits) and the loose mask is `0xFFFFE00000000000` (top 19 bits).
  - Every chunk but a file's last holds more than 524,288 bytes and no more than 8,388,608, and the last holds 1 to 8,388,608. A file of `S` bytes has between `ceil(S / 8388608)` and `(S - 1) / 524289 + 1` chunks, rounded down.
- **`fastcdc-256k-v1`** (**backup profile for poor or constrained connections**) uses the exact same FastCDC algorithm and gear table with `MIN` and `TARGET` 8x smaller and `MAX` 4x smaller for transports where downloading 8 MiB chunks risks delay or timeout. Treat this strictly as a backup (just as `sha3-512` is a backup to `sha2-256`): files chunked with `fastcdc-256k-v1` usually cut multi-chunk files differently from `fastcdc-v1`, reducing chunk deduplication (files up to 64 KiB that form a single chunk under both profiles, empty files, and identical tail chunks can still share chunk hashes under the same hash algorithm).
  - The constants: `MIN` is 65,536 (64 KiB), `TARGET` is 262,144 (256 KiB) and `MAX` is 2,097,152 (2 MiB). The strict mask is `0xFFFFF00000000000` (top 20 bits) and the loose mask is `0xFFFF000000000000` (top 16 bits).
  - Every chunk but a file's last holds more than 65,536 bytes and no more than 2,097,152, and the last holds 1 to 2,097,152. A file of `S` bytes has between `ceil(S / 2097152)` and `(S - 1) / 65537 + 1` chunks, rounded down.
- **Shared FastCDC boundary rule (both `fastcdc-v1` and `fastcdc-256k-v1`):**
  - The gear table is fixed across all tree hash algorithms and both profiles, with 256 numbers: `G[i]` is the first 8 bytes, as a big-endian number, of `SHA-256("scionic-fastcdc-v1:gear:" + byte i)`.
  - To cut the next chunk from the `n` bytes that are left:
    1. If `n` is `MIN` or less, the chunk is all of them.
    2. Otherwise `limit` is the lesser of `n` and `MAX`, and `h` starts at 0.
    3. For each `i` from `MIN` up to `limit - 1`: `h` becomes `(h << 1) + G[byte i]`, in 64 bits and with the overflow dropped. If `h` and the mask have no bit in common, the chunk ends after byte `i`. The mask is the strict one while `i` is less than `TARGET`, and the loose one from there on.
    4. If no byte ended the chunk, it is `limit` bytes long.
- **`fixed-<n>`** chunks every `n` bytes, and is for tests. `n` is written in decimal with no leading zero, from 1 to 8388608. Every chunk but a file's last holds exactly `n` bytes, and the last holds 1 to `n`. Receivers accept `fastcdc-v1` and `fastcdc-256k-v1` by default and refuse `fixed-<n>` unless test fixed chunking is explicitly enabled.
- **Unknown `chunking` values fail closed:** a reader that does not know a tree's `chunking` value refuses the record, and with it the tree. A future version that adds a new chunking profile (with chunks up to 8 MiB) gives it a new tag value, and 3.0 readers refuse those trees until upgraded. By contrast, unknown `scionic.*` extra-data keys are passed over by readers and may only carry additional non-structural metadata.
- A file with no bytes has no chunks, under any profile.
- The lengths do not show that a file was chunked where FastCDC would chunk it. A checker that holds a file's bytes can chunk them again, and refuse a file whose list is not the chunker's. With that on, under the same hash algorithm and chunking profile, the same bytes always have the same file hash.
- The steps above are the definition, and a chunker may be faster as long as it cuts at the same bytes. One way: `h` holds no more than the last 64 bytes it took, because every step shifts it one bit and a byte has left it 64 steps later. So several stretches that follow one another can be rolled over side by side, each by its own `h` that starts at 0 and takes the 64 bytes before its stretch first. The Rust library does this with four, and its tests hold the result to the steps above.
- Where a chunk ends decides where the next one begins, so a file is chunked in order. Hashing the chunks needs no order, and can use every core.

`spec/fastcdc-vectors/manifest.json` (`fastcdc-v1`) and `spec/fastcdc-256k-vectors/manifest.json` (`fastcdc-256k-v1`) give, for inputs of several kinds, where each chunk ends and what each chunk and file hashes to under SHA-256.

## Showing a part

A sender can show a part of a list without the rest: some of its items, one after another. It sends those items, and for the rest of the list the nodes that stand for them: the **carried nodes**. The items shown and the carried nodes together are a **branch**. A branch that shows one item is that item's Merkle branch.

**To check a branch** that shows items `a` up to `b` of a list of `n` items, verify that the branch's `alg` matches the target's `alg`, and work out `node(0, n)` by the shape above using `H`, with one more rule that comes first:

- if none of the items of `node(o, m)` is shown, it is the next carried node.

Every carried node must be used, in that order, and none may be left over. The top that comes out must be the list hash that the file's or folder's hash covers, with the same count and the same size.

**In a folder,** a carried node comes with the name of the first entry under it. At each fork, every entry shown on the left must sort before the name of the first entry on the right, and every entry shown on the right strictly after it, except the right half's own first entry, which has that name. The entries a branch shows must themselves be in order, with no name twice.

**One carried node has no name:** the one that begins with the list's first entry. A branch has it when `start` is more than 0, and it is then the first carried node. A fork's hash covers the first name of its right half, and this node is in no right half, so no hash would cover a name for it. It is sent with a name length of 0, and a branch that gives it a name is refused. Every other carried node has a name of 1 to 255 bytes, and a branch that gives one of them no name is refused. So every byte of a branch is covered by the hash the branch is checked against: no two branches show the same thing.

**To answer for one name,** the sender shows the one entry that a search for the name ends at: left of each fork when the name sorts before the fork's name, and right otherwise. The receiver follows the same search as it checks the branch. If the entry shown has the name, that is the entry. If it has another name, the folder has no entry of that name. Either answer is proven, and a folder that was put together out of order cannot show a name at two places.

- **A branch of a file's list:** `alg (1) + count (8) + start (8) + shown (4) + the items shown + carried (2)`, then for each carried node `hash (L) + size (8)`. It shows one item at least.
- **A branch of a folder's list:** `alg (1) + count (8) + start (8) + shown (4) + the entries shown + carried (2)`, then for each carried node `hash (L) + size (8) + name length (2) + name`. The name length is 0 for the carried node that begins the list, and 1 to 255 for every other. The branch of an empty folder has a count of 0, shows nothing and carries nothing.
- A branch carries 80 nodes at most, and what it shows lies inside its list: `start + shown` is no more than `count`.
- The size of everything before what a branch shows is the sum of the sizes of the carried nodes on its left. For a file, that is the byte at which the first item shown starts.

## What a receiver checks

A receiver starts from a root (`nsci1...`) it trusts, which determines the tree's `alg` and `H`. It takes a tree from a peer, from a bundle, or verifies a tree out of its own store (via `verify`) by the same checks:

1. **The record** must hash under `H` to the root, be well formed, declare the same `alg` as the root, and have totals that are possible for that `alg`.
2. **A list** is taken only when a list that is already checked names its hash, or the record does. A folder's list must have the hash and the size its parent gives it, with its entries in order. A file's list must have the hash and the size its parent gives it, and its chunks' lengths and their number must fit the way the tree was chunked.
3. **A chunk** is taken only when a file's list that is already checked names its hash, and only with the length that list gives it.
4. **A chunk listed twice** must have the same length each time. **A file or folder named twice** must have the same size each time.
5. **The totals are a budget.** As lists come in, the different chunks, their bytes and the lists' bytes are counted, and the receiver stops as soon as a count goes over what the record says.
6. **At the end** nothing that is named may be missing, the counts must be exactly those of the record, and no path from the top may pass through more than 128 folders, the top one counted.

- **Parents come first.** A frame never says which hash it belongs under: the receiver works the hash out from the frame's bytes using the root's `alg`. So nothing is kept before it is tied to the root.
- **A list that is named and then fails a check is not kept,** and shows that the tree itself is wrong. The receiver takes nothing more for that tree.
- **What a receiver holds already, it does not ask for:** a chunk, a file or a whole folder, by its hash and algorithm, from whatever tree it came.
- **A file is read whole or not at all.** If a chunk of a stretch is missing, reading it is an error, and never a shorter file.
- **Bytes that a store holds under a hash they do not have are damaged.** A checker names them by that hash. A receiver may remove them and ask for them again, and so mend a tree that was harmed where it is kept.
- **Bytes that do have the hash they are kept under are never removed for what a list says of them.** A list that gives a held chunk another length than it has is wrong, and is refused. Before a receiver removes a chunk whose length does not fit, it hashes the chunk's bytes to tell the two apart.

## Requests

A request starts with one byte that says what is asked, followed by `alg (1)` (`0x12` or `0x14`) and the `L`-byte hash.

| First byte | Then | Asks for |
| --- | --- | --- |
| `0x30` | `alg (1) + root (L)` | a tree's record |
| `0x31` | `alg (1) + folder hash (L)` | a folder's whole list |
| `0x32` | `alg (1) + folder hash (L) + start (8) + count (4)` | a branch of a folder's entries |
| `0x33` | `alg (1) + folder hash (L) + name length (2) + name` | one name of a folder |
| `0x34` | `alg (1) + file hash (L)` | a file's whole list |
| `0x35` | `alg (1) + file hash (L) + start (8) + count (4)` | a branch of a file's list |
| `0x36` | `alg (1) + file hash (L) + offset (8) + length (8)` | the branch of a file's list that holds those bytes |
| `0x37` | `alg (1) + file hash (L) + start (8) + count (4)` | chunks of a file, by their numbers |
| `0x38` | `alg (1) + chunk hash (L)` | one chunk |
| `0x39` | `alg (1) + file hash (L)` | which chunks of a file the peer holds |

A request is 323 bytes at most (`1 + 1 + 64 + 2 + 255`).

## Answers

An answer is one frame. For chunks (`0x37`) it is one frame a chunk, in the file's order, and as many as the peer gives: it may give fewer than were asked for (a responder caps one chunk answer at 256 chunks). A branch answer (`0x32`, `0x35`, `0x36`) may likewise show fewer items than asked, counted from the first item asked for (a responder caps one branch answer at 16,384 items). A frame starts with one byte that says what it is.

| First byte | Then | Is |
| --- | --- | --- |
| `0x20` | the rest of the record | a record. The frame is the record itself. |
| `0x21` | the items | a file's whole list |
| `0x22` | the entries | a folder's whole list |
| `0x23` | a branch | a branch of a file's list |
| `0x24` | a branch | a branch of a folder's list |
| `0x25` | the bytes | a chunk |
| `0x26` | `count (8) + bits` | which chunks a peer holds |
| `0x27` | `why (1)` | a refusal |

- **Which chunks a peer holds** is one bit a chunk, the first chunk in the highest bit of the first byte. Spare bits are zero. It is what the peer says about itself, and nothing proves it.
- **A refusal** says 1 when the peer does not hold what was asked for, 2 when what was asked for lies outside the list or the file, and 3 when the peer does not support the request kind. Nothing more comes after it in that answer. An empty folder's branch request (`0x32`) is answered with an empty branch for any valid `start`, not refusal `2`.
- **Every request has a longest answer,** worked out from what the asker already trusts: a file's list is no longer than the file's size allows, no list is longer than the record leaves room for, a chunk is no longer than the tree's way of chunking allows, and a branch is no longer than the items asked for. A longer frame is refused by its length, before its bytes are read.

## On a connection

- A request is sent as `length (4) + request`.
- An answer is sent as each of its frames as `length (4) + frame`, and then a length of zero.
- Requests are answered one at a time, in the order they come. An asker may send requests ahead of their answers. The 2,048-byte requests-ahead limit is a sender limit for half-duplex askers (which send a batch before reading, requiring sufficient buffering or one request at a time so two ends never wait for each other) and is not enforced by servers; a full-duplex asker with independent concurrent read progress may use a larger bounded window.
- A completely received request of 1 to 323 bytes whose first byte is outside `0x30`..`0x39` is answered with refusal `3` (not supported) and keeps the connection open. A request that is empty, longer than 323 bytes, truncated, has trailing bytes, carries an unknown `alg`, or violates a known request kind's wire rules ends the connection before any store lookup: `0x32`, `0x35`, and `0x37` require `count > 0` and `start < 2^40`; `0x36` requires `length > 0` and `offset + length <= u64::MAX`; and `0x33` requires a valid entry name (1–255 UTF-8 bytes, no `/`, NUL, `.`, or `..`). Validly decoded requests whose range falls outside the target object return refusal `2` and keep the connection open.

## A bundle

A bundle carries a whole tree in one deterministic file that supports **both zero-seek streaming verification on arrival and O(log N) random-access seeking per lookup without unpacking**:

1. **Header (8 bytes):** `SCIONIC` + `0x02`.
2. **Frames (parent-first, each unique object once):** the record (`0x20`, starting at byte offset `8`), followed by every folder list (`0x22`), file list (`0x21`), and chunk (`0x25`), each written as `length (4) + frame`. Canonical writers traverse **preorder depth-first** from the top in byte-sorted folder entry order: a folder list is followed by what its entries name in order; a file list is followed immediately by any of its chunks not yet emitted, in list order; a shared object is emitted on its first discovery and omitted thereafter. Readers accept any parent-first order.
3. **End-of-frames sentinel (4 bytes):** `0x00000000` (`length = 0`).
4. **Index entry count (8 bytes):** `entry_count (8)`, equal to `1 + unique_folders + unique_files + unique_chunks`.
5. **Sorted fixed-width index (`entry_count` entries, sorted strictly ascending by `(kind_byte, digest)`):**
   - `kind_byte (1)`: `0x20` (record), `0x21` (file list), `0x22` (folder list), or `0x25` (chunk)
   - `digest (L)`: the hash that the tree names the thing by, `32` bytes for SHA-256 and `64` bytes for SHA3-512: the root `H(record)` for `0x20`, the file's hash for `0x21`, the folder's hash for `0x22` (`H(0x10 + ...)` and `H(0x11 + ...)`, not the list hash), and the chunk's hash for `0x25`
   - `frame_offset (8)`: byte offset from byte `0` of the bundle to that frame's 4-byte length prefix
   - `frame_len (4)`: frame body length in bytes (excluding the 4-byte length prefix, inclusive of the 1-byte frame kind tag)
   - Entry width is `45` bytes for SHA-256 and `77` bytes for SHA3-512. Entry `0` is always the single record at offset `8`.
6. **Trailer (28 bytes at exact EOF):** `alg (1) + reserved (3, must be 0x000000) + entry_count (8) + index_offset (8) + SCIONIDX (8)`. `index_offset` is the exact byte offset where the first index entry starts (12 bytes after the **start** of the end-of-frames sentinel, i.e. 8 bytes after its end).

A streaming importer verifies every frame parent-first as it arrives without seeking, stops on the `0x00000000` sentinel, verifies tree completeness and totals, then validates the sorted index and 28-byte trailer in O(1) extra memory — verifying count, strict sort order, bounds, exact match between every index entry's `(kind, digest, frame_offset, frame_len)` and the first occurrence of every unique streamed frame (including entry `0`'s exact record length), and exact EOF with no trailing bytes. A random-access reader (`BundleStore`) reads the 28-byte trailer in O(1) seeks, verifies the header, sentinel, and root record, and binary-searches the sorted index on disk in O(log N) seeks per lookup without loading the index into memory or unpacking the bundle; it verifies what it reads and does not scan unnamed frames or frame order (run `verify` through `BundleStore`, or streaming `import`, to check the whole tree).

A frame that nothing in the tree names is an error, and so is a stream that ends before its index and trailer. Importing into a pre-populated store skips writing objects the store already holds (and skips repeated frames after their first occurrence) while still verifying the complete bundle and its index; a refused import may leave valid objects verified before the failure in the store.

## Limits

| What | Limit |
| --- | --- |
| Hash digest | 32 bytes (`sha2-256`) or 64 bytes (`sha3-512`) |
| A chunk | 8,388,608 bytes |
| A list | 2^40 items (single-frame whole-list transfer: <= 4,294,967,294 bytes body) |
| A name | 255 bytes |
| Extra data | 32 values, a name of 64 bytes, a value of 1,024 bytes: 34,946 bytes in all |
| An entry | 35,244 bytes (`sha2-256`), 35,276 bytes (`sha3-512`) |
| A record | 35,013 bytes (`sha2-256`), 35,045 bytes (`sha3-512`) |
| A request | 291 bytes (`sha2-256`), 323 bytes (`sha3-512`) |
| The nodes a branch carries | 80 |
| Folders inside folders | 128, the top one counted |
| Sizes and counts | 64 bits. A sum that does not fit is an error. |

A tree keeps a folder once, however many places the folder has in it. So a tree of a few small lists can stand for more folders than a disk holds: a folder with two names for one folder, a hundred deep. Checking a tree, taking it in and sending it go through each folder once. Whatever goes through a tree place by place needs a limit of its own:

- writing a tree out counts what it would make before it makes anything, and makes a million files and folders at most unless told otherwise;
- a list of what changed between two trees holds a million changes at most unless told otherwise.

## Writing a tree out

A tree can hold a name that one system cannot. Writing out is stricter than holding:

- The place written to must not exist. Every file and folder is created as new, and a folder is written into only when this writing created it. A tree holds no links, so nothing is written outside that place.
- Before anything is written, every list and every chunk must be there, and every name must be one the system can hold as it is. On Windows that leaves out names with `< > : " | ? * \` or a control character, names that end in a dot or a space, and the device names (`CON`, `NUL`, `COM1` and the like, with or without an ending).
- Where two names of one folder land on the same place, as `File` and `file` do on Windows and macOS, the second is refused. So is a name that the system keeps differently from how it was given.
- A name is never changed to make it fit. The error says which name it was.
- A folder that this writing created is held open while it is filled, and what goes into it is made from the folder itself. A link that takes its place meanwhile is not written through.

## Building a tree

- A file is read a part at a time and never held whole, and its hash does not depend on how it was read.
- The record's totals are counted by the checks that a receiver runs, so a tree that is built has passed them.
- A link or a special file is never followed. It is refused, or left out when the builder is told to.
- That holds too for a link that takes a file's or a folder's place while the folder is read. A builder holds each folder open while it reads it, and opens what is in it from the folder itself, so that no path is looked up twice. Where a system has no way to do that, the builder says so.
- An entry holds the bytes of the file that the folder lists under the entry's name, and of no other. Where a system changes a name when it looks a path up, as Windows drops a dot or a space from the end of one, a builder opens the file in a way that takes the name as it is.
- A name that is not UTF-8 is refused.
