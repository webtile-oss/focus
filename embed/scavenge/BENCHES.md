# Webtile Scavenge: TrackBench, SearchBench and the run 3 data mix

Status: design, 2026-12-11. Joxo task 33ff73dc. Nothing here has been trained. The pilot numbers in sections 1.7 and 2.7
were measured on this Mac on 2026-12-11 with the harness and briefs named there; they size the benchmarks and expose
label problems, and they are not product results.

> **Note added 2026-12-11 (owner: `embed/PLAN-RUN3.md` is the source of truth).** The "run 3" in this file is a
> multi-task run for Focus, Track and Search. It is **not** the run 3 of `embed/PLAN-RUN3.md`, which trains one model
> (embeddinggemma-2 base, 271M) on FocusBench-domain and MTEB(Code) data only, with no Track or Search training data and
> no TrackBench or SearchBench gate. Where this file conflicts with that plan, the plan wins: the 65M parameter limit is
> replaced by "comfortably under 0.3B", the Raspberry Pi 5 bar is deferred, and the 48M starting model is replaced by the
> run 3 model (`CONTRACT.md` section 0). The benchmark designs and the Track and Search findings here remain valid for a
> later multi-task run.

A multi-task run 3 (one Webtile Scavenge model for Focus, Track and Search) cannot be judged with FocusBench alone. This
file specifies the two missing benchmarks and the training data that run 3 would add. The feasibility question itself is
in `STUDY.md`; naming and runtime are in `CONTRACT.md`.

Rules shared with FocusBench (`bench/README.md`, `PLAN.md` revisions 5 to 9):

- Split by repository (or by query for SearchBench), dev and locked test. Tune only on dev. Read test once per model with
  `--final`.
- Paired bootstrap 95% confidence intervals for every difference that decides anything.
- Benchmark repositories are strictly disjoint from the 8 FocusBench repositories, the 750 mined repositories
  (`data/issues/repos.json`: 675 train, 75 dev-large) and their forks.
- Every text in a benchmark enters the decontamination index (section 3.4) before any training data is built.

## 1. TrackBench

### 1.1 Question it answers

Does an opt-in semantic tier in Webtile Track (Tier 3b) find the right Pattern Card for symptoms that Track's
deterministic tiers miss because the words differ, and does it do so without breaking Track's promise to stay silent on
failures it has never seen?

### 1.2 Units: real Pattern Cards from Track's own miner

Cards are produced by `webtile-track mine --git` at a pinned commit of each benchmark repository, at the pinned Track
commit. These are the cards Track builds for a user on day one, so the text distribution (titles, masked error lines,
symbols, files, structural root-cause proxies, fix summaries) is the production one. No card is written by hand or by a
model.

The text the model embeds for a card is the same concatenation Track indexes in FTS5 (title, signature fields,
`root_cause`, `fix_pattern`), serialised in a fixed field order defined once in Track's code and shared by the bench and
the runtime.

### 1.3 Queries and labels

| Set | Query text | Positive | What it measures |
| --- | --- | --- | --- |
| `issue` | Title of the issue closed by the PR that contains the card's fix commit; title plus the first sentence of the body when the title has fewer than 5 words | The card(s) mined from that fix commit (several cards with one `patch_id` are all positive) | Paraphrase and lexical-gap recall: users describe symptoms, commits describe fixes |
| `error` | The first fenced block of the issue body that matches an error pattern (`error`, `panic:`, `Traceback`, `Exception`, a compiler code such as `TS2345` or `E0382`), cut to 600 characters | Same as `issue` | The hook path: Track's `post` hook queries with real failing output |
| `pr` (control) | The PR title | Same | Near-lexical control. A semantic tier must not lose here |

The issue-to-PR-to-commit links are resolved with GitHub's `closingIssuesReferences`, the same linkage FocusBench uses.

### 1.4 Unseen sets (silence)

Track's hooks must emit nothing when no card applies. Three unseen sets, all scored as the share of queries answered
with `status: "none"` and zero cards:

1. `open`: titles of open bug issues at the pinned commit (label `bug`, or all open issues when fewer than 10 carry it).
   These failures have no fix, so they have no card.
