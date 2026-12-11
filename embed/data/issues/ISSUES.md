# Issue-to-symbol mining, run 2 (data/issues)

Status: mining finished (750/750 repositories `done`), decontamination finished on 2026-12-10 (run 3, after two code fixes, see §6).
Every count below is read from `repos.json`, `cache/`, `stats.json` or the output files, not estimated.
The FocusBench test split was never loaded as text: `build_data.build_decontam_index` streams it, hashes it (SHA-256 plus MinHash) and discards the text.

## 1. Repositories

Source: `repos.json` (750 entries, all `status: done`; pinned HEAD per repository).

| Language | Train repos | Dev-large repos | Total |
| --- | ---: | ---: | ---: |
| Go | 135 | 15 | 150 |
| Python | 135 | 15 | 150 |
| TypeScript | 135 | 15 | 150 |
| JavaScript | 135 | 15 | 150 |
| Rust | 135 | 15 | 150 |
| **Total** | **675** | **75** | **750** |

Selection (from `mine_issues.py select`): non-fork, not archived, at least 200 stars, source size at most 200 MB, at least 50 merged pull requests that close an issue of the same repository, and a licence in {MIT, Apache-2.0, BSD-2-Clause, BSD-3-Clause, ISC, Unlicense, MPL-2.0}. The 8 FocusBench repositories and their forks are excluded (`EXCLUDED`). Dev-large is 10% per language, chosen by a fixed rule.

Licence counts (repository licence as reported by GitHub):

| SPDX | Train (675) | Dev-large (75) | All (750) |
| --- | ---: | ---: | ---: |
| MIT | 401 | 42 | 443 |
| Apache-2.0 | 224 | 25 | 249 |
| BSD-3-Clause | 19 | 4 | 23 |
| BSD-2-Clause | 14 | 0 | 14 |
| MPL-2.0 | 13 | 2 | 15 |
| Unlicense | 3 | 1 | 4 |
| ISC | 1 | 1 | 2 |

Note: `repos.json` has 14 BSD-2-Clause repositories in train and none in dev-large. MPL-2.0 is a file-level copyleft licence: it is in the allow-list, but its files need attribution and source-availability care if redistributed. Owner decision pending on keeping MPL-2.0 in the training set.

## 2. Counts: raw and after decontamination

Raw = `cache/pairs/*.jsonl.gz` (train) and `cache/holdout/*.json.gz` (dev-large), written by the mining stage. After = `stats.json` of run 3 (2026-12-10 21:45 UTC), and the output files.

### 2a. Training pairs (train repositories)

One row = one (issue query, positive symbol, same-repository negatives). Negatives are changed-file neighbours (`MINED_CAP`-style pool of up to 30 per row).

| Language (repository) | Raw rows | After decontam | Dropped rows | Raw queries | After queries |
| --- | ---: | ---: | ---: | ---: | ---: |
| Rust | 40,306 | 40,306 | 0 | 25,002 | 25,002 |
| TypeScript | 34,838 | 34,837 | 1 | 22,314 | 22,314 |
| Python | 30,383 | 30,375 | 8 | 19,149 | 19,148 |
| Go | 27,786 | 27,785 | 1 | 17,106 | 17,106 |
| JavaScript | 21,448 | 21,448 | 0 | 13,932 | 13,932 |
| **Total** | **154,761** | **154,751** | **10** | **97,503** | **97,502** |

Total negatives: raw 4,072,831 rows' negatives; after 4,072,057 (774 removed: 497 by decontamination, 277 belonging to the 10 dropped rows). Rows with zero negatives: 1,793 raw and 1,793 after (these had none in the mining output; decontamination did not create them). Repositories with at least one row: 670 of 675 (5 train repositories produced no row after the PR filters).

Query source (per row, after decontam): `issue_title` 135,720 rows; `issue_title+body_sentence` 19,031 rows. Per query in the mining stats (raw): `issue_title` 85,873; `issue_title+body_sentence` 11,630.

