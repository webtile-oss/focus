# Training Data Card (`embed/data/`)

Built: `2026-12-09T19:37:07+00:00` (FULL build, wallclock 624.0s).

## Source Shards (CornStack, Apache-2.0)

Total compressed size: **28.49 GB** (decimal; cap 30.00 GB) across 25 pinned shards.

| Language | Dataset | Pinned SHA | Shards | Compressed GB |
| --- | --- | --- | ---: | ---: |
| go | `nomic-ai/cornstack-go-v1` | `570a654bad26af77c7a9f8d719ff3549105da5f9` | 8 | 8.731 |
| java | `nomic-ai/cornstack-java-v1` | `3b34339f3bbdcc7b007f871d743f2c146a057364` | 3 | 2.362 |
| javascript | `nomic-ai/cornstack-javascript-v1` | `179dba47cff12683ca12d8f6e4c7c37dff0d4d77` | 6 | 7.805 |
| php | `nomic-ai/cornstack-php-v1` | `2a026ddb5edbd8b400ed418c91ad4f6b2c0517ee` | 1 | 1.102 |
| python | `nomic-ai/cornstack-python-v1` | `25fb04bd3537983a622d01104a967a5a7f9eaef8` | 6 | 7.875 |
| ruby | `nomic-ai/cornstack-ruby-v1` | `292224632eef89f93a337e85a09be564c4d2d1ce` | 1 | 0.612 |

## Decontamination

Exact 128-bit SHA-256 on whitespace-normalized lowercase text + 128-perm MinHash LSH (18 bands x 7 rows, 5-gram token shingles, verified Jaccard >= 0.8).
Indexed: **2,949,782** unique exact hashes and **2,937,116** MinHash signatures from:
- All 12 MTEB(Code, v1) local snapshots (including `CodeEditSearchRetrieval` train split): 2,894,192 raw rows (2,896,846 unique text/title/context entries hashed).
- FocusBench dev: 10,602 raw rows (28,556 unique full+body entries hashed).
- FocusBench test (hash-only, SHA-256 verified against `bench/focusbench-test.sha256`, zero text printed or retained): 8,940 raw rows (24,380 unique full+body entries hashed).

| Filter | Rows Dropped |
| --- | ---: |
| Raw rows scanned | 1,575,596 |
| Too short / bad JSON | 7,755 |
| Duplicate positive (within / across shards) | 295,909 |
| Decontam MTEB(Code, v1) exact SHA-256 | 25,210 |
| Decontam MTEB(Code, v1) MinHash >= 0.80 | 23,521 |
| Decontam FocusBench dev exact SHA-256 | 5 |
| Decontam FocusBench dev MinHash >= 0.80 | 22 |
| Decontam FocusBench test exact SHA-256 (hash-only) | 13 |
| Decontam FocusBench test MinHash >= 0.80 (hash-only) | 6 |
| Extra candidate negatives dropped by decontam | 30 |

## Symbol Formatting & Docstring Dropout

Every positive and candidate negative is parsed with `tree-sitter` into the exact `guardd` symbol format (`<path> <kind> <name>\n<signature>\n<doc>\n<first 40 lines of body>`).
- Tree-sitter parsed cleanly: **1,453,227** / 1,453,250 (100.00%).
- Deterministic 50% docstring dropout applied to train rows: **583,126** / 1,166,704 (49.98%).
- Train positives that contained a raw doc comment before dropout: **500** (0.04%).

## Output Splits

- `train.parquet`: **1,166,704** rows (314.9 MB), mean CornStack candidate negatives in pool: **11.34** (99.41% with >= 4).
- `val.parquet`: **10,000** rows (2.7 MB), strictly document- and query-disjoint from train.
- `docs.parquet`: **1,209,003** unique formatted symbols (209.8 MB), including 32,299 extra non-positive CornStack negatives.

### Language Distribution (`train.parquet`)

| Language | Train Rows | Share | Val Rows |
| --- | ---: | ---: | ---: |
| go | 364,043 | 31.20% | 3,200 |
| java | 132,912 | 11.39% | 1,200 |
| javascript | 288,000 | 24.68% | 2,400 |
| php | 45,749 | 3.92% | 400 |
| python | 288,000 | 24.68% | 2,400 |
| ruby | 48,000 | 4.11% | 400 |
