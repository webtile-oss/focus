"""Tiny randomly initialised EmbeddingGemma 2 model and word-level tokenizer for tests and CPU
smoke runs. Nothing is downloaded; the architecture class is the real one from transformers."""

from __future__ import annotations

from pathlib import Path

SPECIAL_TOKENS = [
    "<pad>",
    "<eos>",
    "<bos>",
    "<unk>",
]  # ids 0..3 match the Gemma pad/eos/bos ids
SPECIAL_TOKEN_ROLES = dict(
    zip(
        ("pad_token", "eos_token", "bos_token", "unk_token"),
        SPECIAL_TOKENS,
        strict=True,
    )
)
WORDS = [
    "parse", "flag", "error", "return", "func", "struct", "client", "server", "request", "response",
    "cache", "token", "config", "load", "save", "file", "path", "read", "write", "close",
    "open", "list", "map", "key", "value", "test", "retry", "timeout", "query", "index",
    "search", "vector", "model", "train", "batch", "loss", "graph", "node", "edge", "route",
    "handler", "context", "cancel", "stream", "buffer", "lock", "mutex", "channel", "queue", "worker",
    "task:", "code", "retrieval", "|", "query:", "title:", "none", "text:",
]  # fmt: skip
TINY_EMBEDDING_DIM = 48
TINY_MRL_DIMS = [48, 32, 16, 8]


def build_tokenizer() -> object:
    from tokenizers import Tokenizer, models, pre_tokenizers
    from transformers import PreTrainedTokenizerFast

    vocab = {tok: i for i, tok in enumerate(SPECIAL_TOKENS + WORDS)}
    tk = Tokenizer(models.WordLevel(vocab, SPECIAL_TOKENS[3]))
    tk.pre_tokenizer = pre_tokenizers.WhitespaceSplit()
    return PreTrainedTokenizerFast(tokenizer_object=tk, **SPECIAL_TOKEN_ROLES)


def build_config(vocab_size: int) -> object:
    from transformers.models.embedding_gemma2.configuration_embedding_gemma2 import (
        EmbeddingGemma2Config,
        EmbeddingGemma2TextConfig,
    )

    text = EmbeddingGemma2TextConfig(
        vocab_size=vocab_size,
        hidden_size=32,
        intermediate_size=64,
        num_hidden_layers=6,
        num_attention_heads=2,
        num_key_value_heads=1,
        head_dim=16,
        global_head_dim=16,
        hidden_size_per_layer_input=16,
        embedding_dim=TINY_EMBEDDING_DIM,
        sliding_window=4,
        max_position_embeddings=512,
    )
    return EmbeddingGemma2Config(
        text_config=text.to_dict(), vision_config=None, audio_config=None
    )


def write_tiny_model(out_dir: Path, seed: int = 0) -> Path:
    """Save a tiny random model and tokenizer in Hub layout (config.json, model.safetensors,
    tokenizer files) so the trainer loads it exactly like the real snapshot."""
    import torch
    from transformers import AutoModel

    out_dir.mkdir(parents=True, exist_ok=True)
    tok = build_tokenizer()
    torch.manual_seed(seed)
    model = AutoModel.from_config(build_config(len(SPECIAL_TOKENS) + len(WORDS)))
    model.save_pretrained(str(out_dir))
    tok.save_pretrained(str(out_dir))  # type: ignore[attr-defined]
    return out_dir