### 2b. Decontamination hits, by source

Index: exact SHA-256 plus 128-permutation MinHash (18 bands x 7 rows, verified Jaccard at least 0.80). Sources: MTEB(Code, v1) (12 local corpora, 2,894,192 raw rows, 2,896,846 unique texts), FocusBench dev (10,602 raw rows, 28,556 unique hashes), FocusBench test (hash-only; 8,940 raw rows, 24,380 unique hashes). Index built in 70.7 s.

| Object | Matched source | Method | Count removed |
| --- | --- | --- | ---: |
| query (train) | any | — | 0 |
| positive symbol (train) | MTEB | MinHash | 10 rows |
| negative symbol (train) | MTEB | MinHash | 472 |
| negative symbol (train) | FocusBench dev | MinHash | 16 |
| negative symbol (train) | FocusBench test (hash-only) | MinHash | 9 |
| dev-large query | any | — | 0 |
| dev-large corpus symbol | MTEB | MinHash | 2 |
| dev-large corpus symbol | FocusBench test (hash-only) | MinHash | 2 |

No exact (SHA-256) match occurred in any object. All hits were near-duplicates at Jaccard at least 0.80. Decontamination therefore removed 0.02% of negatives. The low rate is measured, not assumed: issue text and mined symbols rarely duplicate the MTEB corpora.

### 2c. Dev-large (held-out repositories, `devlarge_*`)

| Item | Raw | After decontam |
| --- | ---: | ---: |
| queries | 9,119 | 9,119 (of which 7,990 `issue_title`, 1,129 `issue_title+body_sentence`) |
| qrels | 13,856 | 13,856 (all with query and corpus present) |
| corpus symbols | 328,017 | 328,013 |

Positive corpus documents present: 9,046 unique. Query languages: TypeScript 3,137, Python 2,816, Go 1,528, Rust 1,181, JavaScript 457.

### 2d. Run 4 (2026-12-10): decontamination source 4 added

Sections 2a and 2b above are run 3, before source 4. The current figures are in `data/issues/stats.json` (generated 2026-12-10 19:33 UTC; `mine_issues.py decontam --workers 4`; 323.6 s wall; index build 117.3 s; main process peak RSS 13.0 GB).

Source 4 is the run-2 dev-large corpus (with the FocusBench-dev variants) and queries. Train objects are checked against sources 1 to 4. Dev-large objects are checked against sources 1 to 3 only (`check(text, ignore_source=4)`), because a dev-large text would otherwise match itself.

| Item | Run 3 | Run 4 |
| --- | ---: | ---: |
| train pairs after decontam | 154,751 | 154,691 (70 dropped: 33 positives, 37 queries) |
| train queries after decontam | 97,502 | 97,470 |
| train negatives removed | 497 | 3,721 (MTEB 472; dev-large 3,231 = 784 exact + 2,447 MinHash; FocusBench dev 16; FocusBench test 2) |
| dev-large queries / qrels / corpus | 9,119 / 13,856 / 328,013 | 9,119 / 13,856 / 328,013 (unchanged) |

FocusBench test negatives fell from 9 to 2 because exact lookups run before MinHash: 7 negatives that match both FocusBench test and dev-large exactly are now counted as dev-large. The total removed is unaffected by the attribution.

`train.parquet` was rewritten by run 4 (416,859,720 bytes, 154,691 rows).

## 3. Method