2. `temporal`: build the store only from commits before a cut-off date per repository; query with the `issue` set of
   fixes merged after it. A query counts as unseen only if no pre-cut-off card shares its `patch_id`, `fp_app` or
   `diag_code`.
3. `cross`: `issue` queries from the other benchmark repositories.

`temporal` is the main silence number: it is the realistic case of a new bug in a project that already has history.

### 1.5 Repositories

24 repositories, 6 per language (Go, Python, TypeScript or JavaScript, Rust), permissive licences, split by repository
into 12 dev and 12 test. A repository is admitted only if a mining probe at its pinned commit yields at least 20 cards
whose fix PR closes an issue (the pilot in 1.7 found 17 to 26 among the newest 150 cards). The pilot's `go-chi/chi`,
`date-fns/date-fns` and `casey/just` become dev repositories; `fastapi/typer` is excluded until Track mines emoji-prefixed
fix commits (1.7, item 5). The others are chosen with the same disjointness check (name and fork network against
FocusBench and `repos.json`) and recorded with pinned commits in `bench/trackbench-repos.json` before any query is built.

### 1.6 Metrics and the calibrated cut-off

Per set and language: Recall@1, Recall@3 and MRR@3 (Track returns at most 3 cards), `found_rate`, silence on `open`,
`temporal` and `cross`, Tier 3b latency (p50 and p95) and the extra resident memory of the sidecar.

Two operating modes are scored separately:

- **Gap filler:** Tier 3b runs only when tiers 1 to 4 return nothing. Its best card is returned only if its cosine is at
  least the threshold `τ`.
- **Fused:** Tier 3b results join Track's RRF (k = 60) with the other tiers, then the existing trust, freshness and
  IDF-mass cut-offs apply, plus `τ`.

`τ` is chosen on dev only: the largest Recall@1 on `issue` and `error` such that the Wilson 95% lower bound of `temporal`
silence is at least 0.95 and `open` silence is at least 0.95. It is stored in the model manifest
(`thresholds.track_tier3b_cosine`, see `CONTRACT.md` 2.2) and is fixed before the test split is read. A model version
without a calibrated `τ` cannot be enabled in Track.

Pass mark for shipping Tier 3b: on test, Recall@1 on `issue` improves over tiers 1 to 4 alone with a 95% CI above zero,
Recall@1 on `pr` does not drop (CI lower bound above -1 point), and `temporal` silence keeps a Wilson lower bound of at
least 0.95.

### 1.7 Pilot (measured on this Mac)

Method: brief `laneT` (executed by a Haiku 5.5 worker, analysed here), files in `results/pilot-track/`. Track at commit
`cb3316c`, built with `CGO_ENABLED=0`, every command in `--standalone` mode with isolated XDG directories. Four
repositories, all absent from FocusBench and `repos.json` (`disjoint.json`), full clones on 2026-12-11. `mine --git
--max-commits 3000`; for the 150 newest cards with a fix commit, PR and closing issue resolved through `gh`; each linked
card queried with `lookup --limit 3` using the issue title (plus the first body sentence when the title has fewer than 5
words) and, as a control, the PR title.

| Repository | Commits scanned | Cards | Cards checked | With a PR | With a closing issue |
| --- | ---: | ---: | ---: | ---: | ---: |
| `go-chi/chi` (Go) | 784 | 88 | 88 | 70 | 18 |
| `fastapi/typer` (Python) | 1,812 | 0 | 0 | 0 | 0 |
| `date-fns/date-fns` (TypeScript) | 2,451 | 398 | 150 | 82 | 17 |
| `casey/just` (Rust) | 2,025 | 169 | 150 | 149 | 26 |

Retrieval with Track's tiers 1 to 4, 61 linked cards pooled:

| Query | Recall@1 | Recall@3 | MRR@3 | `found` returned |
| --- | ---: | ---: | ---: | ---: |
| Issue title (`issue` set) | 0.26 | 0.28 | 0.27 | 0.41 |
| PR title (`pr` control) | 0.51 | 0.64 | 0.57 | 0.80 |

