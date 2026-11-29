# usenet-bench

A reproducible, product-neutral download benchmark for **Weaver**, **SABnzbd**,
**NZBGet** and **nzbfast**.

It does not guess what a "typical Usenet release" looks like. It generates a
declared matrix of clean and deliberately damaged multi-volume archive
fixtures — RAR, 7z, zip, tar, xz — on pinned RARLAB, 7-Zip, PAR2 and
distribution toolchains, posts them once to a local
[e2e-nntp](https://github.com/scryer-media/e2e-nntp) server behind a
server-side bandwidth shaper, and then runs every client through the same
randomized, sequential plan — one fresh client process or container per run,
output verified independently by BLAKE3 before it is deleted. What comes out is
a per-fixture, per-target result record and a paired statistical summary, not a
single number.

Two lanes use a real Usenet provider instead and are reported apart: the
[real provider lane](#real-provider-lane) times a known post, and the
[download-off](#download-off) runs a corpus of real NZBs through Weaver and
SABnzbd and compares what each delivered.

Everything needed to reproduce a published run is in git: the fixture matrix,
the source-locked toolchains, the NZB creation command, the rendered client
configuration and the result schema. Generated archives, posted articles,
downloaded data and run artifacts are ignored by git and never committed.

For hostile-input testing, see the [adversarial suite](ADVERSARIAL.md): generated
NZB, article, archive and PAR2 attack recipes, a scripted NNTP responder, and
independent security/behavior comparison scoring. Run `go run ./cmd/adversarial
list` for the executable catalog. Generated archives stay outside Git.

## Contents

- [Requirements](#requirements)
- [Quickstart](#quickstart)
- [Repository layout](#repository-layout)
- [The fixture matrix](#the-fixture-matrix)
  - [The 7z lane](#the-7z-lane)
  - [Containers that are not RAR](#containers-that-are-not-rar)
  - [Compression lanes](#compression-lanes)
  - [Checksum sidecars](#checksum-sidecars)
  - [The Blu-ray disc topology](#the-blu-ray-disc-topology)
  - [Repair profiles](#repair-profiles)
  - [Real recovery shapes](#real-recovery-shapes)
  - [Posting order](#posting-order)
  - [Article size](#article-size)
  - [The uuencoded lane](#the-uuencoded-lane)
  - [Pinned 7-Zip writer](#pinned-7-zip-writer)
  - [Pinned distribution writers](#pinned-distribution-writers)
  - [Pinned uuencode oracle](#pinned-uuencode-oracle)
- [Step by step](#step-by-step)
  - [1. Generate fixtures](#1-generate-fixtures)
  - [2. Build the NNTP server image](#2-build-the-nntp-server-image)
  - [3. Start the server and shaper](#3-start-the-server-and-shaper)
  - [4. Post the corpus with Nyuu](#4-post-the-corpus-with-nyuu)
  - [5. Write a plan](#5-write-a-plan)
  - [6. Run the sequential suite](#6-run-the-sequential-suite)
  - [7. Summarize](#7-summarize)
  - [8. Report](#8-report)
- [Driving a whole session](#driving-a-whole-session)
- [Pre-seeded NNTP corpus image](#pre-seeded-nntp-corpus-image)
- [Raw stack: the server side without Docker](#raw-stack-the-server-side-without-docker)
- [Native macOS and Windows lanes](#native-macos-and-windows-lanes)
- [Storage profiles (local vs throttled NFS)](#storage-profiles-local-vs-throttled-nfs)
- [What is measured](#what-is-measured)
- [TLS policy](#tls-policy)
- [Real provider lane](#real-provider-lane)
- [Download-off](#download-off)
- [What this does not claim](#what-this-does-not-claim)

## Requirements

| Requirement | Why |
| --- | --- |
| Go 1.26+ | every tool here is `go run ./cmd/…`; the module depends on `zeebo/blake3` and `klauspost/compress` |
| Docker with Compose v2 | the RARLAB, PAR2, Nyuu, NNTP-server and shaper images, and the Docker client lane. Fixtures and the seeded corpus are always made on a Docker host; measuring on macOS or Windows does not need one (see [Raw stack](#raw-stack-the-server-side-without-docker)) |
| `linux/amd64` emulation on arm64 hosts | the RARLAB and Nyuu images are `linux/amd64` on purpose (see below); Docker Desktop provides it, on plain Linux run `docker run --privileged --rm tonistiigi/binfmt --install amd64` |
| ~25 GiB free disk | a full corpus with the `bluray-disc` fixture; smoke runs need far less |
| Native product installs | only for the optional `macos-native` / `windows-native` lanes |

Every command below is run from this directory. Paths under `/scratch/…` are
placeholders — use any directory outside the repository.

## Quickstart

The Docker-only smoke path, end to end:

```bash
# 1. Two fixtures: one clean RAR5 case and one raw-MKV case for the queue benchmark.
go run ./cmd/fixturegen --fixture rar5-7-store-store-nonsolid-none-incompressible --output /scratch/fixtures
go run ./cmd/fixturegen --direct-mkv --output /scratch/fixtures

# 2. Build the pinned NNTP server image from the published module.
go run ./cmd/nntpbench image build --version v0.1.0 --tag e2e-nntp:local \
  --provenance /scratch/runs/nntp-image-provenance.json

# 3. Bring up server + shaper at a declared link rate; keep the test CA. (A
#    provider-distance round trip is a separate small sweep, see "Fixed round trip".)
openssl rand -hex 24 > /scratch/runs/nntp-password
go run ./cmd/nntpbench server-env --server-link 1gbit --output /scratch/runs/server-1gbit.env
NNTP_BENCH_PASSWORD_FILE=/scratch/runs/nntp-password docker compose -p nntp-bench \
  --env-file /scratch/runs/server-1gbit.env -f configs/server/compose-shaper.example.yml up --build -d
NNTP_BENCH_PASSWORD_FILE=/scratch/runs/nntp-password docker compose -p nntp-bench \
  --env-file /scratch/runs/server-1gbit.env -f configs/server/compose-shaper.example.yml \
  cp nntp:/certs/ca.pem /scratch/runs/nntp-ca.pem

# 4. Post the fixture over the private upstream network (never through the shaper).
go run ./cmd/nntpbench seed --fixture-dir /scratch/fixtures/rar5-7-store-store-nonsolid-none-incompressible \
  --run-id smoke-1 --network nntp-bench_nntp_upstream --nntp-host nntp-upstream \
  --username fixture-user --password-file /scratch/runs/nntp-password

# 5. Plan, 6. run, 7. summarize.
go run ./cmd/nntpbench plan --fixtures rar5-7-store-store-nonsolid-none-incompressible \
  --archive-toolchains vanilla --profile equivalent-throughput --server-link 1gbit --repetitions 20 --seed 1 \
  --targets docker-linux --output /scratch/runs/plan.json
go build -o /scratch/bin/clientadapter ./cmd/clientadapter
cp configs/adapters.example.json /scratch/runs/adapters.json   # set the adapter path + network name
go run ./cmd/nntpbench sequential --plan /scratch/runs/plan.json --adapters /scratch/runs/adapters.json \
  --target docker-linux --fixtures-root /scratch/fixtures --artifacts /scratch/runs/artifacts \
  --nntp-host nntp --shaper-control-url http://127.0.0.1:8080 --tls-ca-file /scratch/runs/nntp-ca.pem \
  --username fixture-user --password-file /scratch/runs/nntp-password
go run ./cmd/nntpbench summarize --artifacts /scratch/runs/artifacts --baseline sabnzbd --candidate weaver
```

Each step is explained below. `go run ./cmd/nntpbench` with no arguments
lists every subcommand; `-h` on any of them prints its options.

## Repository layout

| Path | What it is |
| --- | --- |
| `cmd/fixturegen` | Generates the RAR / 7z / PAR2 / recovery-volume fixtures on the pinned toolchain images |
| `cmd/nntpbench` | The controller: `list`, `size-pilot`, `image build`, `seed`, `seed-image`, `attest`, `import-nzb`, `server-env`, `storage-env`, `plan`, `pin`, `preflight`, `run`, `sequential`, `queue`, `queue-transition`, `chain`, `summarize`, `report`, `verify-output`, `delete-output`, `downloadoff`, `downloadoff-report` |
| `cmd/clientadapter` | Docker lane: starts one fresh, digest-pinned client container per run and drives its public API |
| `cmd/nativeadapter` | macOS / Windows lane: launches one fresh native client process per run |
| `cmd/nntpshaper` | Transparent TCP proxy that meters the server's egress under an exclusive run lease |
| `configs/adapters*.example.json` | Digest-pinned client catalogs for the Docker, macOS and Windows lanes — copy, then edit |
| `configs/clients/baseline.json` | The cross-client configuration baseline every rendered config is derived from |
| `configs/server/compose-shaper.example.yml` | The server + shaper topology |
| `configs/server/compose-nfs.example.yml` | The throttled NFS export used by the `nfs-*` storage profiles |
| `configs/server/compose-seeded.example.yml` | Overlay that starts the NNTP server from a pre-seeded corpus image |
| `configs/chains/*.example.json` | Whole-session descriptions: `latency-series` on the Docker stack, `raw-native` on the raw one; `breadth` and `breadth-native` hold the on-request `B3-breadth-rtt10` phase for each stack; `real-usenet` is the [real provider lane](#real-provider-lane) |
| `docker/` | Dockerfiles for the pinned RARLAB writers, the official 7-Zip build, the GNU / Info-ZIP distribution writers, the UUDeview encoder and decoder, `par2cmdline-turbo`, the pinned rarpar release that writes PAR3, the official PAR3 reference `par3cmdline` for the embedded lane, Nyuu, the shaper and the throttled NFS server |
| `fixtures/matrix.json`, `fixtures/corpus.json` | The declared fixture matrix and corpus description |
| `internal/` | The Go packages behind the commands |

## The fixture matrix

Every set in `fixtures/matrix.json` declares a `class`, and the class travels
from the matrix through each fixture's manifest into every run artifact and the
summary:

| Class | What it stands for | Sets |
| --- | --- | --- |
| `headline` | The common shape of a real post: a stored (`-m0`), multi-volume RAR of already-compressed media. One clean set per source-locked RARLAB writer era (3.93, 4.20, 5.00, 6.24, 7.23), each posted clear, with encrypted headers (`-hp`) and with data-only encryption (`-p`), because most real posts are not encrypted and the encrypted forms are measured beside the clear one, never instead of it. PAR2 repair is part of the common case too, in the shapes real posts carry: each headline PAR2 set copies one observed post from the PAR2 census of 2026-10-13 (payload size, slice size, recovery block count and article size; see [Real recovery shapes](#real-recovery-shapes)). Four are a single bare media file, which is what 92 % of that census is, and the stored RAR form from the 4.20, 5.00 and 7.23 writers copies the median RAR post in the same three forms. They are damaged by articles the server refuses (`par2-articles-light`, `par2-articles-heavy`) or, for the RAR sets, by an interior volume listed in the NZB but never posted (`par2-heavy-withheld`). | 12 sets, 41 fixtures |
| `breadth` | Shapes a client meets less often and must still handle: a four-movie stored set with RAR5 quick-open records, the official 7-Zip 7z container, a stored Blu-ray-shaped topology in scattered NZB order, a twelve-file bare media post under one PAR2 set, PAR2 over 7z, RAR recovery volumes, RAR recovery records, ten nested-container posts two to five containers deep, the container families that are not RAR (`.tar`, `.tar.gz`, `.tar.xz`, a bare `.xz`, Info-ZIP and 7-Zip zips including a spanned set, ZipCrypto and AES, zip64 and a zip written into a pipe), the 7z codec family (LZMA, LZMA2 solid and non-solid, PPMd, BZip2, data- and header-encrypted), RAR4 and RAR5 compression, `.sfv` sidecars, a raw media file posted with no container at all, one uuencoded post, six PAR3 repair lanes, and paired PAR2 and PAR3 lanes over scattered article loss. | 52 sets, 59 fixtures |

The summarizer pools per-fixture results only within a class (see
[Summarize](#7-summarize)); the headline aggregate is the figure for the common
case and the breadth aggregate is the compatibility figure. Fixture counts
inside a class are coverage choices, not a model of what is posted to Usenet:
the corpus does not claim a population distribution, and that is why the two
classes are never pooled with each other. Every fixture posts at least 100 MiB
of archive; the
generator refuses to write a smaller one and the controller refuses to run it,
because a smaller download finishes inside the clients' start-up and settle
time and the comparison would measure process launch rather than the
pipeline. Ordinary incompressible cases contain one 150 MiB synthetic video
file split into 32 MiB archive volumes; the repair sets that declare a real
post's size instead are listed under [Real recovery shapes](#real-recovery-shapes)
(the withheld-volume sets post one
volume fewer than they list, which is what the floor's headroom is for); the
multi-input cases contain four 40 MiB videos. Compressible cases contain one
270 MiB raw-video file carrying
four bits of deterministic per-sample noise (recorded in the manifest as
`sample_noise_bits`), which the pinned writers compress to roughly 62 %
(LZMA2) to 70 % (RAR -m5) of its size — so the compression lanes still
compress, and the archive still clears the floor. The floor is enforced on the
posted bytes, so a repair fixture's PAR2 volumes count and its withheld
volume does not.

A set may declare `bytes_per_file` when the class default would not clear the
floor after its writer has run. The compression lanes do: one 224 MiB member,
or four 56 MiB ones where the set is multi-input, so even the strongest of the
pinned codecs still posts well over 100 MiB. The declared size scales with
`--bytes-per-file`, so a reduced smoke run shrinks those lanes in proportion
instead of ignoring the flag. Every manifest records `compression` with the
payload bytes, the archive bytes and the ratio between them, so what a lane
actually compressed to is a fact in the artifact rather than a claim here.
Together they cover the RARLAB writer eras and their archive families across:

| Axis | Values |
| --- | --- |
| Writer era | RAR 3.93, 4.20, 5.00, 6.24, 7.23 and 7-Zip 26.02 (official upstream Linux releases, SHA-256 verified in the image build) |
| Archive format | legacy RAR4 (3.93 / 4.20 writers), RAR5 (5.00 / 6.24 / 7.23 writers, explicit `-ma5`), 7z (official 7-Zip build), `tar`, `xz`, `zip`, or `media` — the payload posted with no container around it |
| Compression | `store`, `normal` and `best` for RAR (`-m0`, `-m3`, `-m5`, solid where declared, RAR5 quick-open disabled except on the `rar5-7-quickopen` set, which keeps a quick-open record for every header); `gzip`, `xz`, `deflate`, `lzma`, `lzma2`, `ppmd` and `bzip2` for the containers that offer them |
| Solidity | non-solid, solid (RAR and 7z only; tar, zip and xz compress each member, or the whole stream, without a solid mode) |
| Encryption | none, data encryption, encrypted headers (headers only where the container has them: RAR and 7z) |
| Input data | incompressible, moderately compressible |
| Encoding | `yenc` everywhere except the one `uuencode` lane |
| Sidecar | none, or an `.sfv` checksum list posted beside the archive |
| ZIP structure | classic, or one of the three [zip64 and streamed](#zip64-and-streamed-zips) shapes: `zip64-forced`, `zip64-large`, `streamed` |

Format, compression, solidity, encryption and ZIP structure are validated
against each other when the matrix loads, not when the writer runs: a solid
tar, a header-encrypted zip, a `-mc` text-compression flag outside RAR4, PPMd
in RAR5, an `.xz` split into volumes, a `zip_structure` on a container that has
no ZIP records at all, a streamed zip that also asks to be split, or a
container whose pinned `archive_writer` is unnamed are all authoring mistakes,
and each is refused by name with the reason.

That yields 16 clean stored RAR fixtures: the 15 headline lanes (five writer
eras, each clear, header-encrypted and data-encrypted) and the four-movie
quick-open set. Every *headline* RAR lane is stored, because already-compressed
media is not recompressed in the wild and a compressed headline lane would
weight the common-case figure with a shape nobody posts; the compressed RAR
lanes are breadth and are never pooled with it (see
[Compression lanes](#compression-lanes)). `writer_era` is deliberately separate
from `archive_format`: RAR 6 and 7 are writer releases, not new on-disk
formats.

### The 7z lane

`archive_format` also takes `7z`, written by the official 7-Zip console build
(see [Pinned 7-Zip writer](#pinned-7-zip-writer)). A set that uses it names the
writer with `archive_writer`; `generator_toolchain` still names the RARLAB
image, which supplies the FFmpeg payload renderer for every lane. Two clean
stored 7z fixtures (clear, and with encrypted headers), one 7z repair fixture
and seven compressed ones are in the corpus, all breadth:

| Axis | 7z values |
| --- | --- |
| Compression | store (`-mx0 -m0=Copy`), the writer's own default (`-mx5`), `-mx9`, or a named member codec: `lzma`, `lzma2`, `ppmd`, `bzip2` (each `-mx5` with `-m0=<codec>`, so the lane exercises that decoder and not whatever a later 7-Zip release would pick) |
| Solidity | `-ms=off` / `-ms=on` |
| Encryption | none, data (`-p`), encrypted headers (`-p` with `-mhe=on`) |
| Volumes | `-v<volume_size>`, so members are `fixture.7z.001`, `.002`, … |

The codec lanes exist because "7z" is not one decoder. LZMA, LZMA2, PPMd and
BZip2 are four independent implementations behind one container, and a client
that ships its own 7z reader can support some and not others; a corpus with
only the default codec would report that as full 7z support. Both encrypted
LZMA2 lanes are multi-volume, so the encrypted header has to be read from the
first volume before the rest of the set means anything.

`rar-recovery-volume-*` is rejected at matrix validation for a 7z set: RAR
recovery volumes are a RAR container feature, and pairing them with 7z is an
authoring mistake, not a generation-time surprise. PAR2 works over a 7z volume
set exactly as it does over a RAR one.

Verification differs by lane because the writers differ. RAR fixtures are
tested with RARLAB's own `rar t`. 7z fixtures are *extracted* with the pinned
`7zz` and every extracted member is checked against the payload's BLAKE3
digest, because 7-Zip's own test does not prove the extracted bytes match the
oracle.

### Containers that are not RAR

`archive_format` also takes `tar`, `xz`, `zip` and `media`. They are all
breadth, and none of them changes the headline figure.

| Format | What is posted | Writer |
| --- | --- | --- |
| `tar` | `fixture.tar`, `fixture.tar.gz`, `fixture.tar.xz`; single-member and four-member | GNU `tar` with `--gzip` / `--xz` |
| `xz` | a bare `fixture.mkv.xz` — one compressed stream with no container around it | `xz -9 --threads=1` |
| `zip` | Info-ZIP stored, Info-ZIP deflated, an Info-ZIP spanned set (`fixture.z01`, `.z02`, `.z03`, `fixture.zip`), an Info-ZIP ZipCrypto zip, a 7-Zip deflated zip, a 7-Zip AES-256 zip, and the three [zip64 and streamed](#zip64-and-streamed-zips) shapes | Info-ZIP `zip`, or `7zz -tzip` where the set names it |
| `media` | the payload file itself, posted with no archive at all | none — the bytes are the payload |

The two zip writers are both there on purpose. Info-ZIP implements only the
original ZipCrypto stream cipher, which is what almost every encrypted zip in
the wild carries; 7-Zip's ZIP writer is where AES-256 zips come from. They are
different code paths in every reader, so the manifest labels each lane's
`encryption` and the set id says which writer produced it
(`zip-zipcrypto-…` against `zip-7zip-aes-…`) rather than leaving "encrypted
zip" to mean two different things.

#### Zip64 and streamed zips

Zip64 is a second parser inside every ZIP reader, not a bigger version of the
first one. Past 4 GiB — or when a writer is told to use it regardless — the
32-bit size, offset and entry-count fields hold `0xFFFFFFFF` and the real
numbers move into a zip64 extra field on each entry, a zip64
end-of-central-directory record and a locator that points at it. A reader that
never learned those structures does not read a smaller amount of the archive;
it fails to find the central directory at all. The stored, deflated, spanned
and encrypted lanes above are all classic zips, so none of them reaches that
code.

Two breadth lanes do, one for each of the two ways a real zip64 archive comes
about, and a third covers the other structure a classic zip lane never reaches:

| Fixture | Shape | Writer |
| --- | --- | --- |
| `zip-zip64-forced-…` | the zip64 structures over an ordinary 150 MiB payload: the records and extra fields are there although nothing in the archive needs 64 bits | Info-ZIP `zip -fz` |
| `zip-zip64-large-…` | a genuine zip64 archive holding one member of 5 GiB, where the 32-bit fields really cannot hold the sizes and the local header offset | `7zz -tzip`, which switches to zip64 on its own past 4 GiB |
| `zip-streamed-…` | two 75 MiB members in a zip the writer produced into a pipe, so every member carries general purpose bit 3 and a trailing data descriptor instead of sizes in its local header | Info-ZIP `zip` writing to standard output |

Structure-forced and size-forced are not the same test. The forced lane proves
a reader handles the zip64 records themselves, at a size where a reader that
quietly ignored them would still find everything it needed; a client can pass
the classic lanes and fail this one on parsing alone. The large lane proves the
reader's own arithmetic: a size field read as 32 bits, an offset truncated past
4 GiB, or a member length held in an `int` fails here and nowhere else. Between
them the two pinned writers are both covered, which matters because they
produce visibly different archives — 7-Zip adds an NTFS timestamp extra field
beside the zip64 one, and puts only the fields it needs into it.

The streamed lane is the third parser path. A writer that cannot seek back into
its own output leaves the sizes and CRC out of the local header, sets bit 3,
and writes them after the member data instead. A reader that trusts the local
header rather than the central directory gets zeros.

That lane is deliberately not a zip64 one, and the reason is a property of the
pinned writer rather than a choice: Info-ZIP `zip -fz` writing into a pipe
emits an end-of-central-directory record whose central directory offset is
`0xFFFFFFFF` and then never writes the zip64 record that field points at.
Neither pinned reader can open the result — `unzip` calls it an invalid zip
file with overlapped components and refuses, `7zz` reports a headers error —
and `zip -A`, `zip -FF` and a seekable temporary directory do not repair it.
7-Zip cannot write a zip into a pipe at all. So a well-formed streamed zip64
archive is not something either pinned writer produces, and rather than post an
archive no reader can open, the lane posts a well-formed streamed zip and the
zip64 structures are covered by the other two. The generator refuses the
malformed shape by name if a writer ever produces it.

Every zip fixture is parsed back off disk by the harness's own central
directory reader before it is accepted, and what that reader found is recorded
in the manifest under `zip_structure` — `zip64`, `zip64_eocd_record`,
`zip64_eocd_locator`, `zip64_extra_field_entries`, `data_descriptor_entries`
and `largest_member_bytes`. The manifest field is set from the archive, never
from the switch the writer was given, and a lane whose declared structure is
missing from its own bytes is refused rather than written: a `-fz` that stopped
being honoured, or a large lane shrunk below 4 GiB by
`--zip64-large-file-bytes`, would otherwise post as an ordinary zip under a
zip64 id and report zip64 support for a client that had never been asked for
any. All three lanes are read back with **both** pinned readers,
7-Zip and Info-ZIP `unzip`, with every member checked against the payload's
BLAKE3 digest; the 5 GiB member is streamed through each reader rather than
extracted twice onto disk.

Weaver extracts zip after the download completes, not in-stream — the
in-stream direct-store path is RAR-only — so these lanes measure the download
and a post-download extraction, and none of them is a claim about in-stream
zip handling. Nothing about a client's zip64 or data-descriptor support is
assumed: a client that cannot open one of these archives produces no payload,
fails output verification, and is recorded as a DNF with the fixture named,
the same as any other lane it cannot finish.

The simplest nested lane, `rar5-7-tarxz-…`, writes a `.tar.xz` and then stores
it in a multi-volume RAR5 set, which is how a large source tree is actually
posted. The manifest records the inner container under `inner_archive`, and
the expected output is the media payload, so a client that stops after
unpacking the RAR has not finished the fixture.

Ten more lanes nest deeper, to load a client's unpack graph. Each declares a `nested` chain, innermost container
first, layers separated by `>`; a layer is
`format:compression[:volume][*archives][+par2]`, and the posted RAR5 set is the
outermost container on top of the chain.

Two containers deep (`nested-2deep-*`):

| Set | Containers | Chain, innermost first | Payload files | Posted set |
| --- | --- | --- | --- | --- |
| `nested-2deep-01` | 2 | `rar5:store:15m` | 1 | stored |
| `nested-2deep-02` | 2 | `7z:normal` | 1 | stored |

Three containers deep (`nested-3deep-*`):

| Set | Containers | Chain, innermost first | Payload files | Posted set |
| --- | --- | --- | --- | --- |
| `nested-3deep-01` | 3 | `7z:normal > zip:store` | 1 | stored |
| `nested-3deep-02` | 3 | `rar5:store:15m > rar5:store:20m` | 1 | stored |

Five containers deep (`nested-5deep-*`):

| Set | Containers | Chain, innermost first | Payload files | Posted set |
| --- | --- | --- | --- | --- |
| `nested-5deep-01` | 5 | `tar:xz > zip:store > 7z:store > rar5:normal` | 1 | stored |
| `nested-5deep-02` | 5 | `rar5:store:10m > rar5:store:15m > rar5:store:20m > rar5:store:25m` | 1 | stored |

Broad: sibling archives at one or more levels (`nested-broad-*`):

| Set | Containers | Chain, innermost first | Payload files | Posted set |
| --- | --- | --- | --- | --- |
| `nested-broad-01` | 2 | `rar5:store*8` | 8 | stored |
| `nested-broad-02` | 3 | `zip:deflate*6 > 7z:store*3` | 12 | stored |

Stored and compressed layers alternating, so a reader switches between copying members out and decoding them (`nested-chase-*`):

| Set | Containers | Chain, innermost first | Payload files | Posted set |
| --- | --- | --- | --- | --- |
| `nested-chase-01` | 4 | `zip:deflate > rar5:store:20m > 7z:normal` | 1 | stored |

Repair inside the nesting: an inner PAR2 set with one damaged file, reachable only after the unpack above it (`nested-repair-*`):

| Set | Containers | Chain, innermost first | Payload files | Posted set |
| --- | --- | --- | --- | --- |
| `nested-repair-01` | 2 | `rar5:store:15m+par2` | 1 | stored, par2-articles-light |

All ten carry the median RAR post's payload size and 30 MiB volumes, but the
nesting itself is not a census shape: the census reads NZBs and PAR2 packets
and cannot see inside a volume. They are stress shapes. The expected output is
the media payload, so a client that stops at any inner container has not
finished, and no client is excluded from them. The generator proves each chain
from the posted bytes: it extracts the outer set, then repairs and extracts
every layer with that layer's pinned reader, and checks the payload digests. A
nested layer's PAR2 files are recorded in the manifest and may be retained in
a client's output like any other recovery material.

`tar --create` occasionally exits 1 with `file changed as we read it` when the
payload was written to a bind-mounted directory moments earlier. The generator
tolerates that exit only when every line of tar's output is that warning.
Nothing rests on tar's own verdict: the tarball is immediately extracted with
the pinned reader and every member is checked against the payload's BLAKE3
digest before the fixture is accepted.

Verification is by lane, always against the payload oracle and never against
the writer's own opinion of its output. Tar sets are extracted with GNU `tar`
and every member hashed. The `xz` lane is decompressed to a pipe and hashed as
it streams, so a 224 MiB lane never needs a second copy on disk. Plain zips are
read back with Info-ZIP `unzip`, and the zip64 and streamed lanes with both
pinned readers. Spanned and AES zips are read back with the pinned 7-Zip: Info-ZIP's own `zip -s-` rejoin silently truncates a set of three
or more parts and prompts for each disk, which cannot run unattended, while
7-Zip opens the `.z01`/`.zip` set natively. The `media` lanes are hashed
directly. The `rar5-7-tarxz` lane is unpacked twice, outer then inner; the
`nested-*` lanes are unpacked once per container.

No client gets a fixture-specific fast path for any of this. The expected
output of every lane is the media payload, and a client that cannot reach it
is a DNF that the summarizer counts, with the format named. That is a real
result: in the pinned images NZBGet exposes only `UnrarCmd` and `SevenZipCmd`,
so it has no configured reader for a `.tar.gz`, a bare `.xz` or a zip, and the
tar, xz and zip lanes are expected to DNF for it. nzbfast reads RAR, 7z and
zip but not gzip or xz, so the `.tar.gz`, `.tar.xz` and bare `.xz` lanes DNF
for it too, as does the RAR that holds a `.tar.xz`: it unpacks the RAR and
stops at the compressed tar inside. It decodes yEnc only, so the uuencoded
lane DNFs on every article, and it unpacks the spanned zip but leaves a `.z01`
volume behind, which output verification does not admit. `--exclude-client` is
not used for any of them, because the point of a breadth lane is to record what
a client does with a shape it was not built for.

### Compression lanes

RAR compression is present in the matrix, in breadth only:

| Fixture | What it exercises |
| --- | --- |
| `rar4-420-normal-…` | RAR4 at the writer's own default, `-m3`, dictionary left at the level's default |
| `rar4-420-best-ppmd-…` | RAR4 `-m5 -md4096` with `-mc+t`, which forces the PPMd text model on for every member instead of leaving it to the writer's heuristic |
| `rar4-420-best-solid-…` | RAR4 `-m5` solid over four members |
| `rar5-7-normal-…` | RAR5 `-m3` from the 7.23 writer |
| `rar5-7-best-…` (solid and non-solid) | RAR5 `-m5 -md256m` over four members |

`normal` and `best` are RAR's own names for `-m3` and `-m5`, and the matrix
uses them that way. PPMd is RAR4-only: RAR5 dropped it, so "RAR PPMd" cannot
mean a RAR5 lane and the matrix refuses `text_compression` outside RAR4 rather
than quietly writing something else.

The RAR5 dictionary is a deliberate stop short of the maximum. The pinned 7.23
writer accepts `-md1g`, but it sizes the recorded dictionary to the data — a
280 MiB member written with `-md1g` records `-md=512m` — and every extractor
then has to allocate that much to open the archive. A lane that makes a client
reserve half a gigabyte measures the host's memory, not its pipeline, so these
lanes stop at `-md256m`, which is also the largest dictionary in common use for
released RAR5 sets. The flag is in the manifest, so a run under a different
dictionary is a different fixture rather than a silent change.

Compressed fixtures are verified exactly as stored ones are: extracted with the
pinned reader for the format, every member checked against the payload's
BLAKE3 digest, and the manifest's `compression` block recording the payload
bytes, the archive bytes and the ratio.

### Checksum sidecars

Two fixtures post an `.sfv` beside their data: `rar5-7-store-sfv-…` puts one
next to a stored multi-volume RAR set, and `media-sfv-…` puts one next to a
raw media file with no archive at all. An SFV is a CRC32 list, and clients
treat it as anything from a verification step to a stray file to delete.

The list is written by the harness rather than by `cksfv`, because `cksfv`
stamps its own version and the current time into the file's comment header and
a fixture has to be byte-identical when it is regenerated. The pinned `cksfv`
is still the oracle: the generated list is checked with `cksfv -q -f` against
the posted files before the fixture is accepted, and the manifest records the
sidecar under `sidecars` with the toolchain that verified it. The `.sfv` is
posted with the archive and is not part of the expected output, so a client
that deletes it after checking it and a client that keeps it are both correct.

### The Blu-ray disc topology

One `bluray-disc` fixture exercises a disc-shaped topology in stored,
non-solid RAR5: a 5 GiB `BDMV/STREAM/00000.m2ts`, eight 96 MiB menu/extra
streams, four small menu streams and 508 tiny metadata members, split into
50 MiB volumes and posted in `scattered` NZB order. It is stored because disc
dumps are posted stored; the topology — one huge member beside hundreds of tiny
ones, arriving out of order — is what it measures.

`--bluray-large-file-bytes`, `--bluray-medium-file-bytes`,
`--bluray-medium-file-count`, `--bluray-small-file-count` and
`--bluray-small-file-bytes` scale it down for smoke runs without changing what
it represents. The small-file numbering runs `BDMV/` first and `CERTIFICATE/`
last, so a reduced `--bluray-small-file-count` writes a `BDMV`-only disc and
the archiver is handed only the roots that exist. It is synthetic; it is not a
Blu-ray image and not a claim about typical posts.

### Repair profiles

Six repair sets add deterministic damage without duplicating the clean
cases. Three are headline: PAR2 over the stored RAR from the 4.20, 5.00 and
7.23 writers, each posted clear, with encrypted headers and with data
encryption, under light damage and with the volume withheld, because a repair
is part of what a real post costs. The other three are breadth: RAR4 and RAR5
recovery volumes, and 7z PAR2 light. `par2-heavy` stays defined for a set
that wants the volume missing from the NZB itself; the checked-in matrix uses
the withheld form, which is what an incomplete post looks like on a server:

| Profile | Posted repair material | Deliberate fault |
| --- | --- | --- |
| `par2-light` | PAR2 at 10 % redundancy | 128 deterministic byte flips in one non-leading volume |
| `par2-heavy` | PAR2 at 35 % redundancy | one complete non-leading volume absent from the NZB |
| `par2-heavy-withheld` | PAR2 at 35 % redundancy, or the set's `recovery_shape` | one non-leading volume listed in the NZB but never posted |
| `par2-articles-light` | PAR2 in the set's `recovery_shape` | whole articles, spread evenly, listed but never posted: as many as damage at most five slices |
| `par2-articles-heavy` | PAR2 in the set's `recovery_shape` | whole articles, spread evenly, listed but never posted: as many as damage at most nine tenths of the recovery blocks |
| `rar-recovery-volume-light` | one RAR recovery volume, or the borrowed PAR2 shape's redundancy in whole volumes | as many non-leading volumes absent as recovery volumes posted |
| `rar-recovery-volume-heavy` | twice the light count | as many non-leading volumes absent as recovery volumes posted |
| `rar-recovery-record-light` | a recovery record inside every RAR volume, sized to the borrowed PAR2 shape's redundancy | the articles the light PAR2 lane of the same shape loses |
| `par3-light` | PAR3 (FFT Reed-Solomon) at 10 % redundancy in 1 MiB blocks, or the set's `recovery_shape` | 128 deterministic byte flips in one non-leading file |
| `par3-heavy-withheld` | PAR3 (FFT Reed-Solomon) at 35 % redundancy in 1 MiB blocks, or the set's `recovery_shape` | one non-leading file listed in the NZB but never posted |
| `par3-fft-heavy-withheld` | PAR3 (FFT Reed-Solomon) at 35 % redundancy in 1 MiB blocks, or the set's `recovery_shape` | one non-leading file withheld and 128 byte flips in another |
| `par3-articles-light` | PAR3 (FFT Reed-Solomon) in the set's `recovery_shape` | the same articles as `par2-articles-light` over the same shape |
| `par3-fft-articles-heavy` | PAR3 (FFT Reed-Solomon) in the set's `recovery_shape` | the same articles as `par2-articles-heavy` over the same shape |
| `par3-inside-light` | PAR3 packets embedded in the zip or 7z itself by the `par3cmdline` reference at 10 % redundancy, in the code that tool picks | 128 byte flips at each of three quarter points of the member data |
| `par2-scattered-light` | PAR2 at 5 % redundancy, one 750 KiB block per article | 1 % of the articles, spread evenly, listed in the NZB but never posted |
| `par2-scattered-heavy` | PAR2 at 10 % redundancy, one 750 KiB block per article | 7 % of the articles, spread evenly, listed but never posted |
| `par3-fft-scattered-light` | PAR3 (FFT Reed-Solomon) at 5 % redundancy, one 750 KiB block per article | the same articles as `par2-scattered-light` |
| `par3-fft-scattered-heavy` | PAR3 (FFT Reed-Solomon) at 10 % redundancy, one 750 KiB block per article | the same articles as `par2-scattered-heavy` |
| `par3-fft-past-par2-cap` | PAR3 (FFT Reed-Solomon, two interleaved cohorts) at 10 % redundancy, one 750 KiB block per article, over a post with more articles than PAR2's 32,768-block limit | 7 % of the articles, spread evenly, listed but never posted |

### Real recovery shapes

A set that declares `recovery_shape` writes its PAR2 or PAR3 with that slice
size and that many recovery blocks (`par2 create -s -c`, `par3 create -s -c`)
instead of the fixed 1 MiB slices and a percentage. Every shape in the matrix is one observed post: the post
nearest the median size of its group in the PAR2 census of 2026-10-13 (546
posts, 476 with parsed PAR2). No release name is recorded, only the numbers.

| Set | Payload | Slice bytes | Source slices | Recovery blocks | Article bytes | Share of the census |
| --- | --- | --- | --- | --- | --- | --- |
| `repair-media-par2-coarse` | one file, 5,286,313,396 bytes | 2,643,160 | 2000 | 40 (2 %) | 716800 | 155 posts |
| `repair-media-par2-4m` | one file, 1,449,401,321 bytes | 4,194,304 | 346 | 35 (10 %) | 640000 | 149 posts |
| `repair-media-par2-10m` | one file, 1,844,447,449 bytes | 10,000,000 | 185 | 37 (20 %) | 716800 | 96 posts |
| `repair-media-par2-fine` | one file, 738,132,446 bytes | 369,024 | 2001 | 192 (9.6 %) | 768000 | 39 posts |
| `repair-media-par2-batch` | twelve files, 17.4 GB | 4,480,000 | 3893 | 390 (10 %) | 640000 | 39 posts |
| `repair-rar*-store-par2` | thirteen 30 MiB RAR volumes, 391 MB | 195,596 | 2000 | 167 (8.4 %) | 716800 | the median RAR post |

What the shapes do not copy: the payload is rendered video of about the stated
size, so the source slice count lands within a few of the real one; all PAR2
is written by par2cmdline-turbo, whatever tool wrote the original, and the
recovery files are sized the way that tool sizes them; and the amount of
damage is not measured. The census recorded what posters wrote, not what
servers later lost, so `par2-articles-light` and `par2-articles-heavy` are a
small repair and a near-capacity repair, not loss rates.

The lost articles are whole articles of the set's own article size, so an
article-loss fixture can only be seeded at that size; a seed at any other is
refused.

The census holds no PAR3 post, no 7z or zip post and no RAR recovery volume,
so those lanes borrow the real PAR2 shapes rather than keep invented ones:

| Set | Borrowed shape | What is copied |
| --- | --- | --- |
| `repair-rar5-7-store-par3`, `-par3-headers` | `repair-rar*-store-par2` | payload, 30 MiB volumes, block size, recovery block count, article size |
| `repair-media-par3-fft` | `repair-media-par2-4m` | payload, block size, recovery block count, article size |
| `repair-media-par3-fft-batch` | `repair-media-par2-batch` | twelve files, block size, recovery block count |
| `repair-sevenzip-store-par2` | `repair-rar*-store-par2` | payload, 30 MiB volumes, slice size, recovery block count, article size |
| `repair-rar4-store-recovery`, `repair-rar5-store-recovery` | `repair-rar*-store-par2` | payload, 30 MiB volumes and redundancy: that post's 8.4 % of PAR2 over thirteen volumes rounds to one recovery volume (7.7 %) for light; heavy is twice that, two (15 %), inside the 23 % the census never exceeds |
| `repair-rar4-store-rr`, `repair-rar5-store-rr` | `repair-rar*-store-par2` | payload, 30 MiB volumes, article size and redundancy: that post's 8.4 % of PAR2 becomes an 8 % recovery record (`-rr8p`) in every volume, and the lane loses the same articles as the light PAR2 lane |

A PAR3 article-loss lane and the PAR2 lane of the same shape and severity lose
articles at the same positions, so the pair differs only in the parity format.
No post in the census carries a `.rev` file (0 of 546), and RAR recovery
records live inside the volumes, where a census of NZBs and PAR2 packets
cannot see them. So the census has no figure for either RAR recovery kind, and
both borrow the median RAR post's PAR2 shape: the recovery-volume count and
the recovery-record percentage are computed from its recovery blocks over its
slices, never picked for the fixture. The recovery-record lanes run in the
700k phases with SABnzbd, NZBGet and nzbfast excluded as expected did-not-finish; that
exclusion is an expectation, not a measured run.
The scattered and past-cap lanes stay synthetic on purpose: one block per
article was seen in 4 of 476 posts and no post exceeds PAR2's block limit, so
they measure a regime PAR3 was designed for, not a post that exists today.

`par2-heavy` and `par2-heavy-withheld` describe the same missing data from two
different client viewpoints. Under `par2-heavy` the NZB never mentions the
volume, so the client knows from the start that it must repair. Under
`par2-heavy-withheld` the NZB lists the volume with article identifiers that
were never posted, so the client requests every article and is refused — which
is what an incomplete post looks like on a real server. The withheld volume's
bytes stay on disk in the fixture so the repair target is still auditable; the
manifest records them under `withheld_files` and the fault as
`kind: "withheld-volume"`.

Six PAR3 lanes, all breadth, cover the PAR3 flows a downloader meets first
rather than the whole specification: `par3-articles-light` and
`par3-heavy-withheld` over the stored RAR5 7.23 set, the withheld lane again
over encrypted headers, `par3-articles-light` and `par3-fft-articles-heavy`
over one bare media file, and `par3-fft-heavy-withheld` over twelve bare media
files posted in scattered order. Each takes its size and geometry from a real PAR2 post, so a PAR3
lane and its PAR2 sibling differ only in the parity format. None of SABnzbd, NZBGet and nzbfast reads PAR3, so these lanes are
compared release over release, never against an oracle. They mimic PAR2 in a
new packaging and are kept as regression controls. The example chain does not
schedule them.

The four scattered lanes are the ones where the parity format itself should
matter. One 8 GiB stored RAR5 set is posted at 750 KiB articles, and each lane
withholds individual articles spread evenly across the whole post rather than
a whole volume. Both formats use one block per article, so every missing
article costs exactly one damaged block, and a PAR2 lane and the PAR3 lane of
the same severity withhold exactly the same articles (the draw is seeded by
the set and severity, never by the format) at the same redundancy. PAR2's
repair work grows with present blocks times missing blocks, while PAR3's FFT
code grows roughly with the block count times its logarithm, so the light pair
is where PAR2 should hold up and the heavy pair is where FFT should pull ahead.
The set stays at 8 GiB on purpose: about 11,200 blocks keeps PAR2 at its best
geometry, well under its 32,768-block limit, and keeps FFT inside one cohort
(the transform domain is at most 65,536 and recovery at most 32,768 per
cohort). A lane past PAR2's limit needs a set of roughly 24 GiB or more, and
its cohort geometry must be validated before such a fixture is generated;
the next lane is that one.

`par3-fft-past-par2-cap` is the lane PAR2 cannot serve at any client. Its
26 GiB stored RAR5 set is about 36,400 articles, more than the 32,768 source
blocks a PAR2 set may hold, so PAR2's smallest legal block is about 852 KiB
and nearly every withheld article straddles two PAR2 blocks. PAR3 keeps one
block per article. The same 7 % loss is 2,541 lost PAR3 blocks against 3,640
recovery blocks, while it damages about 4,830 PAR2 blocks against the 3,276 a
10 % PAR2 set holds; PAR2 would need 15 %. The generator computes that PAR2
count exactly from the withheld offsets at PAR2's smallest legal block size
(PAR2 repairs only with at least as many recovery blocks as damaged blocks),
refuses the fixture if PAR2 could repair it, and records the comparison in
`repair.par3.par2_at_limit`; then it creates the PAR3 set and repairs a
blanked copy as usual. The set is also split into two
interleaved FFT cohorts (`--interleave 1`), which one cohort does not need
below 65,536 blocks, so the lane exercises per-cohort recovery accounting.
A reduced-size local run cannot build this lane: shrinking the payload puts
the post back under PAR2's limit and the generator refuses it. The lane runs
in its own weaver-only phase, `B3-par3-past-cap-rtt10`, because a run needs
roughly 26 GiB each for the fixture, the seeded articles, the download and
the extracted output. A
withheld article is recorded in `repair.corruptions` as
`kind: "withheld-article"` with its raw byte offset and length; the seeder
rewrites exactly those segments to never-posted message-ids and refuses any
other article size. Generation zeroes those ranges in a verification copy and
repairs it before the fixture is accepted. The
scattered lanes run in the weaver-only chain phase `B3-par3-scale-rtt10`.

Every standalone PAR3 set is written by one published
[rarpar](https://github.com/scryer-media/rarpar) release, pinned by asset URL
and digest in `docker/rarpar/toolchain.json` (0.9.4), never a source build:
`rarpar par3 create --codec fft --capacity-log2 K --block-size N` with
`--recovery-count` for a set with a `recovery_shape` and `--recovery-percent`
otherwise. Every one uses the FFT Reed-Solomon code; none is Cauchy. `K` is
the smallest exponent whose power of two holds one cohort's recovery blocks
(167 blocks declare 2^8), computed from the post because it is part of the
set's identity. rarpar runs inside the archive folder so every file is
recorded by its flat posted name, and the manifest's `repair.par3` records
the build and the exact creation arguments. The embedded profile is the one
exception: rarpar embeds PAR3 only in an archive it writes itself, and only
with the Cauchy code, so `par3-inside-light` is still written by the official
`par3cmdline` reference built from one pinned source revision. The checked-in
matrix carries no lane for that profile. The
repair-then-read-back acceptance described next applies too, with `rarpar par3
repair` (or the reference's `par3 rs` for the embedded lane, read back with 7-Zip).

PAR2 material comes from the pinned `par2cmdline-turbo` 1.4.0 image. Before a
repair fixture is accepted the generator copies its posted input aside —
excluding any withheld volume, so the repair genuinely exercises the recovery
capacity — performs the declared repair with the pinned PAR2 or RARLAB tool,
and checks the reconstructed archive against the payload oracle with the
writer's own reader. Only the damaged input is kept.

RAR bytes are only ever written by RARLAB's own `rar` and 7z bytes only by the
official 7-Zip build; add an older writer only when an official, source-locked
release exists for it. Nothing here pulls historical binaries from mirrors, and
no distribution fork stands in for an upstream writer. Where there is no
upstream release to lock — `tar`, `gzip`, `xz`, `bzip2`, Info-ZIP, `cksfv` —
the writer is pinned as distribution software instead, by digest-pinned base
image plus a recorded package version that is re-checked against the built
image (see [Pinned distribution writers](#pinned-distribution-writers)).

### Posting order

`nzb_order` is a fixture-level axis with two values:

| Value | Meaning |
| --- | --- |
| `sequential` (default) | Files appear in the NZB in sorted volume order, with repair material trailing |
| `scattered` | Files appear in a deterministic pseudo-random permutation, with repair material interleaved among the volumes |

Real posts do not always arrive in volume order, and a client that schedules
work by what the archive needs behaves differently from one that follows the
NZB. `sequential` alone cannot tell those apart, because it hands every client
the convenient order for free. `scattered` removes that gift without
introducing run-to-run noise: no volume is guaranteed to arrive first, and the
first repair file always precedes the last archive volume.

The permutation is a function of the fixture id alone, so a corpus regenerated
or reseeded on another host produces the same order. The seed is the first
eight bytes of `sha256(fixture id)`, and the shuffle is an explicit
Fisher-Yates over SplitMix64 rather than a standard-library shuffle, because
the standard library makes no promise that its algorithms stay byte-stable
across Go releases and a published corpus has to reproduce its order years
later. A degenerate draw — one that still leads with the first volume, or still
leaves every repair file behind every volume — is redrawn deterministically,
and the accepted seed is recorded.

The manifest records `nzb_order`, `nzb_order_seed` and the complete
`nzb_file_order`. After the poster runs, the harness parses the emitted NZB and
asserts its `<file>` order matches that list, failing the seed loudly if it
does not: posting order is a measured axis, so a silent reordering would
invalidate every run over the fixture.

### Article size

How large an article is decides how many round trips a download costs and how
much per-article header, decode and bookkeeping work a client does for the
same number of bytes. Two runs at different article sizes are not the same
measurement, so article size is a stratum, exactly like the server link's fixed
round trip:

| Id | Decoded bytes per article | What it stands for |
| --- | --- | --- |
| `700k` | 716800 | Nyuu's default and the size of 280 of the 476 posts in the PAR2 census of 2026-10-13: the size a series seeds its main corpus at |
| `625k` | 640000 | 140 of the 476, all from one posting pipeline |
| `750k` (default) | 768000 | 50 of the 476 |
| `384k` | 393216 | what a poster configured for 3000 yEnc lines emits; no post in the census is at it, so it stands for old backfill only and no shipped series uses it |

The shipped series measures at `700k`. The PAR2 shape that was posted at `750k`
and the two PAR3 phases run at `750k`; no shipped phase measures at `625k`. Sizes
are named rather than free-form: an arbitrary byte count would multiply the strata without
adding a shape any real post has, and each one needs its own seeded corpus.
`750k` stays the default only because every plan written before article size
was recorded was seeded at it.

`--article-size` is on `seed`, `plan` and `seed-image`; `--segment-bytes`
still exists and must agree with it. The profile travels from the plan into
every run artifact and adapter result as `article_profile`, and into the
summarizer's pairing key, so a `700k` block and a `625k` block are never
paired. A plan that does not mention article size resolves to `750k`, which is
what every plan written before the stratum existed meant, so an old plan keeps
producing the same comparison.

A chain phase declares `article_size` and the declaration is checked against
what was actually seeded, not taken on trust. For each posted file the harness
computes how many articles its manifest size needs at the declared size and
compares that against the segment count in the seeded NZB; a mismatch fails
the phase by name, before the shaper is touched, and says to reseed the corpus
or point the phase at the seed image built for its article size. Article size
is also part of the seed-image fingerprint, so a corpus seeded at one size can
never be restored as a cache hit for a phase declaring the other.

### The uuencoded lane

`media-uuencode-store-nonsolid-none-incompressible` posts a 224 MiB raw
`.mkv` — the same payload the direct-download fixture uses — uuencoded instead
of yEnc encoded. uuencode predates yEnc and is what an older post carries; a
client that assumes every body is yEnc fails it, and that failure is worth
measuring rather than assuming away.

Nyuu writes yEnc and only yEnc, so this lane has its own poster. `nntpbench
seed` reads the fixture's manifest, sees `encoding: uuencode` and takes that
path automatically — no operator has to remember which fixture belongs to
which poster — and Nyuu refuses a non-yEnc fixture by name if it is ever
handed one directly. The poster encodes the payload, splits it into articles
at the corpus article size, posts each over plain NNTP `POST` with a
deterministic message id
(`bench-<run>-<fixture>-uu-{0filenum}-{0part}@nntp-bench`), and writes the NZB
itself with the correct per-segment `bytes` and part order.

The split is chosen so that the encoding survives it: uuencode carries 45 raw
bytes per line, so an article holds `floor(article_bytes / 45)` whole lines,
the `begin` header rides the first article and the terminator rides the last,
and concatenating the bodies in part order reproduces the encoder's output
byte for byte. That is what makes the lane decodable by a client that
reassembles parts before decoding, which is what clients actually do.

The post is proved before the seed is accepted. The poster reads every article
back off the server with `BODY`, hands the reassembled stream to the pinned
UUDeview `uudecode`, and checks the decoded file against the payload's BLAKE3
digest from the manifest. A seed that cannot be read back and decoded by an
independent implementation is not a seed.

Because the poster runs on the host rather than inside the upstream Docker
network, it needs an address this machine can dial: `--uu-post-addr` defaults
to `127.0.0.1:119`, which the shaper stack publishes and passes through to the
same server Nyuu posts to. Posting is still setup and never a metric.

`encoding` is recorded in the manifest and in every run artifact, and the
summarizer treats it as a **label, not a key**: the lane is already its own
fixture, so it is its own stratum by fixture id, and labelling the encoding on
the comparison says why a client failed there without inventing a second
dimension to pool across. A client that cannot decode uuencode goes DNF
through ordinary output verification and is counted; `--exclude-client` stays
for deterministic, already-understood failures and is not used to hide this
one.

### Pinned 7-Zip writer

`docker/sevenzip/` builds the official 7-Zip Linux console binary from
`7-zip.org` into an image, verifying the archive against the SHA-256 in
`docker/sevenzip/toolchain.json` before installing it. The toolchain file is
the single source of the version, URL, digest and image tag, and it is copied
into every generated fixture's manifest as `archive_writer_toolchain`, so a
fixture states which writer produced it.

Distribution `p7zip` forks are deliberately not used: they are a different
codebase with a different container writer, so a fixture written by one is not
evidence about the other. The base image is the same digest-pinned Debian the
RARLAB and PAR2 images use.

```bash
docker build -f docker/sevenzip/Dockerfile \
  --build-arg SEVENZIP_URL=https://www.7-zip.org/a/7z2602-linux-x64.tar.xz \
  --build-arg SEVENZIP_SHA256=41aaba7b1235304ab5aa0624530c67ae829496cd29e875925271efdccc28c03e \
  --tag weaver-nntp-bench-7zip:26.02 docker/sevenzip
```

`fixturegen` builds it automatically when a selected fixture needs it.

The writer image is generation-side only. On the client side, NZBGet unpacks
7z through an external tool rather than a built-in decoder, so its rendered
config names one explicitly: `SevenZipCmd=/usr/bin/7zz` in the pinned
LinuxServer image, which ships an official 7-Zip build at that path, and
`SevenZipCmd=7z` for a native install, which resolves through the operator's
own PATH. Leaving it unset would let a 7z fixture fail as an NZBGet
configuration gap rather than measure anything. The setting is NZBGet-specific
and the SABnzbd and Weaver renders deliberately carry nothing equivalent, so
the added key cannot shift what the other two clients do.

### Pinned distribution writers

`tar`, `gzip`, `xz`, `bzip2`, Info-ZIP `zip`/`unzip` and `cksfv` have no
upstream release tarball that a benchmark could pin the way RARLAB and 7-Zip
releases are pinned. They are distribution software, so they are pinned as
distribution software: `docker/gnutools/` builds them from the same
digest-pinned `debian:bookworm-slim` base the RARLAB and PAR2 images use, and
`docker/gnutools/toolchain.json` records the exact package version of every
one of them.

The versions are not decoration. After the image is built the generator asks
it for its installed versions and compares them against the toolchain file,
failing closed and naming both versions if they differ, so a rebuilt base that
quietly moved a package is a build error rather than an unnoticed change to
what the fixtures contain. The whole toolchain — base image digest and every
package version — is copied into each generated fixture's manifest as
`archive_writer_toolchain`, so a fixture states which writer produced it in
exactly the sense a RARLAB fixture does.

```bash
docker build -f docker/gnutools/Dockerfile \
  --tag weaver-nntp-bench-gnutools:bookworm docker/gnutools
```

The entrypoint dispatches on its first argument (`tar`, `gzip`, `xz`, `bzip2`,
`zip`, `unzip`, `cksfv`, `versions`), so one image covers every distribution
writer the matrix uses and there is one place where their versions are stated.

### Pinned uuencode oracle

`docker/uudeview/` builds UUDeview 0.5.20 from the source tarball named in
`docker/uudeview/toolchain.json`, verified against its SHA-256 before it is
configured, and ships `uuenview` and `uudeview`. It is the independent
implementation the uuencoded lane is proved against: the harness's own encoder
writes the bytes, and UUDeview decodes them back off the server before the
seed is accepted, so neither side is checking its own work. The toolchain is
recorded in the fixture manifest like every other writer.

```bash
docker build -f docker/uudeview/Dockerfile \
  --build-arg UUDEVIEW_URL=https://deb.debian.org/debian/pool/main/u/uudeview/uudeview_0.5.20.orig.tar.gz \
  --build-arg UUDEVIEW_SHA256=a2a44fa543976775429bc65620bcca3c9b795dbfaec8183607a45f132270a414 \
  --tag weaver-nntp-bench-uudeview:0.5.20 docker/uudeview
```

`fixturegen` and `nntpbench seed` build the images they need automatically.

## Step by step

### 1. Generate fixtures

`fixturegen` builds and runs the pinned RARLAB / PAR2 / 7-Zip / GNU-tools /
UUDeview images itself (only the ones the selected fixtures need), and
`--direct-mkv` uses the RARLAB image for its deterministic FFmpeg payload, so
Docker is required for every invocation. `--gnutools-toolchain`,
`--gnutools-dockerfile`, `--uudeview-toolchain` and `--uudeview-dockerfile`
point at the pin files and build contexts, the same way the RARLAB, PAR2 and
7-Zip flags do.

```bash
go run ./cmd/fixturegen --list

# One benchmark-sized movie case (270 MiB compressible payload by default; incompressible cases use 150 MiB).
go run ./cmd/fixturegen --fixture rar5-7-store-store-nonsolid-none-incompressible --output /scratch/fixtures

# A 7z case, written by the pinned official 7-Zip build.
go run ./cmd/fixturegen --fixture sevenzip-store-store-nonsolid-none-incompressible --output /scratch/fixtures

# A tar.xz, an Info-ZIP spanned set and the uuencoded lane.
go run ./cmd/fixturegen --output /scratch/fixtures \
  --fixture tar-xz-xz-nonsolid-none-compressible \
  --fixture zip-spanned-store-nonsolid-none-incompressible \
  --fixture media-uuencode-store-nonsolid-none-incompressible

# The disc topology at smoke scale.
go run ./cmd/fixturegen --fixture rar5-7-bluray-store-nonsolid-none-incompressible \
  --bluray-large-file-bytes 256MiB \
  --bluray-medium-file-bytes 16MiB --bluray-medium-file-count 2 \
  --bluray-small-file-count 64 --bluray-small-file-bytes 32KiB \
  --output /scratch/fixtures

# The zip64 lanes. The large one holds a single 5 GiB member by default;
# --zip64-large-file-bytes scales it, but below 4 GiB the writer stops
# producing a zip64 archive and the generator refuses the lane rather than
# posting an ordinary zip under a zip64 id.
go run ./cmd/fixturegen --output /scratch/fixtures \
  --fixture zip-zip64-forced-store-nonsolid-none-incompressible \
  --fixture zip-streamed-store-nonsolid-none-incompressible
go run ./cmd/fixturegen --fixture zip-zip64-large-store-nonsolid-none-incompressible \
  --output /scratch/fixtures

# The raw-download fixture the queue-transition benchmark uses.
go run ./cmd/fixturegen --direct-mkv --output /scratch/fixtures
```

Every fixture directory contains `archive/` — the exact bytes to post: archive
volumes plus any PAR2, `.rev` or `.sfv` files, with deliberately missing
volumes absent but their pre-damage digests kept — and `fixture-manifest.json`
with the writer flags, the toolchain that rendered the payload, the toolchain
that wrote the container, the compression method and the ratio it achieved, any
inner container, any sidecar and the toolchain that verified it, what a zip
was found to contain when it was parsed back, the post
encoding, the repair profile, the posting order and its seed, any withheld
volumes, BLAKE3 digests of the source and posted files, and the
extracted-output oracle. The source payload is deleted once the writer's own
reader has verified the archive; the manifest is enough to verify client
output. The generator refuses to overwrite an existing fixture directory so the
data behind a published result cannot be replaced silently.

### 2. Build the NNTP server image

The server is [e2e-nntp](https://github.com/scryer-media/e2e-nntp), a
deterministic fake NNTP server published as a Go module, not as an image. Build
it locally at an exact version:

```bash
go run ./cmd/nntpbench image build --version v0.1.0 --tag e2e-nntp:local \
  --provenance /scratch/runs/nntp-image-provenance.json

# Developer override: an explicitly named local checkout.
go run ./cmd/nntpbench image build --source-dir /path/to/e2e-nntp --tag e2e-nntp:local \
  --provenance /scratch/runs/nntp-image-provenance.json
```

`--provenance` is required and must point inside the run's artifact root; it
records the tag, image ID, platform, binary SHA-256 and either the module
version or a redacted `source-directory` label. Nothing assumes a checkout at
any particular path. The Compose topology uses `pull_policy: never`, so it only
starts a tag built this way; export `E2E_NNTP_IMAGE` if you used a tag other
than `e2e-nntp:local`, and `NNTP_SHAPER_IMAGE` to keep a run-specific shaper
tag apart from the default `weaver-nntp-bench-shaper:dev`.

### 3. Start the server and shaper

`nntpshaper` is a transparent TCP proxy in front of the server. It gives all
client connections one aggregate egress budget and shapes only response bytes —
the protocol and article bytes actually delivered — leaving client commands
unthrottled. TLS passes through unterminated, so verifying clients still check
the server's certificate.

```bash
go run ./cmd/nntpbench server-env --server-link 1gbit --output /scratch/runs/server-1gbit.env

NNTP_BENCH_PASSWORD_FILE=/scratch/runs/nntp-password docker compose -p nntp-bench \
  --env-file /scratch/runs/server-1gbit.env -f configs/server/compose-shaper.example.yml up --build -d

# Keep the generated test CA with the run inputs for CA-verifying clients.
NNTP_BENCH_PASSWORD_FILE=/scratch/runs/nntp-password docker compose -p nntp-bench \
  --env-file /scratch/runs/server-1gbit.env -f configs/server/compose-shaper.example.yml \
  cp nntp:/certs/ca.pem /scratch/runs/nntp-ca.pem
```

`1gbit` is exactly 1 000 000 000 bit/s and `10gbit` exactly ten times that,
each with a declared 1 MiB burst; `unlimited` is zero rate and burst; `custom`
requires both values. The link profile is persisted in the plan, every run and
every result. The server sits on a private upstream network; clients resolve
`nntp` to the shaper on the benchmark network.

The server advertises RFC 4644 `PIPELINING` in its `CAPABILITIES` reply, as
commercial providers do (`NNTP_BENCH_PIPELINING=0` at `compose up` silences
it, which is a diagnostic, never a published configuration). The keyword
matters because the clients treat it differently: Weaver pipelines `BODY`
requests only against a server that advertises it and picks the depth from
the measured round trip, SABnzbd 5 sends the two requests per connection its
own new-server default declares, and NZBGet sends one request per connection.
A server that stays silent therefore benches every client one article per
round trip and hides exactly the difference a shaped round trip exists to
show. The Weaver adapters never set Weaver's pipelining flag; Weaver finds out
whether a server pipelines on its own, as it does for any server it is given.

#### Fixed round trip

The rate cap alone is a link with no distance: a client that opens one
connection per article, or waits for each reply before sending the next
command, pays nothing for it on the loopback path. `--server-rtt` (on
`server-env` and `plan` alike) declares a fixed client<->server round trip
that the shaper container renders with `tc netem` on its benchmark-facing
interface — half the round trip per direction, zero jitter — so a client's
connection setup, TLS handshake, command pipelining and per-connection window
all cost what they cost against a real provider. The value is a whole number
of milliseconds between 1 ms and 5 s; 0 (the default) adds no delay and
touches no qdisc, so a plan without the flag is byte-for-byte what it was
apart from the new `rtt_micros` field.

The round trip is not the headline. The published comparison is the full
fixture matrix at 0 ms, where the link, the decoder, the archive and the
repair are what differ between clients; a delayed link mostly measures how
many requests each client keeps in flight per connection, and it costs a
multiple of the loopback wall clock per run. So the round trip is a **small
sweep over a few fixtures**: one raw-MKV, one clean RAR, one light PAR2
repair and one heavy withheld PAR2 repair, at 50, 100 and 250 ms, TLS only,
five repetitions each. The round trip is part of the stratum, so every
point of the sweep is its own comparison, never pooled with the 0 ms matrix
or with another round trip; read the sweep as a curve of the ratio against
the round trip, alongside the 0 ms matrix as its origin. The 0 ms point of
the same four fixtures comes from the headline matrix, not from a fourth
sweep step. Each step restarts only the shaper (the server keeps its corpus
and its CA) and writes its own plan and artifact root:

```bash
SWEEP_FIXTURES=direct-mkv,rar5-7-store-store-nonsolid-none-incompressible,\
repair-rar5-7-store-par2-par2-articles-light-store-nonsolid-none-incompressible,\
repair-rar5-7-store-par2-par2-heavy-withheld-store-nonsolid-none-incompressible
for rtt in 50ms 100ms 250ms; do
  go run ./cmd/nntpbench server-env --server-link 1gbit --server-rtt $rtt \
    --output /scratch/runs/server-1gbit-$rtt.env
  NNTP_BENCH_PASSWORD_FILE=/scratch/runs/nntp-password docker compose -p nntp-bench \
    --env-file /scratch/runs/server-1gbit-$rtt.env -f configs/server/compose-shaper.example.yml \
    up -d nntp-shaper
  go run ./cmd/nntpbench plan --fixtures $SWEEP_FIXTURES --transports tls \
    --archive-toolchains vanilla --profile equivalent-throughput \
    --server-link 1gbit --server-rtt $rtt --repetitions 5 --seed 20260802 \
    --targets docker-linux --output /scratch/runs/plan-rtt-$rtt.json
  go run ./cmd/nntpbench sequential --plan /scratch/runs/plan-rtt-$rtt.json \
    --adapters /scratch/runs/adapters.json --target docker-linux \
    --fixtures-root /scratch/fixtures --artifacts /scratch/runs/artifacts-rtt-$rtt \
    --nntp-host nntp --shaper-control-url http://127.0.0.1:8080 \
    --tls-ca-file /scratch/runs/nntp-ca.pem \
    --username fixture-user --password-file /scratch/runs/nntp-password
done
```

Restore the 0 ms shaper (`up -d nntp-shaper` with the plain link env file)
before the next headline run; the controller refuses a plan whose declared
round trip disagrees with the shaper's attestation, so a stale shaper fails
loudly rather than quietly shifting a stratum.

The env file carries `NNTP_RTT_MICROS`; the Compose service needs
`cap_add: [NET_ADMIN]` (already in the example topology) so the entrypoint
can program its own network namespace. The client-to-server half is delayed
on an `ifb` mirror of the interface; where the host kernel has no `ifb`
module (Docker Desktop, some minimal servers — `modprobe ifb` on a Linux bench
host) the entrypoint carries the whole round trip on the server-to-client
side instead, which keeps the sender-observed round trip exact but delivers
the client's commands and handshakes undelayed. Which layout ran is recorded,
not assumed: the shaper attests `link_shaping` (schema 4) with the interface,
the ingress mechanism (`ifb-netem` or `none`), the declared per-direction
split, the netem queue limit (sized from the rate and round trip so the
bandwidth-delay product never overflows it) and, re-read from `tc` for every
snapshot, the delays the qdiscs actually carry. The controller refuses a run
whose report disagrees with the plan, whose live delays drifted, or whose
shaper predates the schema; the summarizer applies the same checks to the
persisted before/after snapshots, and the run environment carries
`BENCH_SERVER_RTT_MICROS` so each adapter's rendered-config identity includes
it.

`rendered_config_sha256` is that identity, and the summarizer refuses to
publish a stratum whose repetitions disagree on it. The audit file written
beside each run holds the configuration verbatim, with the real paths; the
digest is taken over a canonical form in which the suite's own sandbox
directories are replaced by fixed tokens. Container lanes mount the sandbox at
the same in-container paths every time, so the two forms coincide there. The
native lanes give every suite its own directory under the artifacts tree, and
without the canonical form no native phase with more than one repetition could
ever be summarized: every repetition would differ, in the suite number and
nothing else.

A delayed link also needs a send buffer that covers its bandwidth-delay
product, or the shaper's own kernel — not the declared link — caps every
connection at buffer / RTT. The example topology raises the shaper's
namespace-scoped `net.ipv4.tcp_wmem` and `tcp_rmem` ceilings to 128 MiB for
that reason, and the values in force are recorded in the attestation. The
clients keep their kernel defaults, as a client machine in the field would;
the per-connection ceiling that implies is one of the things the round trip
is there to measure.

For every shaped run the controller takes a random exclusive execution lease
on the shaper and captures strict control-plane snapshots before and after the
client: configured rate and burst, executable digest, lease identity, counter
continuity, zero active connections at both boundaries, a non-zero byte delta,
and per-source connection and byte counters. A second lease or a second
downstream source fails the run instead of contaminating it. The NNTP data
plane cannot carry the lease token through implicit TLS, so a dedicated
benchmark host or network namespace with no other NNTP clients is a
publication prerequisite; the lease and source counters enforce the boundary
between cooperating runs and detect every differently sourced connection.

Between two runs the boundary is a race the previous client can lose. The
harness asks it to stop, but its sockets are closed by the operating system
afterwards, and a frozen client's children are reaped later still; while it is
alive it keeps redialling, and the first dial to land after the next lease
exists would be counted against a run that has not started. The controller
therefore hands the lease straight back when its opening snapshot is not quiet
and takes it again, for up to 15 seconds, so waiting for another product's
shutdown costs a moment rather than a suite -- and a suite recorded as a
harness failure would make `summarize` refuse the whole artifact root. A
shaper that is still carrying connections when the budget runs out fails the
run, which is the condition the lease exists to catch.

The shaper also keeps a census of the client's own command stream: every
command line the client sent upstream, tallied by verb, and for
`ARTICLE`/`BODY`/`HEAD`/`STAT` the message-ids it named. Acquiring the lease
resets the set of ids seen, so the post-run snapshot's
`distinct_article_requests` is the run's own, while `article_requests` and
`repeated_article_requests` are cumulative and bracketed like the byte
counters. The run artifact records the delta as `shaper_article_census`.
Downstream bytes are what the shaper wrote into the client's sockets —
application bytes, not wire bytes — so a client whose bytes exceed the NZB's
article bytes either asked for articles twice (repeats > 0) or read past what
it asked for (repeats = 0). A schema-2 shaper carries no census and the field
is absent; a schema-2 or schema-3 shaper cannot render a round trip and is
refused for any plan that declares one. The census reads only the plaintext
listener: the TLS listener relays ciphertext the shaper cannot parse, so TLS
strata carry a zero census and the transfer-evidence table cannot separate
repeats from over-reading there. Verb keys are bounded to alphanumeric tokens
(anything else tallies under `NONVERB`), so a long chain of runs cannot grow
the snapshot without limit.

By default the topology publishes the shaper only on `127.0.0.1`. For a remote
native lane set `NNTP_PUBLIC_BIND_ADDR` to a specific LAN address, firewall it
to the benchmark host, and give the certificate a stable DNS SAN (for example
`nntp.bench.test`) that maps to the shaper — NZBGet's strict verification
checks the hostname as well as the CA. `NNTP_PUBLIC_PLAINTEXT_PORT` and
`NNTP_PUBLIC_TLS_PORT` default to 119 and 563.

### 4. Post the corpus with Nyuu

[Nyuu](https://github.com/animetosho/Nyuu) — not a custom poster — writes the
yEnc articles and the NZB. Post over the private upstream network so setup
never crosses the shaper:

```bash
go run ./cmd/nntpbench seed \
  --fixture-dir /scratch/fixtures/rar5-7-store-store-nonsolid-none-incompressible \
  --run-id 2026-08-02-a --article-size 750k \
  --network nntp-bench_nntp_upstream --nntp-host nntp-upstream \
  --username "${NNTP_BENCH_USERNAME:-fixture-user}" --password-file "$NNTP_BENCH_PASSWORD_FILE"
```

`--article-size` declares the stratum the corpus is posted at (`750k` or
`384k`, see [Article size](#article-size)) and sets Nyuu's article size;
`--segment-bytes` still names the raw byte count directly and must agree with
it. A whole corpus is seeded at one size; a session that measures both sizes
seeds and caches two.

The one uuencoded fixture takes the harness's own poster rather than Nyuu, and
`seed` chooses by reading the fixture's manifest, so the command line is the
same. That poster dials `--uu-post-addr` (default `127.0.0.1:119`) because it
runs on the host rather than inside the upstream network, and it proves the
post by reading it back and decoding it with the pinned UUDeview before
reporting success. See [The uuencoded lane](#the-uuencoded-lane).

The pinned Nyuu image is `linux/amd64` because its native `yencode` module
does not build on arm64 Alpine; Docker emulates it on Apple Silicon. Posting is
corpus setup, never a metric. It uses plaintext port 119 once; the same
persisted articles are then downloaded over 119 and implicit-TLS 563.

Reposting an unchanged corpus every time is pure overhead. See
[Pre-seeded NNTP corpus image](#pre-seeded-nntp-corpus-image) for caching it.

### 5. Write a plan

```bash
go run ./cmd/nntpbench plan \
  --fixtures rar5-7-store-store-nonsolid-none-incompressible,rar4-store-store-nonsolid-none-incompressible \
  --archive-toolchains vanilla --profile equivalent-throughput --server-link 10gbit \
  --article-size 750k \
  --repetitions 20 --seed 20260802 --output /scratch/runs/plan.json
```

A plan is the exact run order. It randomizes target / fixture / transport /
repetition blocks and the client and toolchain lanes inside each block, and it
is strictly sequential, so timed clients never share the server. Both client
profiles keep the full client-by-packaging matrix for every
`(fixture, transport, repetition)`:

| Client | `docker-linux` | `macos-native` | `windows-native` |
| --- | --- | --- | --- |
| Weaver | digest-pinned image, public GraphQL API | local service, public GraphQL API | local service, public GraphQL API |
| SABnzbd | digest-pinned image, public API | native distributable, public API | native distributable, public API |
| NZBGet | digest-pinned image, JSON-RPC | native executable, JSON-RPC | native executable, JSON-RPC |
| nzbfast | digest-pinned image, SABnzbd-compatible API | not run | not run |

nzbfast is a container-only client here. It is benchmarked from its published,
digest-pinned image — started by the suite's own `docker run`, never from the
project's compose file — so the suite never installs it on a machine it is
measuring. The native lanes refuse it rather than leaving that to whatever a
catalog happens to declare. It serves the SABnzbd control API, so it is driven
through the same requests SABnzbd is rather than through a path of its own.

The published suite runs `--profile equivalent-throughput` only: SABnzbd
and NZBGet are compared at their best, with direct unpack on, rather than at
their shipping defaults. `--profile stock` remains a valid plan for a
diagnostic and is reported separately when it is run; neither profile is a
fallback for the other. The profiles differ only for
SABnzbd (`direct_unpack`) and NZBGet (`DirectUnpack`, and `PostStrategy`:
`rocket` under equivalent throughput, the shipped `balanced` under stock, so a
queue drain never waits on NZBGet's built-in one-job-at-a-time `sequential`
fallback); NZBGet's `DirectWrite` is its shipping default and independent of
direct unpack, so it stays `yes` in both. Weaver is rendered with `WEAVER_DIRECT_UNPACK=on` and
`WEAVER_CLEANUP_AFTER_EXTRACT=true` in both, because those are its shipping
defaults and the benchmark measures the product as shipped (every client
deletes its archive volumes after a successful unpack), so the Weaver column
is the same run configuration under either profile. One Weaver default is
deliberately overridden in both renders:
`WEAVER_PROPAGATION_DELAY_SECS=0`. Weaver holds a post whose NZB is under
five minutes old before downloading it; SABnzbd and NZBGet ship with that
delay at zero, and every benchmark NZB is freshly posted by construction, so
leaving the hold on would time the poster's clock rather than the client.
The override is in the audited environment of every Weaver run. nzbfast
downloads, verifies and extracts in one pass however it is started, so its two
profile renders are identical and it carries no performance settings from the
suite at all: the rendered file is the provider and nothing else, and its
environment only fixes the API key, the output directory, and the two
behaviours that would otherwise leave the bench — a lookup against public
metadata services, and a cleanup that parks its archives in a trash folder
inside the completion directory instead of deleting them the way every other
client does.
`archive_toolchain` is a
first-class plan, adapter, config and result field: `vanilla` is the stock
benchmark, and the optional `rarpar` Docker lanes (see below) are never pooled
with it. `--targets docker-linux` writes a Docker-only plan; otherwise the plan
carries all three targets and each host runs only its own.
`--storage-profile` and `--nfs-link` add the storage stratum described in
[Storage profiles](#storage-profiles-local-vs-throttled-nfs); the default is
`local` and a default plan is byte-for-byte what it was apart from the new
`storage_profile` field. `--server-rtt` declares the fixed round trip the
shaper adds (see [Fixed round trip](#fixed-round-trip)); it must match the
`server-env` the shaper was started with, and the plan's `server_link`
carries it as `rtt_micros`. `--article-size` declares the stratum the corpus
this plan measures was posted at; it defaults to `750k`, so a plan written
before the stratum existed means what it always meant, and it must match the
corpus the phase actually runs against (see
[Article size](#article-size)).

`--exclude-client client:fixture-id:reason` (repeatable) leaves one client out
of one fixture's blocks, with the reason persisted in the plan under
`client_exclusions`. It exists for the client that deterministically cannot
finish a fixture — SABnzbd on the RAR recovery-volume (`.rev`) fixtures, which
it does not use — where re-running the failure every block costs time and
teaches nothing. The outcome is not dropped: the summarizer counts every
excluded block as that client not finishing (`baseline_excluded` /
`candidate_excluded` inside `completion`), reports the reason under the
comparison's `client_exclusions`, and withholds the paired comparison exactly
as it would after observed failures. A plan that excludes every client from a
fixture, names an undeclared client or fixture, or omits the reason is refused.

### 6. Run the sequential suite

This is the primary measurement. Every persisted run gets fresh client state
and a fresh process or container, exactly one fixture is submitted through the
client's public API, the harness waits for the terminal state, verifies the
output with BLAKE3, and only then deletes it.

```bash
go build -o /scratch/bin/clientadapter ./cmd/clientadapter

# Copy the catalog; set the adapter path and the Compose network name.
# Change an image only by replacing its full digest — a floating tag is rejected.
cp configs/adapters.example.json /scratch/runs/adapters.json

go run ./cmd/nntpbench sequential \
  --plan /scratch/runs/plan.json --adapters /scratch/runs/adapters.json \
  --target docker-linux --fixtures-root /scratch/fixtures --artifacts /scratch/runs/artifacts \
  --nntp-host nntp --shaper-control-url http://127.0.0.1:8080 \
  --tls-ca-file /scratch/runs/nntp-ca.pem \
  --username "${NNTP_BENCH_USERNAME:-fixture-user}" --password-file "$NNTP_BENCH_PASSWORD_FILE"
```

`--nntp-host` is resolved by the client containers (`nntp` is the shaper alias);
`--shaper-control-url` is dialled from the host, so it is the shaper's
published control port, not the service name. A shaped plan refuses to start
without it.

The artifact root is reserved only after configuration validates and holds an
immutable `execution-manifest.json`, plan and catalog snapshots with SHA-256
digests, the harness-executable digest, a host fingerprint and secret-redacted
arguments. Use a new artifact root per invocation; nothing is overwritten.

The controller's exit status separates the two ways a pass can end short of
clean. `0`: every suite passed with verified output. `2`: every suite ran to a
client outcome, but at least one client did not finish (`completed_with_dnf`
artifacts) — a recorded result the summarizer admits, not a reason to stop a
chain of runs. `1`: at least one suite `failed` on the harness side (the
adapter could not run, an attestation was missing, an artifact could not be
written), and that root is not publishable until the cause is fixed.

`CLIENT_JOB_TIMEOUT` / `NATIVE_JOB_TIMEOUT` default to `20m` and bound how long
a submitted job may run without reaching a terminal state. A Docker-lane job
that exceeds it is recorded with terminal status `timed_out` and the client's
last reported status as the reason; the controller counts it as did-not-finish
exactly like a client-reported failure, so a client that hangs on a fixture
becomes a result rather than a stalled pass. The native lane reports the same
condition as the run's error, because it holds no terminal observation for a
job it gave up waiting on and has no honest timing to record.

A client that reports its own failure is different: it was observed, and both
lanes record it as a did-not-finish job with terminal status `failed` and the
client's status as the reason. That matters beyond the verdict. `summarize`
refuses an artifact root containing a suite whose status is `failed`, so a
single product failure recorded as a harness failure would take every other
suite in the phase down with it; recorded as did-not-finish, the phase still
publishes and the failure stays visible in `queue.json`.

`CLIENT_POLL_INTERVAL` / `NATIVE_POLL_INTERVAL` default to `100ms`. Every
client's own completion stamp is an integer second (SABnzbd's history
`completed`, NZBGet's `HistoryTime`), so the controller's external poll is
the one neutral clock, and at 100 ms it costs each client the same ten status
calls a second — a load that is noise against a 100 MiB-plus download. The
width of the window in which the terminal state was observed — from the last
poll that still saw the job running to the poll that saw it finished — is
recorded in every artifact as `terminal_observation_uncertainty_nanoseconds`.
A run is excluded when that window exceeds 1 % of its submission-to-terminal
duration or 250 ms, whichever is larger. The absolute allowance exists
because the window is one poll interval plus how long the client's own status
API takes to answer, not a property of the fixture: a 1 % bound alone would
reject every short run of a client whose API answers in 40 ms while admitting
one that answers in 10 ms — a selection bias against the slower API, not a
precision gain — while a window wider than 250 ms marks a poll the controller
missed and still fails the run.

On the native lane the poll is the sanity bound rather than the last word.
The public APIs stamp completion in whole seconds, but the clients' own logs
do better: SABnzbd logs its "Download Completed" notification to the
millisecond and weaver logs its terminal post-processing line to the
microsecond, both from the process that did the work, on the same host clock
the adapter reads. Once the poll has confirmed the terminal state and the
process has exited, the adapter takes that logged instant as the terminal,
provided it lies inside the polled window (the window's start gets one poll
interval of slack, because a client logs its completion a few milliseconds
before the state its status API answers from catches up), and records the
uncertainty as the
log's resolution with `terminal_observation_source` set to `client_log`. A
log that is missing, names the completion more than once, or disagrees with
the poll leaves the polled window in place with the source `public_api` and
says why in `adapter.log`. NZBGet's log carries whole-second timestamps, so
its terminal stays polled. Without this, a bare-file post that SABnzbd
finishes in two seconds spends most of the polled window already complete:
the job leaves the queue when decoding finishes, the history row appears
only after the client has written it, and the status call blocks meanwhile,
so the window is the client's commit latency rather than anything the poll
interval controls.

Two other modes exist and are labelled apart from the headline:

- `queue-transition` — generate and seed `direct-mkv`, plan **only** that
  fixture, and measure first-submission-to-last-verified-output wall clock
  across forced duplicates: the plan's `--repetitions` is the number of copies
  queued per client lane (at least 2; the original design point was 20). It
  reports no per-job scores. `summarize --mode queue-drain --artifacts <root>`
  binds each lane to the snapshotted plan and prints its drain wall clock,
  copies, product identity and TLS label; a lane with a copy that did not
  finish is listed with its recorded failure and no time.
- `run` — a cold, one-NZB diagnostic. Never the headline result.

Independent output verification is also available on its own:

```bash
go run ./cmd/nntpbench verify-output \
  --fixture-dir /scratch/fixtures/rar5-7-store-store-nonsolid-none-incompressible \
  --output-dir /scratch/runs/run-0001/complete
```

#### Optional: rarpar-backed Docker lanes

The two `rarpar` catalog entries swap the clients' external unpackers for a
**published** [rarpar](https://github.com/scryer-media/rarpar) release binary —
never a source build, never a floating tag. Download the `linux/amd64` release
artifact, keep it and its checksum with the run inputs, and fill in:

```json
"CLIENT_RARPAR_BINARY": "/scratch/rarpar/rarpar-linux-amd64",
"CLIENT_RARPAR_VERSION": "0.2.5",
"CLIENT_RARPAR_SHA256": "<lowercase 64-character release digest>"
```

The adapter checks the digest before every timed run and records
`rarpar <version> sha256:<digest>` in the result; the host path is not
retained. SABnzbd finds `unrar` and `par2` on `PATH`, so it gets the binary as
`rarpar`, a one-line `unrar` shim and a `par2` copy (rarpar accepts both argv
shapes). NZBGet has no `Par2Cmd`, so its lane keeps the built-in PAR2 engine and
points only `UnrarCmd` at the shim; its provenance says so.

### 7. Summarize

```bash
go run ./cmd/nntpbench summarize \
  --artifacts /scratch/runs/artifacts --baseline sabnzbd --candidate weaver --minimum-blocks 20
```

Only sequential artifacts that describe a client outcome are admitted:
`passed` (verified output) and `completed_with_dnf` (the client reached a
terminal failure, or its output failed neutral verification). Clients are
paired inside the same randomized repetition block, stratified by fixture,
profile, target, transport, archive toolchain, server link, storage profile
and article size. Article size joins the key for the same reason the link's
round trip does: the same fixture at 768000 and at 393216 bytes per article is
a different number of round trips and a different per-article cost, so the two
are never pooled. How each client validated TLS is a property of that client's run, not
of the block — SABnzbd's TLS runs are `tls-unverified` while the others are
`tls-ca-verified` — so it is not part of the pairing key; the comparison
carries each client's validation and label under `transport_policies`, and a
client whose policy changes inside one stratum is refused as two products
pooled. A fixture's post encoding is a label on the same footing: the
uuencoded lane is already its own fixture and therefore its own stratum, so
`encoding` is reported on the comparison to say what a client was up against
rather than opening a dimension to pool across. Each stratum reports how many blocks each client
finished, then, over the blocks both clients finished, the raw medians and
coefficients of variation, the paired geometric-mean ratio and a deterministic
10 000-resample bootstrap 95 % interval on the log ratio. There is no outlier
deletion and no pooled score. A block where one client did not finish is
excluded from the timing comparison and counted under `completion`; a client
that cannot finish a fixture is a result, and it must not hide the rest of the
run. A client the plan excluded on a fixture (`--exclude-client`) is counted
the same way, as not finishing every block, with the plan's reason reported
under `client_exclusions`. When the failures leave a stratum with fewer than
the minimum paired blocks, that stratum keeps its counts and its comparison is
withheld with a stated reason.

Above the strata, `aggregates` pools the per-fixture comparisons by fixture
class: one entry per class and non-fixture stratum (profile, target,
transport, toolchain, server link, storage profile, article size). Every fixture carries
equal weight — its paired log ratios are averaged first and the fixture means
second — so a fixture that ran more blocks does not count for more, and the
bootstrap resamples blocks within each fixture with the fixture set held
fixed, because the corpus is a declared set and not a sample. Both `headline`
and `breadth` are coverage-balanced views of the declared corpus, not estimates
of real-post frequencies; they are never pooled with each other. A class figure is
withheld, naming the fixtures, whenever any fixture of the class had its own
comparison withheld or any DNF: a client that could not finish a fixture of the class
does not get a class figure over the fixtures it did finish. An artifact whose
job carries no `fixture_class` was run over a corpus that predates the classes
and fails the summary closed. Client/helper build identities and TLS policies
must remain consistent across the fixtures contributing to a class aggregate.

`subgroups` provides separate repair (`clean`, `repair_required`) and encryption
views of each class/stratum. They retain their own failures and equal-fixture
weighting. They are overlapping views, not additional independent samples.

`timing_precision` expands ratio bounds using each observation's polling
uncertainty. Runs shorter than 10 seconds are descriptive-only, and uncertainty
above 1% prevents a directional precision conclusion. The practical equivalence
band is ±2%; a within-session interval is not evidence of reproducibility across
independent sessions, hosts or workloads.

Use a separate exploratory pilot to select payload tiers before the final plan:

```bash
go run ./cmd/nntpbench size-pilot --artifacts /scratch/pilot/artifacts \
  --target-duration 30s --maximum-payload-bytes 34359738368
```

This read-only command uses the fastest successful duration lower bound across
clients, also targeting at most 1% observed timing uncertainty. It recommends
power-of-two MiB payload tiers without shrinking a fixture. Failures, insufficient
observations and the declared size ceiling are explicit, not discarded. Scaling
is an estimate: preserve archive/layout/repair/encryption axes, generate the
same selected size for every client, and confirm duration with another pilot.
Never reuse pilot samples in the final score. Freeze separate randomized plans
for independently started sessions; repetitions inside one process/session do
not establish cross-session reproducibility. Capacity calibration, measured
collector perturbation, cache-state controls and continuous host-load/power
observations remain open items in `QUALITY-FIXES.md`; current summaries do not
establish that the server/storage/collector was never the bottleneck.

A harness-side `failed` suite, a missing or unverified run, an
incomplete pair with no recorded failure, fewer than 20 paired blocks for any
other reason, or terminal-observation uncertainty above its limit (1 % of the
run or 250 ms, whichever is larger) still fails the summary closed.
So does an artifact root that mixes storage profiles: a local run and an NFS
run answer different questions and are summarized separately, never pooled.

Each stratum also carries a `cpu_time` comparison: the two clients'
`cpu_time_nanoseconds` paired over the same blocks, with the same medians,
geometric-mean ratio (candidate over baseline; below 1 means the candidate
spent less CPU) and bootstrap interval. In the Docker lane that counter is the
whole container's cgroup, so a client that hands its work to `unrar`, `par2`
or `7z` is charged for them exactly as a client that does the work in-process
is charged for its own threads; that is the point of the comparison. It is
secondary evidence and never fails the summary closed. `accounting` states,
per client, the counter's scope, collector and collector version and how many
blocks had no measured counter, with the lane's recorded reasons; a block
where either counter is unavailable is dropped from the CPU pairing only. The
comparison is withheld when the two clients were measured at different scopes
(a `client_process` counter, a `client_process_tree` counter and a
`client_container` counter are different quantities), when a client's counter
source or measurement window changes inside one stratum, or
when fewer than `--minimum-blocks` (and always at least two) blocks pair.
The NFS profiles' CPU
accounting caveat is carried under `caveats` too.

Each stratum carries a `peak_rss` comparison on the same terms: the two
clients' `peak_rss_bytes` paired over the same blocks, with medians, a
geometric-mean ratio (candidate over baseline; below 1 means the candidate held
less memory) and a bootstrap interval, its own `accounting` block, and the same
scope, collector and minimum-block withholding rules. Like `cpu_time` it is
secondary evidence and never fails the summary closed. The NFS caveat does not
apply to it — that caveat is about kernel time the host spends outside the
client's cgroup, which is not resident memory — so it is not repeated there.
`peak_rss_high_water_hint` is recorded per run but not paired: it measures a
different quantity on each platform (see
[What is measured](#what-is-measured)), so a ratio across it would not mean
anything.

Each stratum also carries a `device_write_bytes` comparison, on exactly the
terms of the other two: the bytes each client put on a block device over the
same paired blocks, with medians, a geometric-mean ratio (candidate over
baseline; below 1 means the candidate wrote less), a bootstrap interval and
its own `accounting`. It is the cost a wall clock on a fast disk hides — a
completion move that fell back to a copy, an unpack that staged a second full
copy, a repair pass rewriting what it had just written — and on an operator's
slower disk it is the difference. In the Docker lane it is the container
cgroup's own block-io accounting (`io.stat` `wbytes` on cgroup v2, the
`blkio` `Write` rows on v1), so a helper the client shells out to is charged
to it exactly as its CPU is. Both native lanes record the counter
`unavailable` with that reason rather than as zero: neither host exposes
per-process-tree block-io accounting comparable with the cgroup counter. An
NFS storage profile carries a caveat of its own here — the payload leaves the
container as network traffic, which the block-io counter never sees — so such
a lane's figure is not comparable with a local-storage lane's.

Each stratum also carries `transfer`: per client, over its finished shaped
blocks, the minimum, median and maximum `shaper_downstream_bytes` and, when the
shaper counted commands, the summed `article_census` (blocks covered, article
requests, distinct message-ids, repeated requests). It is evidence rather than
a comparison — no ratio, no gate — and it is what makes a client that finishes
fast by pulling more than the NZB carries visible next to its wall clock. A
deterministic client lands within a few bytes of itself from block to block;
a spread is a finding, and the census says whether the excess was requested
twice or read past.

Every summary — paired, queue-drain and interleaved — carries a `provenance`
block stating the conditions its numbers were taken under, built from the
artifacts and the run's immutable execution manifest and never from the
machine running `summarize`:

- `harness_commit` — the revision of the harness that took the measurements,
  from its linker stamp or the Go tool's VCS stamp. A binary carrying neither
  records `unknown` and the block warns, rather than leaving the field empty.
- `clients` — per client: the adapter lane, the build that ran (the pinned
  `image@sha256:…` on a Docker lane, the launched binary's path on a native
  one), the version the client reported over its own public API, the image
  digest the daemon resolved, the archive toolchain identity, the connection
  count it was given and how it validated TLS.
- `corpus` — the fixture ids, a digest over their workload identities, and the
  article profile.
- `lane` — execution target, profile, transports, server link with its round
  trip and egress, storage profile, and whether every client was given the
  same connection count.
- `host` — hostname, OS and architecture, CPU model, logical CPU count, RAM,
  kernel and, on a Docker lane, the daemon and client versions.
- `docker_parity` — Docker lane only: per container, the CPU and memory
  ceilings, the pids limit, the working directory's mount type and path and
  the network mode, all read back from `docker inspect` **after the container
  started** rather than copied from the configuration the harness intended.
  `cpu_and_memory_equal` says whether every client container was given the
  same machine; when it is false, `findings` names the pair that differs and
  the rendered report prints a `WARN`. The measurements are still published —
  they exist and the reader is entitled to them — but a phase whose clients
  were not given equal machines is not a comparison of the clients, and the
  report has to say so where the numbers are.
- `warnings` — anything the block could not establish, or established and does
  not like.

The real-provider leg has a summary of its own:

```bash
go run ./cmd/nntpbench summarize --mode interleaved --artifacts /scratch/runs/artifacts
```

It reads a root whose plan was built with `interleaved` (see
[Real provider lane](#real-provider-lane)) and refuses one that was not: a
randomized schedule read as an ABBA one would report a median over passes that
were never passes. Per client and fixture it reports the median wall clock
across the passes with the minimum and maximum beside it, and then every arm
in the order it ran — pass number, local start time, wall clock, outcome, the
payload the NZB carries, and the host's own received bytes over that arm. When
the host received more than 5 % above the payload, the arm is flagged: other
traffic shared the link and its wall clock is worth less than it looks. There
is no ratio and no bootstrap interval. Three passes over an unattested link do
not support one, and printing one would dress a reconnaissance number up as a
headline result.

### 8. Report

```bash
go run ./cmd/nntpbench report --summary /scratch/logs/summary-B3-vs-sabnzbd.json
```

`report` renders any summary this harness writes as text, conditions first. It
adds no number, drops no result and reorders nothing except to put the
provenance block above the figures: a benchmark of other people's products is
read by people with a reason to doubt it, and the first question every one of
them asks is what actually ran.

Under the figures every report prints the same three fixed sections:

- **Method** — the ethos, stated the same way every time: every client is the
  vendor's shipped product with its shipped defaults, one run per client per
  lane, the same connection count and the same server, driven only through the
  public API its own users drive, with every effective setting rendered into
  the run's artifact; wall clock from submission to the client's own terminal
  state, counted only when the output was independently verified; and the
  real-provider leg interleaved forward and reverse with medians.
- **nzbfast's placement** — one sentence: it is measured on the Linux
  container lane only, where container overhead is nil, because the vendor
  ships it container-first.
- **Known gaps** — the standing list of what the harness does not measure,
  printed on every report rather than only on the runs that happened to hit
  them, so a quiet run cannot look stronger than a noisy one.

## Driving a whole session

Benchmarks have human-readable labels as well as stable machine IDs. List
experiments without starting a service or checking a running client:

```sh
nntpbench list --chain configs/chains/latency-series.example.json
nntpbench list --matrix fixtures/matrix.json
```

For example, `B3-rtt10` is displayed as “Mixed archive downloads · TLS ·
matched throughput settings · 1 Gbit/s · 10ms round-trip latency · 700 KiB
articles.” `display_name` supplies the experiment description; measured axes
are appended from the configuration. IDs remain valid for `--only`, scripts
and artifact paths. Saved phase results and fixture comparisons include names.
Individual fixture names describe the container, writer, compression,
encryption, repair, payload and layout rather than repeating an opaque ID.

A published comparison is not one run. It is a series: several plans, each
measured under its own link conditions, each summarized against both
baselines. `nntpbench chain` runs that series from a single JSON description,
so the same session runs unchanged on Linux, macOS and Windows and nothing
about it depends on a shell.

```bash
# Validate the description and every host precondition without measuring.
nntpbench chain --config runs/latency-series.json --dry-run

# Run it. Re-run one phase by name after fixing whatever broke.
nntpbench chain --config runs/latency-series.json
nntpbench chain --config runs/latency-series.json --only C3-eqt-rtt10
```

`configs/chains/latency-series.example.json` is a complete session. Every
relative path in a chain description resolves against the description's own
directory, so a chain, its plans and its corpus move between machines as one
unit. `B3-750k-rtt10` measures the PAR2 shape that was posted at the `750k`
article size, against a corpus seeded for it. The plaintext and stock-settings
phases (`P3-rtt10`, `A3-rtt10`) run the five-fixture `core-handful` set, and
`B3-rtt100` runs only the stored fixtures the 10 ms corpus does not hold.

`B3-breadth-rtt10`, which measures the container and compression lanes over
the `breadth-formats` corpus, is not part of the series. It is run on request
from `configs/chains/breadth.example.json` (Docker stack) or
`configs/chains/breadth-native.example.json` (raw stack).

A chain drives one of two server-side arrangements, named by `stack`. The
default, `docker`, is the Compose topology above. `raw` runs the same server
and shaper as local processes for the hosts that cannot have containers; see
[Raw stack](#raw-stack-the-server-side-without-docker). The two are validated
apart, so a description cannot ask for a Compose file on a raw stack or a
container check on a stack that runs none.

Each phase names its execution mode, its plan, its corpus, its artifact root
and the `article_size` its corpus was seeded at, and declares the link
conditions it must be measured under. The article size is declared rather than
inferred, and it is checked against the seeder's `.articles.json` attestation,
which binds exact decoded boundaries, message IDs, manifest and NZB hashes.
Counts alone are insufficient: two sizes can yield the same article count.
Old corpora without this provenance must be reseeded. The attestation records
poster inputs, not independent wire decoding. A phase that omits the field
means `750k`. The chain
reconfigures the shaper only when a phase's conditions differ from the phase
before, and it restores a declared resting state when the session ends, so a
finished session never leaves a rate limit or an injected round trip behind.
Phases run out of process: a phase that exhausts memory while rendering its
artifacts cannot take the session down with it, every phase gets an exit status
of its own, and the command line each phase ran is in the log, reproducible by
hand.

A phase may carry a `plan_spec` instead of a plan made by hand. The plan is
then built from the spec, deterministically in its own seed, so the plan built
on one machine is the plan built on the next; a plan already on disk is reused
untouched, because it is the record of what a past session measured. Corpora
declared under `fixture_sets` are named once and shared by every phase that
measures them. `exclude_fixtures` drops fixtures from a corpus by id and
refuses an id the corpus does not contain, so a misspelled exclusion cannot
silently keep the fixture it was meant to remove.

Preconditions are checked once, before the first measurement:

- every declared fixture root exists;
- the NNTP service advertises `PIPELINING` (on a raw stack `raw.pipelining`
  sets it directly, so there is no container to inspect);
- the pinned client image reports the version the session is for;
- every fixture each plan names has a manifest, posts at least the corpus
  floor, declares the phase's article size in its seeded NZB, and — for a
  phase that asks for a paired summary — declares a headline or breadth class;
- no phase would measure into an artifact root that already holds suites.

The last two are the expensive mistakes. An undersized fixture fails its suite
hours into a run, and an unclassified one runs to completion and then
summarizes to nothing; both are cheap to catch before the shaper is even
touched. Summaries themselves run only after every phase is finished, so
summarizing never competes with a measurement for the machine.

The session writes `chain-<name>-result.json`: every phase with its link
conditions, wall clock, exit status, suite count, log path and summaries. It is
rewritten after each phase, so an interrupted session still leaves an accurate
account of what it measured.

Client images are pinned by digest, never by tag:

```bash
nntpbench pin --adapters runs/adapters.json --template runs/adapters-next.json \
  --client weaver --image ghcr.io/scryer-media/weaver --version 0.11.0 \
  --entrypoint /opt/weaver/weaver
```

`pin` resolves the tag to a digest, saves the previous catalog under a
timestamped name, rewrites the catalog atomically, pre-pulls every client image
so the first phase is not charged for a download, and runs the pinned image to
report the version it actually is.

## Pre-seeded NNTP corpus image

Posting the corpus is setup, not measurement, but it is slow and it is
identical every time the fixtures have not changed. `nntpbench seed-image`
bakes an already-seeded article store into a local Docker image so later runs
start from it instead of reposting.

A cache hit has to mean the server holds exactly the articles the fixtures on
disk describe, so the image is keyed by a fingerprint over:

- the format string `nntp-bench-seed-image-v2`, which is bumped whenever the
  input set or its framing changes;
- every fixture's `fixture-manifest.json` (which already carries a BLAKE3
  digest of every posted byte, so this stays fast on a large corpus);
- the seed parameters that decide what an article is called or how large it
  is: the seed run id, the raw segment size (so a `750k` corpus is never a
  cache hit for a `384k` phase), the newsgroup, and both posters' message-id
  schemes — Nyuu's and the uuencode lane's;
- the NNTP server image tag *and* its local image id, so a rebuilt server with
  the same tag is a miss rather than a silent hit.

The image is tagged `weaver-nntp-bench:corpus-<first 12 hex>` and carries the
full fingerprint, the corpus-manifest digest, the seed run id and the
generation time as labels. Status and restore check the labels, not the tag,
so a tag collision cannot be mistaken for a match.

```bash
# After a normal `nntpbench seed` pass over the corpus, with the stack up:
go run ./cmd/nntpbench seed-image status \
  --fixtures-root /scratch/fixtures --run-id seed-2026-09-04 \
  --article-size 750k --compose-project usenet-bench

go run ./cmd/nntpbench seed-image capture \
  --fixtures-root /scratch/fixtures --run-id seed-2026-09-04 \
  --compose-project usenet-bench \
  --provenance /scratch/runs/nntp-seed-provenance.json
```

`status` always prints a reason, hit or miss — no local image, a different
fingerprint format, a corpus fingerprint that does not match the fixtures on
disk — so a miss is diagnosable rather than mysterious.

To start the stack from a captured image, restore the baked NZBs and layer the
seeded Compose override on top of the shaper topology. `restore` refuses an
image whose fingerprint does not match the fixtures on disk, and refuses to
overwrite a local NZB that differs from the baked one:

```bash
export NNTP_SEED_IMAGE=$(go run ./cmd/nntpbench seed-image status \
  --fixtures-root /scratch/fixtures --run-id seed-2026-09-04 \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)["fingerprint"]["tag"])')

go run ./cmd/nntpbench seed-image restore \
  --fixtures-root /scratch/fixtures --run-id seed-2026-09-04 \
  --provenance /scratch/runs/nntp-seed-provenance.json

docker compose \
  -f configs/server/compose-shaper.example.yml \
  -f configs/server/compose-seeded.example.yml \
  up -d
```

Docker `commit` cannot see a named volume's contents, so capture stages the
article store out of the running container with `docker cp` and rebuilds it as
a Docker build context. The seeded override therefore also drops the
`nntp-data` volume mount — it would shadow the baked `/data/articles` — while
keeping `nntp-certs`, since TLS material is generated per stack and is not part
of the cached corpus. That override needs Docker Compose v2.24 or newer for
`volumes: !override`.

Whether a run's server was pre-seeded or seeded live belongs to the corpus and
the NNTP server, not to any client under test, so it is recorded in the seed
provenance JSON (`preseeded`, the image tag and the fingerprint) rather than in
a client-run stratum.

## Raw stack: the server side without Docker

Two of the hosts this benchmark has to run on cannot have the containerized
server side. Windows has no `netem`, so the round trip cannot be injected at
all. On an ARM Mac every container runs inside a Linux virtual machine whose
scheduling and networking are exactly the things a download benchmark measures,
so a result taken through it describes the VM as much as the client. The raw
stack runs the same two programs — the `e2e-nntp` server and `nntpshaper` in
front of it — as ordinary local processes, with no Docker, no Compose and no
`tc`.

Everything else is unchanged. The clients still reach only the shaper's front
ports, so no run bypasses the link being modelled; the shaper still meters
egress in userspace under an exclusive run lease; and the controller still
takes a before and after attestation from the shaper's control plane.

### The round trip is carried in userspace

Bandwidth shaping was already a userspace leaky bucket, so it is identical on
every host. The round trip is not: on Linux the container's entrypoint renders
it with `tc netem`, which needs `NET_ADMIN` and a kernel that has it. With no
`tc`, the proxy carries the delay itself. Each direction gets a delay line — a
queue, not a sleep in the copy loop, so a burst of chunks costs one delay
rather than one delay each — holding every chunk for half the round trip, and a
connection is charged one whole round trip before the upstream is dialled.

That handshake charge is there because a proxy cannot delay a TCP handshake by
relaying bytes: `netem` delays the SYN exchange, a local listener does not, and
without the charge every client would get its first byte one round trip early.
A client that times TCP establishment separately from the greeting still sees a
local connect; that is the one part of the round trip this mechanism does not
reproduce, and it is why the mechanism is reported rather than assumed.

Each direction's queue is sized from the bandwidth-delay product, and a queue
too small to hold one BDP is refused at startup — a queue that caps the link
below its declared rate would measure the queue, not the link. An unlimited
link has no BDP to derive from, so pair it with `raw.delay_queue_bytes`.

The mechanism is part of every attestation. A netem report and a userspace
report are validated against different shapes and can never be confused for one
another: a userspace report that named a shaped interface, or a netem report
carrying a handshake delay, is refused at startup by the shaper and again by
the controller. Live evidence is the minimum residency each direction actually
held a chunk for, which is jitter-robust in the direction that matters — a
chunk can be released late under load, never early. **Do not merge results
taken under the two mechanisms into one comparison.** They are different link
models; each is internally consistent, and a series should be measured under
one of them throughout.

### Seeding a raw host

Posting needs Nyuu, which is a container, so a raw host never seeds its own
spool. Seed once on a Docker host, then copy the article store across with the
fixtures and NZBs it corresponds to:

```bash
# On the Docker host, with the seeded stack up (see "Pre-seeded NNTP corpus
# image" above for making that repeatable).
mkdir -p /scratch/export
docker cp nntp-bench-nntp-1:/data/articles /scratch/export/
rsync -a /scratch/export/articles/ mac-host:/scratch/spool/articles/
rsync -a /scratch/fixtures/ mac-host:/scratch/fixtures/
```

The fixtures must be the same bytes on both hosts: the article store is
meaningless without the manifests and NZBs that name its articles, and the
manifest hashes are the cross-host equivalence check. Copy them together or
neither.

### Staging the stack

The harness never installs anything — the same rule the native client lanes
follow. Put the two executables somewhere and tell the chain which directory
they are in; it looks for `e2e-nntp` and `nntpshaper` by those exact names,
with `.exe` appended on Windows, and refuses to start if either is missing.

Both are pure Go and cross-compile without cgo, so a bench host needs no Go
toolchain: build on whatever machine has the checkout and copy the directory
across, which is how the controller itself is already staged. The shaper is in
this module; the server is another module, pinned at the version the Docker
lane's `image build` pins — a raw run and a containerized one are only
comparable if they served the same articles from the same server.

```bash
# For this Mac.
go build -trimpath -o /scratch/bin/nntpshaper ./cmd/nntpshaper
GOBIN=/scratch/bin go install github.com/scryer-media/e2e-nntp/cmd/e2e-nntp@v0.1.0

# For a Windows host, cross-built. `go install` refuses a GOBIN while it is
# cross-compiling, so that one lands under GOPATH; copy it in beside the other.
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 \
  go build -trimpath -o /scratch/bin-windows/nntpshaper.exe ./cmd/nntpshaper
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 \
  go install github.com/scryer-media/e2e-nntp/cmd/e2e-nntp@v0.1.0
cp "$(go env GOPATH)/bin/windows_amd64/e2e-nntp.exe" /scratch/bin-windows/
```

The server generates its own test CA and server certificate into `cert_dir` the
first time it starts, and reuses whatever is already there afterwards. The
certificate names the host clients are told to dial in **both** of the fields a
verifier can read: as a subject alternative IP address, and — when that host is
an IP literal — as a DNS name as well. The second one is not redundant. A
client that recognises the dialled string as an IP matches it against the
iPAddress entries, which is what Weaver does; NZBGet hands the literal to
OpenSSL's name check, and that check never looks at iPAddress entries, so a
certificate naming only `localhost` fails every `127.0.0.1` connection it makes
with `certificate hostname mismatch`. Both have to verify under the harness's
[TLS policy](#tls-policy) — only SABnzbd is allowed to run unverified — so the
certificate satisfies both rather than one client turning verification off.

Because the material is reused rather than regenerated, a `cert_dir` left over
from a stack configured for a different host would otherwise fail silently, one
article at a time, looking like a client that cannot connect. `preflight`
reports it as `server certificate` and names the directory to delete.

### Describing the stack

A chain runs the stack by naming it. `configs/chains/raw-native.example.json`
is a complete native session:

```json
{
  "stack": "raw",
  "raw": {
    "bin_dir": "../bin",
    "data_dir": "../spool/articles",
    "pipelining": true
  }
}
```

Only the two directories are required. The stack fills in the rest, and the
chain settles every endpoint from it — target, host, both ports, the CA file
and the shaper control URL — so a raw description does not repeat what the
stack already decides. Ports default to 11119/11563 upstream, 8119/8563 for the
shaper's front, and 8080 for the control plane: all above 1024, so the stack
needs no privileges on any host, and deliberately unlike the well-known NNTP
ports so nothing else on the host mistakes them for a real news service.
`raw.pipelining` advertises RFC 4644 PIPELINING as commercial providers do and
defaults to on; a silent server benches every client one article per round trip
and hides the difference latency is there to show.

The server starts once per session and the shaper is replaced per phase, for
the same reason the Docker chain only ever recreates the shaper: restarting the
server would reopen the article store between phases and charge one phase for
the other's cold cache. Its link contract is immutable for the life of the
process, which is what lets a run's before and after attestations prove the
conditions never moved underneath it.

### Checking a host

`preflight` covers the raw stack as well as the clients. Point it at the chain
that will run, so the stack it checks is the stack the session uses rather than
a set of directories retyped on a command line:

```bash
go run ./cmd/nntpbench preflight --target macos-native \
  --chain /scratch/runs/raw-native.json \
  --adapter /scratch/bin/nativeadapter --weaver /path/to/weaver \
  --nzbget /path/to/nzbget
```

It reports every condition at once — both executables, the article store and
how many entries it holds, the password file, the port assignments, and whether
each port is actually free — instead of stopping at the first, so a new host is
fixed in one pass. Nothing is started, written or changed. To check a host
before its session is written, name the directories directly with
`--raw-bin-dir` and `--raw-data-dir`; giving both a chain and the flags is
refused rather than silently resolved in favour of one.

A chain re-runs the port probe itself, on a dry run and a real one, before any
plan is built:

```bash
go run ./cmd/nntpbench chain --config /scratch/runs/raw-native.json --dry-run
```

Whether a port is free is the one condition a configuration can never settle,
and on a developer's machine the control plane's 8080 is a popular port. An
empty article store is worth catching there too: it answers `430` to every
article, and a run against it looks like a client that failed rather than a
server with nothing to serve.

A raw chain settles what it can from the stack it is about to start, so the
two cannot disagree: the plan is built for the chain's own execution target
rather than the Docker default, and the clients are told the username the
server is listening for. Naming either in the config still wins; naming a
`plan_spec.targets` list that leaves out the target the chain runs is refused
while the plan is being built, because the phase would otherwise start the
stack and exit non-zero with nothing measured.

### What a raw stack refuses

- **`compose_file`, and any container check.** `require.client_version`
  inspects a client's Docker image and `require.server_pipelining_container`
  inspects a container's environment; a raw stack has neither. Pin the native
  client in the adapter catalog, and set `raw.pipelining` directly.
- **NFS storage profiles.** The throttled export is a container. Native lanes
  are local-storage only.
- **Linux.** A raw stack has no execution target there. Every target that is
  not `docker-linux` names an operating system, and there is no native Linux
  target; recording a raw Linux run as `docker-linux` would file it beside
  results from a different packaging boundary.

## Native macOS and Windows lanes

The native lanes run the same sequential measurement with one fresh client
process per run. The server side they measure against is either a Docker stack
on another host or a [raw stack](#raw-stack-the-server-side-without-docker) on
this one; the client side below is the same either way. Build the launcher,
copy the OS catalog, and use a separate artifact root per operating system:

```bash
# macOS (on the Mac host)
go build -o /scratch/bin/nativeadapter ./cmd/nativeadapter
cp configs/adapters.macos.example.json /scratch/runs/adapters.macos.json
go run ./cmd/nntpbench sequential \
  --plan /scratch/runs/plan.json --adapters /scratch/runs/adapters.macos.json \
  --target macos-native --fixtures-root /scratch/fixtures --artifacts /scratch/runs/artifacts-macos \
  --nntp-host <server address reachable from the Mac> --shaper-control-url http://<shaper control address>:8080 \
  --tls-ca-file /scratch/runs/nntp-ca.pem \
  --username "${NNTP_BENCH_USERNAME:-fixture-user}" --password-file "$NNTP_BENCH_PASSWORD_FILE"

# Windows: cross-build, or build on the Windows host, then run both there with the Windows catalog.
GOOS=windows GOARCH=amd64 go build -o nativeadapter.exe ./cmd/nativeadapter
GOOS=windows GOARCH=amd64 go build -o nntpbench.exe ./cmd/nntpbench
```

The products are installed by hand — the harness never installs one — so all
it needs is where they are, and the catalog is where it is told. Run the
non-mutating preflight first and point it at that catalog: it resolves the
launcher and the executable at the head of each `NATIVE_LAUNCH_COMMAND` and
fails if the OS or any of them is missing, so a check cannot pass for a client
the run will not launch. Add `--chain` when this host also serves the
benchmark, and the [raw stack](#raw-stack-the-server-side-without-docker) is
covered in the same report:

```bash
go run ./cmd/nntpbench preflight --target macos-native \
  --adapters /scratch/runs/adapters.macos.json \
  --chain /scratch/runs/raw-native.json
```

An unedited catalog reports exactly what is left to stage:

```
missing  adapter   /scratch/nntp-bench-bin/nativeadapter
present  nzbget    /Applications/NZBGet.app/Contents/Resources/daemon/usr/local/bin/nzbget
present  sabnzbd   /Applications/SABnzbd.app/Contents/MacOS/SABnzbd
missing  weaver    /absolute/path/to/weaver
```

Two statuses beyond `missing` exist because a path can resolve and still be the
wrong program:

- `misnamed` — the file on disk has a different name in a different case.
  macOS matches paths case-insensitively, so a catalog entry that says
  `.../MacOS/nzbget` resolves happily against a file called `NZBGet` and the
  run launches something nobody named.
- `launcher` — the path is an app bundle's `Contents/MacOS` entry and the same
  bundle ships the program itself deeper in. That entry is a GUI launcher: it
  starts the real program under *its own* configuration, ignores the argv it
  was handed, and supervises it. Nothing lands on the benchmark's API port, and
  had it landed, the measurement would have been of the host user's own
  settings. Name the inner path, which the report gives. A bundle holding only
  one executable is the program itself and is fine to launch, which is how
  SABnzbd ships.

Naming the executables individually with `--adapter`, `--weaver`, `--sabnzbd`
and `--nzbget` still works for a host with no catalog yet; giving both a
catalog and the per-client flags is refused rather than silently resolved in
favour of one. Preflight does not try to confirm a client's *version* — that
needs the product running, so the adapter asserts it at the start of a run,
before any NZB is submitted.

Notes for the native catalogs:

- `adapters.macos.example.json` uses the installed
  `/Applications/SABnzbd.app/Contents/MacOS/SABnzbd` and the NZBGet daemon at
  `/Applications/NZBGet.app/Contents/Resources/daemon/usr/local/bin/nzbget` —
  *not* that bundle's `Contents/MacOS` launcher — and leaves the Weaver path as
  an explicit replacement; the Windows catalog uses explicit paths throughout. The harness never installs a product implicitly — stage
  pinned installers, record their versions and hashes in the catalog, and use an
  isolated working directory (for example `C:\bench`). `preflight --adapters`
  is what confirms the paths in a filled-in catalog actually resolve. It also
  checks what a product needs from the host that installing it does not
  provide: NZBGet shells out to `unrar` and `7z`, and a host that supplies
  neither does not fail the run outright -- it skips the unpack and fails
  output verification after a full download. A packaged install may ship its
  own beside the daemon (the macOS bundle ships `unrar` and `7za`), and that
  copy wins over PATH because it is the one the product is built against;
  preflight and the rendered config resolve through the same function, so the
  check reports the binary the run will actually invoke.
- `NATIVE_LAUNCH_COMMAND` is a JSON argv array, never a shell string, and may
  use `{{config_dir}}`, `{{nzb_path}}`, `{{output_dir}}`, `{{fixture_dir}}` and
  `{{api_port}}`. Commands must stay in the foreground so the launcher can
  collect CPU time and stop them cleanly.
- `NATIVE_IDENTITY_PATHS` optionally supplies a JSON array of absolute application
  and runtime directories/files (at most 32 roots). It is required when launching
  Python/PyPy/Node: declare the application and its interpreter/site-packages
  runtime, not just the entry script. The identity inventory hashes the entry,
  enclosing `.app` bundle, file arguments, discovered helpers, declared roots
  and symlink targets; it excludes `.git` and `__pycache__`. It is bounded to
  50,000 files, 100,000 entries and 4 GiB. The saved `software-identity.json`
  explains the scope and binds the result's client identity. This is a declared
  runtime inventory, not automatic proof of every dynamically loaded OS library.
  Effective environment settings are hashed with per-run sandbox paths normalized;
  ambient runtime-injection variables are excluded unless explicitly configured.
- SABnzbd's frozen Windows build decides it was started as a Windows service
  whenever it finds itself in session 0 and then fails to reach the service
  controller. Every process an OpenSSH session starts is in session 0, so the
  Windows lane has to be launched from an interactive session (the console, or
  `PsExec -i <session>` from ssh), not from the ssh shell itself. NZBGet and
  Weaver do not care.
- SABnzbd by default pauses a job whose RAR it judges encrypted and waits for a
  person. Both lanes set `pause_on_pwrar = 2`, which aborts the job with
  SABnzbd's own reason, so it ends as a failure and not at the timeout.
- NZBGet pauses every activity when it rejects a single line of its
  configuration -- a setting a newer release renamed is enough -- and then goes
  on starting, serving its API and accepting NZBs. Readiness therefore asserts
  it is not paused as well as reachable, in both lanes, because otherwise a run
  reads as healthy, downloads nothing and ends at its deadline having measured
  a pause. When that check fires, its log carries the `Invalid option` line
  that names the setting.
- `NATIVE_CLIENT_VERSION` must equal what the product reports through its own
  API (SABnzbd `version`, NZBGet `version`, Weaver GraphQL `version`); a
  mismatch fails the run before any NZB is submitted.
- For native Weaver set `WEAVER_ENCRYPTION_KEY` in the adapter environment so
  no Keychain prompt is waited on. It is standard base64 of exactly 32 bytes,
  and nothing else parses. The example catalogs carry one; `preflight
  --adapters` fails a Weaver entry that has none, and fails one whose key
  Weaver would reject. Neither failure is visible at run time: without a key
  the run hangs on the prompt, and with a malformed one Weaver exits during
  startup and the run reports only a client that never became ready. Both lanes render `WEAVER_STARTUP_IOPS=50000`
  so Weaver's startup disk probe never runs inside the measured process (an
  operator value already in the environment is preserved and recorded).
- Both lanes also pin Weaver's trusted-network list (`WEAVER_TRUSTED_CIDRS`:
  loopback for the native lane, the whole address space for the Docker lane,
  whose peer is the bridge gateway of the private benchmark network). Weaver
  0.10 otherwise offers a first-run wizard instead of an anonymous session and
  refuses the adapter's GraphQL calls; pinning the list settles that policy at
  startup with no wizard and no bootstrap login.
- Copy the immutable plan and the generated fixture / NZB directories to each
  native host; do not regenerate the corpus per OS. The fixture manifest and
  output hashes are the cross-host equivalence check. A host running its own
  raw stack needs the article store beside them, copied from the same seed.
- Native Instruments / ETW traces are useful attribution artifacts, not a
  cross-product CPU metric; keep them apart from the benchmark JSON.

## Storage profiles (local vs throttled NFS)

Completion behaviour over slow network storage is a different measurement, not
a variant of the local one. A client that assembles directly into its final
location and one that assembles locally and then copies look identical on fast
local disk and diverge sharply over a NAS link, so the benchmark runs twice:
once with the client's directories on the host's own disk, and once with them
on an export whose link is throttled to a declared rate and fixed delay.

`storage_profile` is a first-class stratum. It travels from the plan into the
queue input, the adapter configuration, the adapter result, the run artifact
and the summarizer's comparison key, and every field is re-validated at each
hop. `local` is the default and the published headline.

| `--storage-profile` | Intermediate directory | Completion directory |
| --- | --- | --- |
| `local` (default) | host disk | host disk |
| `nfs-complete` | host disk | throttled NFS export |
| `nfs-all` | throttled NFS export | throttled NFS export |

Under `local` the Docker lane binds ONE host directory at `/downloads`, so
`/downloads/incomplete` and `/downloads/complete` are two directories on the
same filesystem and every client's final move is a rename, as on a real
single-disk install. (Two separate binds would be two mounts: `rename(2)`
fails with `EXDEV` and each client falls back to copying its whole extracted
output, a write no user's machine performs.) The `nfs-*` profiles are the
opposite by design: the completion directory is a volume on the export, so
the final move is the copy across the network that those profiles exist to
measure.

An `nfs-*` profile must name its link with `--nfs-link`. The named links are
fixed and never change silently:

| `--nfs-link` | Rate | Burst | Round trip |
| --- | --- | --- | --- |
| `nas-100mbit` | 100 Mbit/s | 128 KiB | 1000 µs (500 µs each way) |
| `nas-1gbit` | 1 Gbit/s | 1 MiB | 1000 µs (500 µs each way) |
| `nas-2.5gbit` | 2.5 Gbit/s | 2 MiB | 1000 µs (500 µs each way) |

The delay is a fixed one-way `netem` delay with zero jitter in each direction,
so the observed round trip is the declared one and a repeat of the same plan is
shaped identically.

### Bringing up the export

```bash
# 1. The link the plan will declare, written once as an immutable env file.
go run ./cmd/nntpbench storage-env \
  --storage-profile nfs-complete --nfs-link nas-1gbit --output /scratch/runs/storage.env

# 2. Build the image and start the export on its own network. Run compose from
#    the repository, as with the shaper stack: the example file's build context
#    is relative to it.
docker build -f docker/nfs-server/Dockerfile -t weaver-nntp-bench-nfs:dev .
docker compose --env-file /scratch/runs/storage.env \
  -p bench -f configs/server/compose-nfs.example.yml up -d

# 3. Plan and run against it. The helper binary is the harness's own, built for
#    the container's platform; the controller mounts it into a helper container
#    that takes the NFS server's export volume directly, to verify and empty the
#    export from the server's side of the link.
GOOS=linux GOARCH=amd64 go build -o /scratch/bin/nntpbench-linux ./cmd/nntpbench

go run ./cmd/nntpbench plan \
  --fixtures rar5-7-store-store-nonsolid-none-incompressible \
  --targets docker-linux --storage-profile nfs-complete --nfs-link nas-1gbit \
  --repetitions 20 --seed 20260802 --output /scratch/runs/plan-nfs.json

go run ./cmd/nntpbench sequential \
  --plan /scratch/runs/plan-nfs.json --adapters /scratch/runs/adapters.json \
  --target docker-linux --fixtures-root /scratch/fixtures \
  --artifacts /scratch/runs/artifacts-nfs \
  --nfs-container bench-nfs-1 --nfs-network bench_benchmark_storage \
  --nfs-helper-image weaver-nntp-bench-nfs:dev \
  --nfs-verify-binary /scratch/bin/nntpbench-linux
```

`--nfs-container` and `--nfs-network` are the container and network names
Docker actually created (Compose prefixes both with the project name). The
export is never published on a port.

### What the harness owns

The controller, not the client, owns the storage for a run. Per run it takes an
exclusive lease on the NFS server, creates an empty export subdirectory,
creates the Docker `local` volumes (`type=nfs`, `o=addr=…,<mount options>`,
`device=:/<run>/complete`), and hands the adapter nothing but the volume names.
The client sees the same two container paths under every profile, so no product
can tell which storage lane it is running in. After the timed window the
volumes are removed, the export subdirectory is deleted and the lease is
released; a failure to clean up is reported rather than swallowed.

Output verification stays outside the timed window and stays the harness's own:
the controller cannot read the export without a host-side root mount, so it runs
its own `verify-output` inside a helper container
(`verification_strategy: helper_container_server_side_harness_verify_output`).
That helper does not mount the export over NFS. It attaches the NFS server's own
export volume with `--volumes-from <container>:ro` and reads
`/export/<run>/complete` on the server's local filesystem, so a multi-gibibyte
output is never pulled back through the shaped link — which on a 100 Mbit/s
profile would add minutes of wall clock and server load to every run. Deletion
works the same way, with the volume attached read-write.

That server-side view is complete because of NFS close-to-open semantics: the
harness reads the export only after the client has reported terminal status and
closed its files, and closing flushes the client's writes to the server. A local
reader on the server then sees the server's own page cache, so no `sync` is
needed. The `--volumes-from` helper carries no benchmark network at all, so it
cannot reach the export any other way. Only the negotiated-mount evidence still
goes over NFS: a throwaway helper mounts the run's volume and reads
`/proc/mounts`, which moves no output bytes.

### Attestation

Every NFS run carries a `storage_attestation` alongside the shaper snapshots,
and a run that cannot prove its link is refused rather than published. It
records, before and after the measured window:

- `tc -s qdisc show` for the interface and, when the ifb redirect is in use, for
  the ifb device — with the raw output kept beside the parsed values.
- `/proc/net/rpc/nfsd`, for the server's own read and written byte counters.
- The negotiated client mount line from `/proc/mounts`, the server's
  `exportfs -v` output, the container's kernel release and the shaper
  environment it was given.

It then asserts that the live `tc` rate and delay match the declared profile
(within the 1 % tc prints to), that the shaper did not change mid-run, that both
qdiscs moved a non-zero number of bytes, that the server moved at least 1 MiB,
that the mount negotiated NFSv4.1, and that the same exclusive lease was held
from start to finish. `nntpbench run` prints a one-line summary per suite.

The client-to-server direction has two possible mechanisms. Linux cannot shape
ingress directly, so the container mirrors it to an `ifb` device and applies the
same `tbf` + `netem` pair there. Where the host kernel has no `ifb` module it
falls back to `tc … ingress police`, which enforces the rate by dropping rather
than queueing and cannot add delay. Which mechanism ran is recorded in the
attestation, and the delay assertion is replaced by an assertion of zero delay,
so a policed run can never be read as a delayed one.

### Verifying on a Linux bench host

The unit tests cover the wiring with fakes, and one opt-in test drives a real
server. Before publishing storage numbers from a new host, confirm in order:

1. `docker build -f docker/nfs-server/Dockerfile -t weaver-nntp-bench-nfs:dev .`
2. The export is a Docker volume, not the container overlay — the entrypoint
   refuses the overlay by name if it is not.
3. The container log says `ingress via ifb-tbf+netem`. If it says
   `ingress-police`, the host kernel has no `ifb` module (`modprobe ifb`), and
   the client-to-server direction is dropping instead of queueing.
4. `docker exec <container> tc -s qdisc show dev eth0` shows a root `tbf` at the
   declared rate with a `netem` child at half the declared round trip, and
   `… dev ifb-nfs` shows the same pair.
5. `docker exec <container> /usr/local/bin/nntpbench-nfs-control health` exits
   zero, and `/proc/fs/nfsd/versions` shows `+4.1`.
6. The live session test passes end to end:

   ```bash
   NNTPBENCH_NFS_CONTAINER=<container> NNTPBENCH_NFS_NETWORK=<network> \
     NNTPBENCH_NFS_VERIFY_BINARY=/scratch/bin/nntpbench-linux \
     go test ./internal/benchmark -run LiveServer -v
   ```

   It takes the lease, mounts the export, moves bytes through it, validates the
   attestation and asserts that nothing is left behind. It is skipped when those
   variables are unset, so it never runs in an ordinary `go test ./...`.
7. `docker volume ls` and `docker ps -a` are unchanged after a suite: the
   session removes its own volumes, export subdirectory and lease.

### Limitations

- **Linux hosts only, in practice.** The image needs a host kernel with `nfsd`
  and runs privileged; the export must be a Docker volume, because no kernel NFS
  server can export the container's overlay filesystem. Docker Desktop's VM will
  usually run the server but has no `ifb` module, so it silently takes the
  policing fallback: usable for wiring checks, not for published numbers.
- A userspace server (NFS-Ganesha) would remove the privileged kernel
  dependency. It is not implemented here; the kernel server is what a NAS
  actually runs, and swapping it would change what is being measured.
- **`cpu_time` excludes NFS client kernel time for the `nfs` profiles.** The
  mount is performed by the host kernel on behalf of the Docker daemon, so the
  client container's cgroup counter does not see it. The caveat is copied into
  every NFS attestation; do not compare `cpu_time` across storage profiles.
- The native macOS and Windows lanes are `local` only. Mounting an export there
  would need the operator's own kernel to mount it as root, so a plan that pairs
  an `nfs-*` profile with a native target is refused when it is written.
- `queue-transition` is `local` only for the same reason its verifier walks the
  whole output tree: it is a duplicate-instance check, not a storage
  measurement.
- One run at a time. The server's lease is exclusive, and a second controller
  gets a refusal rather than a quietly shared link.

## What is measured

Every adapter renders and saves the client's configuration before starting it.
In the primary mode all three clients are driven through their public local
control API — Weaver's GraphQL service, SABnzbd `addfile`, NZBGet JSON-RPC
`append` — and each client image is `image@sha256:<digest>`. The fixture
password is passed only for fixtures whose manifest says encryption requires
it; no client gets a fixture-specific fast path, and that holds for the
container formats too — a client that has no reader configured for a `.tar.xz`
or a zip is a recorded DNF, not a lane the harness unpacks on its behalf. The
container log is kept in the run's config directory.

Per run the artifact records:

- `submission_to_terminal_nanoseconds` — **the primary timing**: from
  immediately before the API submission to the client's observed terminal
  state. `fixture_wall_clock_nanoseconds` (acceptance to terminal) and
  `processing_wall_clock_nanoseconds` (first observed active state to
  terminal) are secondary; a fixture that goes terminal before an active state
  is ever observed cannot establish a processing-only duration. Primary elapsed
  counters retain the monotonic clock before serialization. The terminal bound
  runs from the start of the last nonterminal request to the terminal response;
  the configured poll interval alone is not a measurement of that uncertainty.
- Independent output verification — every expected file must pass size and
  BLAKE3 checks or the run is ineligible. Verification runs after both
  timestamps and is not charged to any product; its duration is recorded
  separately.
- `cpu_time_nanoseconds` — Docker sequential lane: host-side cgroup reads
  bracket submission and terminal observation, without executing probes inside
  the measured container. CPU and perf teardown are separate. macOS lane:
  the launched process's user + system time
  from its wait status (`client_process` scope; the BSD wait path folds in a
  child the client waited for, such as its unpacker), never promoted to a
  whole-tree value. Windows lane: the client is placed in a job object and the
  counter sums OS-accounted user + kernel durations from `GetProcessTimes`
  over held process handles (`client_process_tree`, collector
  `windows-job-process-times`). The process starts suspended, joins accounting,
  then resumes. These durations can be coarse for short workloads; cycle counts
  divided by nominal frequency are not CPU time. A member that exited
  before its handle could be held makes the counter unavailable with a reason
  rather than a smaller number. Do not divide this cold-scope counter by the
  narrower primary wall clock. Under the `nfs`
  storage profiles this counter excludes NFS client kernel time, which the host
  kernel spends outside the client's cgroup; the caveat is recorded in every
  NFS attestation. `summarize` pairs this counter per stratum as `cpu_time`
  (see [7. Summarize](#7-summarize)).
- `device_write_bytes` — Docker lane: the container cgroup's own block-io
  write accounting, read host-side on the same bracketing pair as CPU time and
  summed across devices (`io.stat` `wbytes` on cgroup v2; the `blkio`
  `Write` rows of `blkio.throttle.io_service_bytes` or `blkio.io_service_bytes`
  on v1). It counts bytes submitted to the device, so it excludes writes still
  in the page cache when the run ended and includes writeback the kernel did
  for this cgroup during it — a measurement of the run's device traffic rather
  than of the client's `write()` calls. Native lanes record it `unavailable`
  with a reason. `summarize` pairs it per stratum as `device_write_bytes`.
- `container_runtime` — Docker lane: what the daemon says the container
  actually ran with, read back with `docker inspect` after it started — CPU
  quota and period or `--cpus`, the memory and pids ceilings, the network mode
  and the working directory's mount type, source and destination. A readback
  the daemon could not answer is recorded `unavailable` with its reason and
  never as an unlimited container. It is what lets a report state the
  containers were equal rather than assert it.
- `connections` — the server connection count the client was given. Every
  client in a lane gets the same one; recording it per client is what lets a
  report state that rather than assert it.
- `host_nic_receive` — the host's received bytes across the suite, from
  `/proc/net/dev` or `netstat -ibn`, loopback excluded. It is the
  real-provider leg's only independent witness, where nothing sits between the
  client and the internet to count what it pulled.
- `shaper_downstream_bytes` and `shaper_article_census` — shaped runs: the
  application bytes the shaper wrote to the client and, with a schema-3
  shaper, how many article requests the client sent, how many distinct
  message-ids they named and how many repeated one already requested in the
  run. `summarize` reports them per stratum as `transfer`.
- `instructions_retired` — Docker lane on native Linux: cgroup-scoped
  `perf stat -a -G … -e instructions` over the same interval, raw output kept as
  `config/perf-instructions.txt`. Where `perf` cannot attach (Docker Desktop,
  most macOS setups) and on native lanes it is recorded as `unavailable` with a
  reason — never as zero, never omitted. perf starts disabled, acknowledges
  enable/disable commands, and must report full running coverage; missing or
  multiplexed counts are unavailable. Per-job raw logs are retained.
- `peak_rss_bytes` — the high point, over the measured window, of the resident
  memory held by the client **and every process it starts**. The unpackers and
  par2 helpers SABnzbd and NZBGet shell out to are separate processes, so a
  figure scoped to the client alone would understate exactly the clients that
  delegate the most work. It is sampled, not read from a kernel high-water
  mark, because the same quantity has to be collectable on all three hosts:
  Docker lane, the container cgroup's anonymous total every 100 ms (v2
  `memory.stat` `anon`, v1 `memory.stat` `rss`, `client_container`); macOS lane,
  a `ps` walk of the client's subtree summed every 250 ms
  (`ps-process-tree-sampled`, `client_process_tree`); Windows lane, the working
  set of every member of the client's job object, from the same job the CPU
  counter uses (`client_process_tree`). Being sampled, it is a **lower bound** —
  a peak between two samples is missed — and it is the counter to compare
  across clients. Page cache is deliberately excluded: `memory.current` and
  `memory.peak` count the file cache a download writes, which is the host's
  memory, not the client's.
- `peak_rss_high_water_hint` — the platform's own free high-water mark, beside
  the sampled figure and never in place of it, because **it means a different
  quantity on each host**: the largest single reaped process on macOS
  (`ru_maxrss`, `client_process`), the sum of per-process peaks on Windows
  (`PeakJobMemoryUsed`, `client_process_tree`), and the whole container
  including page cache under cgroup (`memory.peak` /
  `memory.max_usage_in_bytes`, `client_container`). It is worth recording
  because it catches spikes the sampler slept through, and it is not
  comparable between lanes. `summarize` does not pair it. In a sequential drain
  it is recorded unavailable with a reason: a cumulative high-water mark cannot
  be attributed to one fixture among many.

  `summarize` pairs `peak_rss_bytes` per stratum as `peak RSS`, the same way it
  pairs `cpu_time` — and withholds the comparison, rather than failing it
  closed, when the two clients' collectors or scopes differ.

- `storage_profile` — where the client's intermediate and completion
  directories lived, with the link's fixed rate, burst and round trip. It is a
  stratum, not an annotation: `local` and `nfs-*` results are never pooled, and
  an NFS artifact without a valid `storage_attestation` is refused by the
  summarizer.
- `article_profile` — the article-size stratum the corpus was posted at, with
  its id and its decoded bytes per article. It is a stratum, not an
  annotation: `750k` and `384k` results are never pooled, and the size a plan
  declares is checked against the seeded NZB before a phase runs.
- `encoding` — how the fixture's bodies were encoded, `yenc` or `uuencode`.
  This one is a label on the comparison rather than a pairing key, because the
  uuencoded fixture is already its own stratum by fixture id.
- `server_link` — the NNTP link the client downloaded over: the aggregate
  egress rate and burst, and the fixed round trip (`rtt_micros`) the shaper
  added. The round trip is part of the stratum: a 1 Gbit result at 0 and at
  250 ms are different comparisons. A run with a round trip carries the
  shaper's `link_shaping` report in both attestation snapshots, with the
  delays re-read from `tc` at each.

Every counter carries its scope, collector and collector version, so results
compare like for like instead of treating an unavailable hardware counter as a
score.

## TLS policy

TLS and plaintext runs use the same articles, NZB, server limits and client
connection count. The server's generated CA is mounted into the Docker Weaver
and NZBGet runs and given to native launchers as an explicit path; those TLS
results are labelled `tls-ca-verified`.

SABnzbd is the explicit exception: its local-CA trust path is not reliable in
this harness, so its TLS adapter uses `ssl=1` with `ssl_verify=0` and its
results are labelled **`tls-unverified`**, never `tls-ca-verified`. This is
confined to the isolated benchmark network and measures encrypted transport,
not authenticated TLS; the setting appears in every rendered SABnzbd config and
result artifact. The label is reported on every comparison that includes
SABnzbd, but it is not part of the summarizer's pairing key: a `tls` block
pairs SABnzbd's `tls-unverified` run with Weaver's `tls-ca-verified` one, and
the report says so rather than leaving the pair unformed.


See [`configs/clients/baseline.json`](configs/clients/baseline.json) for the
cross-client baseline and
[`configs/adapters.example.json`](configs/adapters.example.json) for the
digest-pinned catalog shape.

## Real provider lane

Every other lane measures against the local `e2e-nntp` server through a shaper
whose link is declared and attested. The external stack instead downloads a
post that already exists on a real Usenet provider, over the internet, with the
same three clients, the same adapters and the same verification. It answers a
different question — how the clients behave against a production server and a
real path — and its results are never pooled with a shaped lane's: the run's
link is recorded as `external` (scope `external_provider`), which nothing else
produces.

### Import the post

A posted NZB becomes a fixture with `import-nzb`. Every file's size is read from
its yEnc subject, and the import refuses an NZB whose segment counts do not
match the article size it is imported at, so the phase's stratum is proven
rather than assumed. SABnzbd's public 1 GB test post was split at Nyuu's default
700 KiB articles, which is the `700k` stratum:

```bash
bin/nntpbench import-nzb --nzb test_download_1000MB.nzb \
  --id sab-test-1000mb --fixtures-root fixtures-external \
  --article-size 700k --class headline \
  --description "SABnzbd public 1 GB test download"
```

The fixture directory is created once and never overwritten.

### Pinned output

The payload of someone else's post is unknown until it is downloaded, so an
imported manifest expects no files. The first run that finishes pins its output
beside the manifest as `expected-output.json` — only the files the client
extracted (at least 1 MiB, not hidden, and not a file the post itself carried),
hashed with BLAKE3 — and every later run, whichever client, must reproduce it
exactly. The pin is written with exclusive creation and is never replaced; to
re-pin, move it aside deliberately. A run's verification records whether it
matched a pin (`pinned`) or wrote it (`pinned-here`).

### Provider settings

The provider lives in a `.env` beside the chain config (`provider_env`,
default `.env`); [`.env.example`](.env.example) lists the keys:

| Key | Meaning |
| --- | --- |
| `NNTP_HOST` | Provider host name, required |
| `NNTP_TLS` | Implicit TLS, default `true`; the external stack refuses `false` |
| `NNTP_PORT` | Default 563 with TLS |
| `NNTP_USERNAME`, `NNTP_PASSWORD` | Both or neither |
| `NNTP_CONNECTIONS` | Required; every client gets exactly this many |

An unknown or repeated key is an error, and on macOS and Linux a file readable
by other users is refused (`chmod 600 runs/.env`). The file is gitignored.
The external stack refuses every setting that would name a second provider —
`nntp_host`, ports, `username`, `password_file`, `ca_file`, `connections` —
and each phase gets only `--provider-env <path>` on its command line.

TLS is validated against public roots (`tls-public-roots`): Weaver uses its
bundled web PKI roots, SABnzbd runs with `ssl_verify = 3`, and NZBGet checks
certificates strictly against its own store — the `cacert.pem` shipped beside
the macOS daemon (`NATIVE_NZBGET_CERT_STORE` overrides it) or
`/etc/ssl/certs/ca-certificates.crt` in the Docker image
(`CLIENT_NZBGET_CERT_STORE`). No CA file is involved. Before building plans,
the chain opens one TLS connection with the host's trust store and reads the
greeting; it never logs in.

### The password

Clients write the provider password into their configuration, state and
sometimes logs, and those are kept as run evidence. The rendered audit
configuration is recorded with the password replaced by `<redacted>` (and
hashed in that form, so two accounts produce one configuration digest), and
when a run ends every file under its run or suite directory, except the
downloads, has each occurrence overwritten in place with the same number of
`*` bytes. The one exposure left is the Docker target: a container's
environment is passed on the `docker run` command line, so the password is
visible in the host's process list while a run is starting. Use a native target
or a host no one else is logged in to.

### Run it

```bash
cp .env.example runs/.env && chmod 600 runs/.env   # then fill it in
cp configs/chains/real-usenet.example.json runs/real-usenet.json
bin/nntpbench chain --config runs/real-usenet.json --dry-run
bin/nntpbench chain --config runs/real-usenet.json
```

The example measures `sab-test-1000mb` over TLS, three repetitions per client.
The target defaults to the host's native target on macOS and Windows and to
`docker-linux` elsewhere.

### Interleaved passes

A shaped lane's link is held still by a shaper this harness controls, so one
run per client in a randomized order gives every client the same conditions.
A real provider holds nothing still: its load, its routing and its retention
drift over the hours a leg takes, so a client measured only at the start is
measured against a different internet than one measured only at the end.

The external stack is therefore the one place in the harness that repeats a
client on a lane. A phase whose `plan_spec` sets `interleaved` runs the
declared client list forward, then reversed, then forward again — three passes
by default, `interleaved_passes` to change it — with nothing between the arms
but stopping the previous client. It is a repetition of the same shipped
product with the same shipped defaults, never a second tuning of it, and it is
refused on any other stack: the interleave replaces the randomization that is
a shaped lane's own defence, and using it there would quietly weaken them. An
interleaved leg's passes are its repetitions, so `repetitions` and
`interleaved_passes` cannot be declared separately and then disagree.

Setting `interleaved_summary` on the phase produces the leg's own summary
alongside any paired one it declares (see [7. Summarize](#7-summarize)):
per-client medians with min and max, every arm in run order with its local
start time, and the host NIC receive delta beside each arm's payload.

Each arm's NIC delta is read from the host's own interface counters —
`/proc/net/dev` on Linux, `netstat -ibn` on macOS, loopback excluded — before
and after the arm. It is a whole-host figure and therefore an upper bound on
one client's traffic, never a substitute for the client's own accounting;
both are reported and neither is derived from the other. A Windows host has
no counter this harness reads and records it unavailable with that reason.

`configs/chains/real-usenet.example.json` runs this way.

### What it cannot control

The internet path, the provider's load and its caches change between runs, and
nothing attests them. The plan's randomized, blocked order spreads that drift
across clients rather than removing it; treat a ratio from this lane as a
measurement of that session, repeat it at different times before relying on a
difference, and never compare its absolute times with a shaped lane's.

## Download-off

`nntpbench downloadoff` runs a corpus of real NZBs through Weaver and SABnzbd
on a real provider and compares what each client delivered. It reports
completion and speed, and its results are never pooled with a
shaped lane's or with the real provider lane's. No corpus is shipped: you
supply the NZBs.

### The corpus

A corpus directory holds `manifest.jsonl`, one JSON object per line, and the
zstd-compressed NZBs it names:

| Field | Meaning |
| --- | --- |
| `id` | 16 lower-case hex characters, unique in the manifest |
| `file` | The NZB's path inside the corpus, ending in `.nzb.zst` |
| `nzb_sha256` | SHA-256 of the decompressed NZB, checked before it is used |
| `size_bytes` | The release's size, which sizes its job timeout |

Other fields, such as `title`, `category` and `strata`, are descriptive and are
carried into the results.

### Run the corpus

The provider file is the one described under
[Provider settings](#provider-settings), and the adapter catalog is the one the
other lanes use. On `docker-linux`, `CLIENT_NETWORK` must name a Docker network
that can reach the provider.

```bash
go build -o bin/nntpbench ./cmd/nntpbench
bin/nntpbench downloadoff --corpus /scratch/corpus --out /scratch/runs/downloadoff \
  --adapters /scratch/runs/adapters.json --provider-env runs/.env
bin/nntpbench downloadoff-report --out /scratch/runs/downloadoff
```

The entries are shuffled by a recorded seed and split into two halves. Each
client takes a half as one full queue, in four phases, so each client goes
first on one half:

| Phase | Client | Half |
| --- | --- | --- |
| 1 | first of `--clients` | A |
| 2 | second | A |
| 3 | second | B |
| 4 | first | B |

A finished job's output is hashed with SHA-256 and then deleted. Each job's
timeout is `--job-timeout` (30 minutes) plus the release's size at `--min-rate`
(2 MB/s), and a run stops cleanly when the work volume falls below
`--disk-floor` (25 GiB).

Run the same command again to resume. The first interrupt ends the running
phase, keeping its finished jobs; a second one cancels what is in flight. The
work directory (`--work`, default `work` under `--out`) is emptied at start, so
never point it at a directory holding anything else.

| Option | Use |
| --- | --- |
| `--limit`, `--only` | Run part of the shuffled order |
| `--clients weaver` or `--clients sabnzbd` | Run one client alone, half A then half B; `--one-queue` gives it the whole order as one queue |
| `--baseline` | Compare a single-client run with a stored run of the other client, which is only read |
| `--only-missing-from` | Single client: plan only the entries a stored run has no row for |
| `--rerun`, `--rerun-ids` | Run chosen entries again for one client, recorded apart from the phases |
| `--exclude`, `--exclude-reason` | Never submit an entry, with the reason recorded |
| `--redo-harness-errors` | Run the entries whose result is a harness error again |
| `--connections` | Override the provider file's connection count for both clients |
| `--weaver-source` | Run Weaver built from a checkout in place of the published image, on a Linux x86_64 host with `docker-linux` only |

`bin/nntpbench downloadoff -h` lists every option.

### How entries are classed

Files are matched by size and SHA-256 and never by name, because the clients
rename obfuscated files differently. Only usable files count: archive volumes,
split parts and recovery files are intermediates, and release notes and
checksum files are sidecars.

| Class | Meaning |
| --- | --- |
| `both-complete-match` | Both clients completed with the same usable files |
| `both-complete-differ` | Both completed, and their usable files differ |
| `weaver-only`, `sab-only` | One client completed and the other did not |
| `both-failed` | Neither completed |
| `harness-error` | A client never reached an outcome; kept out of the matrix |
| `single-client` | One client ran; the report compares it with `--baseline` |

A job Weaver ends as a partial delivery does not count as completed and is
flagged `weaver-partial`.

### What a run keeps

| Path under `--out` | Contents |
| --- | --- |
| `run.json` | Seed, settings and their changes, exclusions and any source build |
| `outcomes.jsonl`, `results.jsonl` | One row per client and entry, and one comparison per entry |
| `rerun-outcomes.jsonl`, `rerun-phases.jsonl` | Reruns |
| `nzb-facts/` | What each NZB says about its own post |
| `profiles/` | Compressed logs and evidence for each phase, entry and rerun |
| `report.json` | What `downloadoff-report` printed |

The provider's password, host and account name are removed from the saved logs
and evidence. The results still name the corpus's releases.

The provider's load, the path and article availability change between phases,
as [What it cannot control](#what-it-cannot-control) describes.

## What this does not claim

- That any fixture mix is the statistical distribution of Usenet. That covers
  the container formats and the two article sizes as well: `384k` is in the
  matrix because it is a real and still-common size, not because some share of
  posts are at it, and a tar or zip lane is there because clients meet those
  shapes, not because they are common.
- That cross-posted groups are independent observations.
- That Docker / Linux, native macOS and native Windows telemetry can be pooled
  into one CPU or instruction ranking — target and collector scope stay
  first-class result dimensions.
- That a round trip injected by `netem` and one carried by the shaper in
  userspace are the same link. Both are attested and each is internally
  consistent; the mechanism is recorded per run and results taken under the two
  do not belong in one comparison.
- Any client result without its fixture manifest, client version or image
  digest, effective configuration, plan and output-hash record.
- That a client which does not finish a breadth format lacks the ability in
  general. It means the pinned image, as configured from the shared baseline,
  did not produce the expected output — NZBGet has an `UnrarCmd` and a
  `SevenZipCmd` and nothing for tar, xz or zip, so those lanes are expected to
  DNF for it. The result records what happened; it is not a statement about
  what the product could do with a different configuration.
- That the zip64 and streamed lanes say anything about in-stream zip handling.
  Weaver extracts zip after the download completes, so those fixtures measure
  the download and a post-download extraction, and a client's zip64 or
  data-descriptor support is read from whether the expected payload appeared,
  never assumed from its version.
- That the client matrix is exhaustive; clients outside the catalog are simply
  not measured.
- That a client refusing a submission is a harness failure. nzbfast parks an
  identical queued NZB as a held duplicate instead of running it; the harness
  classifies that refusal as that client not finishing the fixture, with the
  refusal recorded against it, so the phase still produces a result for every
  other client. It is a client outcome, reported as one.