- Queries are built as in `bench/build_focusbench.py`: the human-written issue title, plus the first sentence of the body when the title is shorter than the minimum query words. Issues that close more than 3 symbols or whose text duplicates another are dropped.
- Positives: changed symbols of merged pull requests linked to an issue. A PR is kept only if it changes 1 to 3 symbols (`MIN_SYMBOLS` 1, `MAX_SYMBOLS` 3), its merge commit is an ancestor of the pinned HEAD, and it has at most 40 changed files and 6,000 diff lines.
- Symbol resolution: a symbol present in the PR base is resolved at the parent commit ("parent"); a symbol present only after the PR is resolved at the merge commit ("merge"). `pr_positives` uses `setdefault` on the parent side first, so a modified symbol (present on both sides) is resolved at the parent commit, and a newly introduced symbol at the merge commit. This matches `build_focusbench.py`.
- Base commit (`choose_base`, `bench/build_focusbench.py`): for a merge commit with two or more parents, the first parent. For a single-parent (squash or rebase) merge, the candidates are `merge~1` and `merge~n` (n = commit count of the PR); the first candidate whose `git diff --name-only` equals the PR changed-file count is used. If n is 1, `merge~1` is used. Otherwise the PR is dropped as `ambiguous_base`.
- Negatives: same-repository, same-file neighbour symbols (`build_negatives`), at most 30 per positive. Dev-large negatives are not used; dev-large is the full HEAD corpus of its repositories.
- Symbol text: built by the FocusBench builder (`BODY_LINES` = 40: signature, doc, first 40 body lines). Compatibility with guardd's `format_guardd_symbol` was not re-verified in this step.

## 4. Licence and provenance note

- Code: every training and dev-large symbol comes from a repository with a permissive licence on the allow-list above (MPL-2.0 is file-level copyleft, see §1). Attribution is recorded per row by `repo` and `pinned_head`.
- Issue text (titles and bodies) is user-generated content published on GitHub under GitHub's Terms of Service and the authors' posting; it is not covered by the repository licence. Using it to train a model that is published is a risk the owner must accept or reject explicitly. The 97,502 queries and dev-large queries contain personal names and URLs that were not removed.
- Decision needed from the owner before any release: whether issue text may be used for a published model, and whether MPL-2.0 repositories stay in the set.

## 5. Files

| File | Rows | Size (bytes) |
| --- | ---: | ---: |
| `train.parquet` (zstd, large_list negatives) | 154,751 pairs | 416,974,270 |
| `devlarge_queries.jsonl` | 9,119 | 1,821,689 |
| `devlarge_qrels.jsonl` | 13,856 | 1,901,818 |
| `devlarge_corpus.jsonl` | 328,013 | 297,689,932 |
| `stats.json` | — | — |

`train.parquet` is read with pyarrow in full (verified 2026-12-10). The previous run wrote `negatives` as `list<string>`, whose text exceeds 2 GiB in one Arrow chunk and cannot be read back; see §6.

## 6. Processing history (what was changed and why)

1. Attempt 1 (`runs/issues-mine/decontam-attempt1-killed.log`): killed by me after the index was built. Reason: the holdout step would have raised `KeyError: 'query'` (holdout queries carry `text`), and available RAM was 8 GB with 8 workers.
2. Run 2 (`runs/issues-mine/decontam-run2.log`): completed, but the `negatives` column could not be read back (above). `stats.json` from this run was overwritten by run 3.
3. Run 3 (`runs/issues-mine/decontam.log`, 6 workers, 215 s wall, index 70.7 s): the code changes below are in place and this run produced the files above.

Code changes in `mine_issues.py` (`cmd_decontam`, `decontam_holdout_chunk`, `write_train`): the holdout queries are wrapped with `query` (the `text` key is copied into it, as `prepare_data.py` already did), so the holdout step no longer raises; the stats keys now name the matched source and method (e.g. `negative_removed_mteb_minhash`); negatives are written as `large_list<large_string>`. `run2/prepare_data.py` uses the same contract for these functions and reads none of the renamed stats keys (verified: compiles, contract unchanged).

Raw mining errors: `runs/issues-mine/mine.log` contains 7 "error" lines (for example lazygit, cli/cli, gitleaks, yt-dlp, influxdata/telegraf, prometheus/node_exporter). All 750 `cache/meta/*.json` files end with `status: done`, so these repositories were retried later. Not re-verified repository by repository.

## 7. Reproduce

```sh
cd embed
mine_issues.py select            # writes repos.json
mine_issues.py mine --workers 6  # per repository, resumable
mine_issues.py decontam --workers 6
```