Per repository, `issue` Recall@1 was 0.44 (chi), 0.31 (just) and 0.00 (date-fns; its `pr` control was also 0.00).

Silence: 114 of 150 open-issue titles (0.76) and 180 of 183 cross-repository queries (0.98) returned `none`. No
repository had issues labelled `bug`, so the open set used all open issues.

Card contents: every mined card has `files`, `category`, `root_cause` and `fix_pattern`; `symbols` is present in 88% of
chi's cards, 35% of just's and 27% of date-fns'. `error_pattern` is empty and `diag_code` absent in all 655 mined cards.
The text Track indexes per card (title, error pattern, root cause, fix pattern) has a median of 182 to 229 characters.

What the pilot changes in the design above:

1. **There is headroom, and it is the lexical gap.** The same cards are found twice as often from the PR title (0.51
   Recall@1) as from the issue title (0.26). That gap is what Tier 3b is for. The numbers rest on 61 queries (16 and 31 hits); the
   Wilson 95% intervals are 0.17 to 0.38 and 0.39 to 0.63, so they size the benchmark rather than settle anything.
2. **The `error` set has no error text to match.** Git-mined cards carry no error pattern, so an error-output query can
   reach them only through file, symbol and fix wording. The `error` set stays, but its positives are restricted to cards
   that hold an error pattern (recorded or hook cards) once TrackBench gains a replay source for them; until then it is
   reported separately and not part of the pass mark.
3. **Open issues are a noisy silence set.** Spot checks of chi's open-issue hits (for example "Broken chi.URLParam return
   empty string" returning a URLParam fix card) show that some hits are plausibly related cards, not false alarms. The
   `temporal` set (1.4) stays the main silence number. A hit on the `open` set counts as a false alarm only after the
   returned card is judged unrelated, using the same two-judge procedure as SearchBench's `graded` set.
4. **Yield sets the repository count.** 17 to 26 issue-linked cards per repository among the newest 150. With all cards
   considered, the estimate is about 25 per repository, so 300 `issue` queries per split need about 12 repositories per
   split, 24 in total (section 1.5 reflects this).
5. **Track's miner misses emoji-prefixed fix commits.** `fastapi/typer` produced no cards from 1,812 commits although
   127 subjects contain "fix" or "bug": they start with gitmoji ("🐛 Fix formatting in ..."), and Track's
   `reFixSubject` (`internal/miner/git.go`, line 60) accepts only an optional `type(scope):` prefix before the keyword.
   This is a Track defect, filed separately; until it is fixed, TrackBench excludes repositories whose fix commits use
   that convention.

## 2. SearchBench

### 2.1 Question it answers

Does re-ranking webtile-search's fused result pool with Webtile Scavenge raise NDCG@10 over the deterministic weighted
RRF (`docs/SPEC.md` section 5.2 of webtile-search), and at what CPU cost per query?

### 2.2 Frozen pools

The web changes daily, so rankers are compared on frozen pools. For each query, webtile-search runs once at a pinned
commit with the maximum of 50 results; the full JSON (results, `sources[]`, engine statuses) is stored. Every ranker is
then scored offline on the same stored pool. A pool is never re-fetched for a rerun. Pools are rebuilt only for a new
benchmark version.

The reranker sees what the `fusion.Reranker` seam sees: the query and, per candidate, title and snippet (at most 320
snippet characters by default).

### 2.3 Queries and labels

| Source | Query | Relevance labels | Licence of the text |
| --- | --- | --- | --- |
| `so` | Title of a Stack Overflow question from 2023 or later with an accepted answer, tags `go`, `python`, `typescript`, `rust` | Graded by URL match against the primary-source URLs (documentation, package registries, GitHub) linked from the accepted answer: 2 exact, 1 same repository or path prefix, 0 otherwise (section 2.7) | CC-BY-SA 4.0; used for evaluation only, with attribution in the bench card, never for training |
| `issue` | Issue titles from the TrackBench repositories in which a maintainer's reply links to documentation | Graded the same way against the linked documentation URLs | Repository's own terms, evaluation only |
| `graded` | 200 queries sampled from both sources | Graded 0 to 3 on the top 20 of the union of all rankers' outputs, judged blind by two independent model judges with disagreements of 2 or more points resolved by a third; reported separately and labelled model-judged | Same as the source |

