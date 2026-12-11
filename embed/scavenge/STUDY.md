# Study: one Webtile Scavenge model for Focus, Track and Search?

Status: feasibility report, 2026-12-11. Joxo task 4e4ff222. No training was run for this study. Run 2
(`run2-20261210-full`, launched 2026-12-10 20:09 UTC on nobara pc) has no results in this repository yet, so every
statement about the trained model uses run 1 numbers (`RESULTS-run1.md`) and is marked as pending run 2.

Evidence labels: **[M]** measured on this Mac on 2026-12-11 (files under `results/`, method in `CONTRACT.md` section 4
and `BENCHES.md` sections 1.7 and 2.7); **[R]** measured earlier in this repository (file named); **[A]** arithmetic from
model configs; **[D]** design inference, not a measured fact.

> **Note added 2026-12-11 (owner: `embed/PLAN-RUN3.md` is the source of truth).** The "run 3" in this file is a
> multi-task run for Focus, Track and Search. It is **not** the run 3 of `embed/PLAN-RUN3.md`, which trains one model
> (embeddinggemma-2 base, 271M) on FocusBench-domain and MTEB(Code) data only, with no Track or Search training data and
> no TrackBench or SearchBench gate. Where this file conflicts with that plan, the plan wins: the 65M parameter limit is
> replaced by "comfortably under 0.3B", the Raspberry Pi 5 bar is deferred, and the 48M starting model is replaced by the
> run 3 model (`CONTRACT.md` section 0). The benchmark designs and the Track and Search findings here remain valid for a
> later multi-task run.

## 1. Answer

**Not yet one model for all three, and no multi-task training now.** The evidence supports a staged path:

