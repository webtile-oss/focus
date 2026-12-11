"""BM25 baseline at mteb/baseline-bm25s revision 0_1_10, for the Gate G1 harness check.

Copied from the mteb 2.10.8 wheel (sha256 ec7f5dfe8534e3bf68b5a9a0388761e48cc5dd373ea085b0e9f05ab8f8688b83,
file mteb/models/model_implementations/bm25.py). mteb 2.10.8 declares this baseline at revision 0_1_10,
the revision behind the published MTEB(Code, v1) BM25 numbers. mteb 2.28.2 only ships revision 0_5_0,
which picks stopwords and stemmer per subset and uses a different token pattern, so its code-task scores differ.

Changes from the original: the query texts are read directly instead of through mteb's private
dataloader helper, which mteb 2.28.2 no longer exports. The original is licensed under mteb's Apache-2.0 license.
"""

from __future__ import annotations

import logging
from typing import Any

from mteb.models.model_meta import ModelMeta

logger = logging.getLogger(__name__)

REVISION = "0_1_10"
MODEL_NAME = "mteb/baseline-bm25s"


def bm25_loader(model_name: str, **kwargs: Any) -> Any:
    return BM25Search(**kwargs)


class BM25Search:
    """BM25 search with the 0_1_10 defaults: English stopwords and the English Snowball stemmer."""

    def __init__(
        self,
        previous_results: str | None = None,
        stopwords: str = "en",
        stemmer_language: str | None = "english",
        **kwargs: Any,
    ) -> None:
        import Stemmer  # noqa: PLC0415 (optional dependency, imported on use)

        self.model = None
        self.stopwords = stopwords
        self.stemmer: Any = Stemmer.Stemmer(stemmer_language) if stemmer_language else None
        self.corpus_idx_to_id: dict[int, str] = {}
        self.retriever: Any = None

    def index(
        self,
        corpus: Any,
        *,
        task_metadata: Any,
        hf_split: str,
        hf_subset: str,
        encode_kwargs: Any,
        num_proc: int | None = None,
        **kwargs: Any,
    ) -> None:
        import bm25s  # noqa: PLC0415 (optional dependency, imported on use)

        logger.info("Encoding Corpus...")
        corpus_texts = ["\n".join([doc.get("title", ""), doc["text"]]) for doc in corpus]
        encoded_corpus = self._encode(corpus_texts)
        logger.info(
            f"Indexing Corpus... {len(encoded_corpus.ids):,} documents, {len(encoded_corpus.vocab):,} vocab"
        )
        self.retriever = bm25s.BM25()
        self.retriever.index(encoded_corpus)
        self.corpus_idx_to_id = {i: row["id"] for i, row in enumerate(corpus)}

    def search(
        self,
        queries: Any,
        *,
        task_metadata: Any,
        hf_split: str,
        hf_subset: str,
        top_k: int,
        encode_kwargs: Any,
        top_ranked: Any = None,
        num_proc: int | None = None,
        **kwargs: Any,
    ) -> dict[str, dict[str, float]]:
        logger.info("Encoding Queries...")
        query_ids = [row["id"] for row in queries]
        query_texts = [row["text"] for row in queries]
        results: dict[str, dict[str, float]] = {qid: {} for qid in query_ids}
        query_token_strs = self._encode(query_texts)

        logger.info(f"Retrieving Results... {len(query_ids):,} queries")
        queries_results, queries_scores = self.retriever.retrieve(
            query_token_strs,
            k=min(top_k, len(self.corpus_idx_to_id)),
        )

        for qi, qid in enumerate(query_ids):
            query_documents = top_ranked[qid] if top_ranked and qid in top_ranked else None
            doc_id_to_score: dict[str, float] = {}
            for doc_idx, score in zip(queries_results[qi], queries_scores[qi], strict=True):
                doc_id = self.corpus_idx_to_id[doc_idx]
                if query_documents is not None and doc_id not in query_documents:
                    continue
                doc_id_to_score[doc_id] = float(score)
            results[qid] = doc_id_to_score
        return results

    def _encode(self, texts: list[str]) -> Any:
        import bm25s  # noqa: PLC0415 (optional dependency, imported on use)

        return bm25s.tokenize(texts, stopwords=self.stopwords, stemmer=self.stemmer)


def bm25_0110_meta() -> ModelMeta:
    """ModelMeta that loads the 0_1_10 baseline; pass it to mteb.evaluate()."""
    return ModelMeta(
        loader=bm25_loader,
        name=MODEL_NAME,
        model_type=["dense"],
        languages=["eng-Latn"],
        open_weights=True,
        revision=REVISION,
        release_date="2024-07-10",
        n_parameters=None,
        n_embedding_parameters=None,
        memory_usage_mb=None,
        embed_dim=None,
        license=None,
        max_tokens=None,
        reference="https://github.com/xhluca/bm25s",
        similarity_fn_name=None,
        framework=[],
        use_instructions=False,
        public_training_code="https://github.com/xhluca/bm25s",
        public_training_data=None,
        training_datasets=None,
        citation=None,
    )