Positive URLs and candidate URLs are compared after the same canonicalisation (https, lowercase host without `www.`, no
trailing slash, no query, no fragment). The page of the question itself is removed from its own pool.

Split: by query, 50% dev and 50% test, stratified by source and tag, with a fixed seed.

### 2.4 Rankers compared

1. Deterministic RRF as shipped (baseline).
2. Scavenge bi-encoder: cosine between the query and `title + "\n" + snippet`.
3. RRF of 1 and 2 (k = 60).
4. Linear blend of z-scored RRF score and z-scored cosine, weight tuned on dev.
5. Reference cross-encoder: `cross-encoder/ettin-reranker-32m-v1` (Apache-2.0, 31.9M parameters, ettin-encoder-32m
   base). This tells us how much a pair model of the same size would add, which `STUDY.md` needs.

### 2.5 Metrics

NDCG@10 and MRR@10 on queries whose pool holds at least one positive ("answerable"), the share of answerable queries
(pool recall, which no reranker can change), all with paired bootstrap CIs against ranker 1. CPU cost per query is the
sidecar's measured time for one query plus the pool's candidates (section 4 of `CONTRACT.md` gives the method), and its
resident memory.

### 2.6 Size

At least 400 answerable queries in test, so that a 2-point NDCG@10 difference has a CI narrower than plus or minus 2
points (estimate from the pilot's per-query variance; recomputed on the dev split before test is built).

### 2.7 Pilot (measured on this Mac)

Method: brief `laneS` (executed by a Haiku 5.5 worker, analysed here), files in `results/pilot-search/`. 100 Stack
Overflow questions (25 per tag, sorted by votes, created 2023-01-01 or later, accepted answer present); 50 of them link
at least one primary-source URL from the accepted answer. Each of the 50 titles ran once through `webtile-search search
-standalone -json -max-results 50` at webtile-search commit `0c45896`, from this Mac on 2026-12-11, one query every 6 s.

| Measure | Value |
| --- | ---: |
| Questions with at least one positive | 50 of 100 |
| Result status | `partial` for all 50 |
| DuckDuckGo (the default web engine) | `blocked` on all 50 ("HTTP 202 anomaly/block") |
| Other engine statuses | mwmbl `ok` 37, `empty` 13; stackexchange `ok` 9; github `ok` 1, `empty` 9; crates `ok` 2; npm `ok` 1, `error` 1 |
| Candidates by engine (after removing the question's own page) | mwmbl 494, crates 43, npm 24, stackexchange 9 |
| Pool size p50 / p90 / max | 4 / 43 / 50; 13 pools empty; 34 of 50 below 10 |
| Candidate text length (title + snippet) p50 / p90 | 213 / 221 characters |
| Pools containing an exact positive URL | 0 of 50 |
| Pools with a candidate on a positive's host / same GitHub repository / path prefix of a positive | 14 / 4 / 1 of 50 (`relaxed-match.json`) |

The DuckDuckGo block is not specific to webtile-search: a plain `curl` from the same machine with a browser user agent
also received HTTP 202 at the same time. It is an IP or network level block on this Mac's connection.

What the pilot changes in the design above:

1. **Pools must come from a working web lane.** With DuckDuckGo blocked, the pools are small and mostly from mwmbl's
   independent index, which holds almost no primary documentation. No ranker can lift a page that is not in the pool, so
   pool recall is reported next to every NDCG number, and pools are built only on a connection where `webtile-search
   doctor` reports the web lane healthy, or with a SearXNG instance configured as Tier C. The pool build records every
   engine's status, and a benchmark version whose pools have a `blocked` web lane on more than 10% of queries is rebuilt.
2. **Exact-URL labels are too strict for link-derived positives.** Answers link specific pages (a handbook section, a
   file in a repository), while engines return neighbouring pages. Labels become graded: 2 for an exact canonical
   match, 1 for the same GitHub repository or a documentation path that is a prefix or an extension of the positive's
   path, 0 otherwise. NDCG@10 uses these gains. The `graded` model-judged set (2.3) stays as the cross-check.
3. **Candidate text is shorter than the cap.** Median 213 characters (about 55 tokens) here, against the 400-character
   cap. The Search cost estimates in `STUDY.md` use both figures.

## 3. Training data plan for run 3

Run 3 exists only if `STUDY.md`'s go/no-go criteria are met. This section fixes what it would add, so that the
decision does not wait on data design.

### 3.1 Track pairs (from the existing 675 train clones)

- Source: the 675 bare clones already at `/home/bokroxy/.local/state/pi/embed-repos` (nobara pc), at the pinned commits
  in `data/issues/repos.json`. No new clones.
- Cards: `webtile-track mine --git --max-commits 3000` per clone, in Track's standalone mode, with a fixed Track commit.
- Queries: the issue titles (and first body sentences) already fetched by `mine_issues.py` for Focus; the PR-to-issue links
  in `data/issues/cache/` are reused, so this costs no new GitHub requests. Error-block queries are extracted from the
  same cached issue bodies as in 1.3.
- Pairs: (query, card text) for every card whose fix commit belongs to a PR that closes the issue.
- Hard negatives, positive-aware filtered as in run 2 (`build_targets.py`, threshold 0.95 with the `REF_GUARD`):
  - same repository: Track's own Tier 3 BM25F top 8 for the query, minus the positives;
  - same error class, other repositories: cards with the same `signature.category` or the same `diag_code` family;
  - temporal: cards from fixes older than the positive in the same files.
- Expected volume: the pilot's yield per repository (section 1.7) times 675, before decontamination.

### 3.2 Search pairs (permissive sources only)

| Source | Pair | Licence position | Use |
| --- | --- | --- | --- |
| Issue comments in the 675 repositories that link to documentation | (issue title, title and first 320 characters of the linked page fetched with Webtile Scrape) | Issue text: same basis as the Focus mining (owner decision D2). Page text: only from documentation sites with permissive licences (Go, Python, Rust and Node documentation; package READMEs under MIT, BSD or Apache-2.0); MDN and other share-alike sites are excluded | Main Search source |
| arXiv metadata | (title, first 320 characters of the abstract) | Metadata CC0 | Small share, research queries |
| CornStack | (docstring, code) | Apache-2.0 | Already in run 2 |

Excluded from training: Stack Exchange (CC-BY-SA, and it is SearchBench's main source), Wikipedia (CC-BY-SA), MS MARCO and
every dataset with a non-commercial clause, and `codefuse-ai/F2LLM-v2` (never ingested, `PLAN.md` revision 5).

### 3.3 Mix and prefixes

Run 3 trains three cells from the run 2 winner's recipe and compares them on FocusBench dev, dev-large, TrackBench dev and
SearchBench dev:

| Cell | Focus issue-to-symbol | Track | Search | CornStack | Prefixes |
| --- | ---: | ---: | ---: | ---: | --- |
| A (run 2 recipe, control) | 100% of the run 2 share | 0 | 0 | run 2 share | none |
| B | 70% | 20% | 0 | 10% | `query: ` and `passage: ` style, per task |
| C | 60% | 20% | 10% | 10% | per task |

A fourth cell repeats the better of B and C without prefixes, to measure whether prefixes are needed.

### 3.4 Decontamination

The run 2 index (`build_data.build_decontam_index`: SHA-256 exact plus MinHash, sources 1 to 4) gains:

- source 5: TrackBench queries (all sets, dev and test) and the card texts of the 16 TrackBench repositories;
- source 6: SearchBench queries and every snippet of every frozen pool;

and the same rule as run 2 applies: a training pair is dropped if its query or positive matches any source; a negative
is removed if it matches. Repository-level exclusion is added: no training card, issue or page may come from a TrackBench
repository, its forks, or a SearchBench `issue` repository. Counts are reported per source, as in `data/issues/ISSUES.md`.