1. **Focus first.** The run 2 model (if it passes the owner's ship bar, decision D1) is Webtile Scavenge's first release.
   Nothing here argues for changing run 2.
2. **Track is the strongest second consumer, zero-shot first.** Track's issue-style queries are the same distribution
   run 2 trains on, and Track's own tiers leave a large lexical gap: in the pilot, issue titles find the right card
   first 26% of the time against 51% for PR titles of the same fixes [M]. The run 2 model should be tried as an opt-in
   gap-filling Tier 3b with a calibrated silence threshold before any Track-specific training (section 4).
3. **Search needs its benchmark and a working web lane before any choice.** Its candidates are documentation prose and
   snippets, unlike Focus and Track, and a cross-encoder costs about the same as a bi-encoder on its stored-nothing pools
   (section 2.1). The pilot could not label anything: DuckDuckGo blocked every query from this Mac, and no pool held the
   exact page an accepted answer linked [M]. SearchBench decides between the Scavenge bi-encoder and a 32M cross-encoder.
4. **Multi-task run 3 only by the gates of section 7.** It needs run 2's results, both benchmarks, measured headroom,
   a zero-shot shortfall, and a measured Raspberry Pi 5. None of these exist today.

**Runtime: settled.** One sidecar (`webtile-scavenge`) loads the model once; the products stay cgo-free and keep their
zero-inference defaults (owner decision, `CONTRACT.md` 3.1). On the M4 the pure-Go runtime is fast enough for both
products' limits (query p95 10.8 ms; reranking 60 results 589 to 1,145 ms p95 depending on model and shape padding) [M].
Apple's GPU could not be used: GoMLX's Metal backends reject the float64 index ops in both ONNX graphs (`CONTRACT.md`
4.5). The Go tokenizer splits code whitespace differently from the training tokenizer, which must be fixed before any
release (`CONTRACT.md` 4.3). The bar is a Raspberry Pi 5, which no one has measured.

## 2. What each product would ask of the model

| | Focus | Track | Search |
| --- | --- | --- | --- |
| Query | Natural-language question about the workspace | Issue-style symptom text, or failing command output (hook) | Coding or research web query |
| Items ranked | LSP symbols of the workspace (dev-large averages 4,373 per repository: 328,013 symbols over 75 repositories [R] `data/issues/stats.json`) | Pattern Cards of one repository (Track pilot: section 1.7 of `BENCHES.md`) | 20 to 50 fused web results per query, title plus snippet |
| Items stored between queries | Yes, symbol vectors in the index | Yes, card vectors, few | No. Search keeps no history on disk (spec section 2.2), so every candidate is encoded per query |
| Latency budget | Interactive tool call | A hook on every failing command; must never block (Track spec 5.3) | The web round trip already costs hundreds of milliseconds to seconds |
| Failure that hurts most | Missing the symbol | A wrong card injected into the agent's context (Track promises silence on a miss) | A worse order than RRF |
| Natural model shape | Bi-encoder | Bi-encoder | Pair model (cross-encoder) or bi-encoder; see 2.1 |

### 2.1 Bi-encoder or cross-encoder for Search

For Focus and Track the corpus is stored, so only the query is encoded at query time; a bi-encoder is the only shape that
fits. Search is different. It stores nothing, so a bi-encoder must encode the query and all N candidates on every call,
and a cross-encoder must encode N (query, candidate) pairs. With a query of about 16 tokens, candidates of about 100
tokens (80 title characters plus 320 snippet characters) and N = 50, that is 16 + 5,000 tokens against
50 × 116 = 5,800 tokens [A]: the cross-encoder costs about 15% more compute for the same pool.

At that near-equal cost, pair models were far better rankers in our own measurements. On FocusBench dev, reranking a
pool of 100, the cross-encoders scored 37.61 (mxbai-rerank-base-v2), 34.65 (gte-reranker-modernbert-base) and 34.28
(bge-reranker-v2-m3) NDCG@10, against 27.70 for the best bi-encoder, granite-small-r2 [R] `BUILD2.md` section 1. Those are
larger models on a different task, so this does not prove a 32M cross-encoder beats Scavenge on web snippets [D]; it is
why SearchBench includes `cross-encoder/ettin-reranker-32m-v1` as ranker 5 (`BENCHES.md` 2.4) and why the decision for
Search waits for that comparison.

## 3. Transfer and interference

**Focus and Track share their query distribution.** Run 2 trains on issue titles paired with the symbols changed by the
PR that closed the issue (`BUILD2.md` section 2). TrackBench's main query set is the same issue titles paired with the
Pattern Card mined from the same PR's fix commit (`BENCHES.md` 1.3). The cards carry the changed files and symbols plus
masked error text and a fix summary. Strong transfer from a Focus-trained model to Track is therefore likely [D], and the
first test is zero-shot: run the run 2 model on TrackBench dev before any Track data is trained.

**Search does not.** Web snippets are documentation prose, package descriptions, paper abstracts and forum titles. The
nearest training signal in run 2 is CornStack's docstring side. Run 1 showed what a distribution mismatch costs a small
student: distilled on CornStack docstring pairs, the 17M student scored 15.45 on FocusBench dev against its teachers' 21
to 26, while doing well on the task it was trained for (MTEB(Code, v1) 48.82) [R] `RESULTS-run1.md`. Adding Search data
to a 32M to 48M model risks the reverse: pulling capacity away from Focus [D]. Run 3's cell design (`BENCHES.md` 3.3)
measures exactly this, with a Focus-only control.

**Capacity.** The 48M candidate has a 28.3M-parameter transformer body; the 32M candidate 12.5M [A] (config arithmetic in
`RESULTS-run1.md` and `audit/REPORT.md`). Interference is more likely in the smaller body [D]. If run 3 goes ahead, it
starts from the 48M model.

**Task prefixes.** Prefixes let one model keep task-specific behaviour, at the price of a new major version for every
consumer (`CONTRACT.md` 1.1). Run 3 measures one cell with and one without prefixes (`BENCHES.md` 3.3); there is no
in-house evidence either way yet.

## 4. Track: an opt-in Tier 3b without losing silence

### 4.1 Where it plugs in

Track's lookup runs tiers 1 to 4 and then fusion, trust and an IDF-mass cut-off, returning `none` rather than noise
(Track spec 4.2). Tier 3b is a nearest-card search over stored card vectors. Two placements are scored (`BENCHES.md` 1.6):
as a gap filler that runs only when tiers 1 to 4 return nothing, and fused into Track's RRF. The gap filler is the
conservative choice: it cannot change any answer Track gives today.

### 4.2 Why a calibrated cut-off is needed, and how it is set

Cosine similarity between unrelated texts is far from zero for most embedding models, and its typical level differs per
model and per repository [D]. A nearest-card search without a floor would therefore always return a card, which turns
every unseen failure into a wrong injection. The floor `τ` is calibrated once per model version on TrackBench dev against
the `temporal` and `open` unseen sets (the largest recall at a Wilson 95% lower bound of 0.95 silence), stored in the
model manifest and never tuned per user (`CONTRACT.md` 2.2, `BENCHES.md` 1.6). A second rule is evaluated on dev as an
alternative: require the best card's cosine to exceed the query's mean cosine over the repository's cards by a fixed
number of standard deviations. It adapts to repositories with uniformly similar cards but needs enough cards to estimate
the spread; the dev results choose between the two.

### 4.3 Headroom measured in the pilot

The TrackBench pilot (`BENCHES.md` 1.7) [M] ran Track's own tiers on 61 issue-linked cards in three held-out
repositories:

- From the issue title, Track ranks the right card first 26% of the time (16 of 61); from the PR title of the same
  fix, 51% (31 of 61). The difference is the lexical gap a semantic tier targets.
- Track returned `none` for 98% of queries from other repositories, but for only 76% of open-issue titles. Part of
  that 24% is plausibly useful (open reports about code an earlier fix touched), so it is not all false alarms; it does
  mean the deterministic cut-off is not silent on issue-style text today, and Tier 3b's threshold must be calibrated
  against the same unseen sets rather than assumed to inherit silence.
- Git-mined cards carry no error text at all (`error_pattern` empty in 655 of 655 cards). A Tier 3b that matches error
  output to cards must bridge error text to fix descriptions, which is harder than issue-title matching and is reported
  separately.

The pilot is too small to estimate what Tier 3b would gain; it shows there is room to gain and sizes the benchmark
(about 24 repositories).

### 4.4 Duplicate cards at record time

When `record` saves a card, the cosine to existing cards of the repository can flag a likely duplicate. Track's
deterministic deduplication by `patch_id` and `fp_app` stays primary. The semantic check only adds an advisory
"possible duplicate of `pat_…`" to the `record` response, with a threshold `τ_dup` calibrated on TrackBench dev pairs
that share a `patch_id` against pairs that do not. It never merges or supersedes on its own, which keeps Track's rule of
no silent contradictions.

## 5. Search: cost of the reranker seam

Measured on the Apple M4 with the pure-Go runtime and the `simd` build [M] (`CONTRACT.md` 4.2): encoding one query plus
60 candidates of at most 400 characters took 863 ms (p50) with the 48M model and 571 ms with the 32M body. That is about
14 ms and 9.5 ms per candidate; the cost is linear in the pool size, so a pool of 20 costs about 290 ms and 190 ms [A].
In the Search pilot the median candidate text was 213 characters, about half the workload's cap, so real pools would
cost less [M] (`BENCHES.md` 2.7).

A cross-encoder of the same body encodes N pairs of query plus candidate instead of one query plus N candidates. With
the token counts of section 2.1, that is about 15% more work [A], so the 32M cross-encoder would land near 650 ms for 60
candidates on this machine. Not measured as a pair model.

Against Search's own costs: the Search pilot's queries took 800 ms of wall time at the median (640 ms minimum, 1,334 ms
at p90, 2,296 ms maximum; standalone mode, so this includes process start), mostly network
(`results/pilot-search/search-runs.jsonl`). Reranking a full pool roughly doubles that on the M4; on a
Raspberry Pi 5 it is unmeasured and likely several times slower [D]. A pool cap (for example the top 20 by RRF) keeps
the cost bounded wherever the hardware is slow.

## 6. Shared weights across standalone binaries

`CONTRACT.md` section 3 fixes this: one sidecar runtime (`webtile-scavenge`) loads the model once per user, the products
call it through a standard-library client, the weights live once under the shared models root, and every product keeps
its zero-inference default. The resident memory saved by loading one copy instead of one per product is the
per-process figure in `CONTRACT.md` section 4.

## 7. Go/no-go for a multi-task run 3

Run 3 is training. It is worth its GPU time only if a single Focus-trained model is not already enough. The criteria are
ordered; the first one that fails stops the sequence.

**G1. Run 2 passes the Focus ship bar.** The run 2 model meets owner decision D1 on FocusBench dev (beats every
full-corpus model alone and with BM25; `PLAN.md` revision 9). If it does not, Focus comes first and run 3 is postponed.

**G2. The benchmarks exist.** TrackBench dev has at least 300 `issue` queries with positives and SearchBench dev at
least 200 answerable queries, both decontaminated (`BENCHES.md`).

**G3. The deterministic baseline leaves headroom.** On TrackBench dev, tiers 1 to 4 reach Recall@1 below 0.6 on the
`issue` set; on SearchBench dev, the deterministic RRF's NDCG@10 is at least 5 points below the reference cross-encoder.
A product whose baseline is already within these margins is dropped from run 3.

**G4. Zero-shot falls short.** Run the run 2 model without further training on TrackBench dev and SearchBench dev. A
product for which it already meets its pass mark (`BENCHES.md` 1.6 for Track; NDCG@10 delta over RRF with a CI above zero
and within 2 points of the reference cross-encoder for Search) gets the run 2 weights plus a calibrated threshold, and no
multi-task training.

**G5. The cost fits the hardware.** Measured with the pure-Go runtime of `CONTRACT.md`: Track query encoding p95 within
50 ms and Search reranking of its candidate count within 1 s, on a Raspberry Pi 5 (the slowest target, owner decision of
2026-12-11). No Pi has been measured yet, so G5 cannot pass until one is; the Apple M4 numbers in `CONTRACT.md` section
4 are an upper bound, not a substitute. A product that fails G5 at every candidate size is dropped.

**Go** if G1 to G3 hold and G4 fails for at least one product that passes G5. Train the cells of `BENCHES.md` 3.3 for
that product only.

**Accept a run 3 model** (as a new major version) only if all hold, each read on dev first and on test once:

1. No Focus regression. On FocusBench dev-large (9,119 queries), the paired difference to the run 2 winner has a point
   estimate of at least 0 and a 95% CI lower bound of at least -0.5 points, alone and with BM25. On FocusBench dev the
   point estimate is at least 0.
2. No MTEB(Code, v1) regression. The 12-task mean is at least the run 2 winner's, and no single task drops by more than
   2 points.
3. Track: the `BENCHES.md` 1.6 pass mark on TrackBench test.
4. Search: NDCG@10 over RRF with a CI above zero on SearchBench test, and within 2 points of the reference cross-encoder.
   If only this fails, Search uses the reference cross-encoder through the sidecar's reserved `/v1/rerank` instead, and
   the multi-task model ships for Focus and Track.
5. At most 65M parameters, and int8 parity of at least 0.99 cosine (`CONTRACT.md` 1.1).

## 8. Not known yet

- Every run 2 number. The criteria above are written so that they can be applied the day run 2's `SUMMARY2.md` exists.
- Any Raspberry Pi measurement. No Pi was available to this study or to run 1 (`PLAN.md` revision 7).
- x86_64 timings of the pure-Go runtime. Only this Mac (arm64) was measured.
- TrackBench and SearchBench beyond the pilots: the pilot repositories and queries are a sizing sample, not a benchmark.
