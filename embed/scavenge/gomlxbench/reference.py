"""onnxruntime reference embeddings for the 16 dump texts (8 queries, then the first 8 symbols).

Each text is encoded alone (batch of 1). Output 0 of the ONNX graph is mean-pooled over
positions where attention_mask == 1.
"""

import argparse
import json
import os

import numpy as np
import onnxruntime
import tokenizers
from tokenizers import Tokenizer


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--model-dir", required=True)
    parser.add_argument("--onnx", required=True)
    parser.add_argument("--workload", required=True)
    parser.add_argument("--out", required=True)
    args = parser.parse_args()

    with open(args.workload, encoding="utf-8") as f:
        workload = json.load(f)
    texts = list(workload["queries"]) + list(workload["symbols"][:8])

    try:
        tokenizer = Tokenizer.from_file(os.path.join(args.model_dir, "tokenizer.json"))
        onnx_path = os.path.join(args.model_dir, args.onnx)
        session = onnxruntime.InferenceSession(onnx_path, providers=["CPUExecutionProvider"])
        input_names = [i.name for i in session.get_inputs()]
        output_names = [o.name for o in session.get_outputs()]

        token_ids = []
        vectors = []
        for text in texts:
            encoding = tokenizer.encode(text, add_special_tokens=True)
            ids = np.array([encoding.ids], dtype=np.int64)
            mask = np.array([encoding.attention_mask], dtype=np.int64)
            feeds = {"input_ids": ids, "attention_mask": mask}
            if "token_type_ids" in input_names:
                feeds["token_type_ids"] = np.zeros_like(ids)
            hidden = session.run(None, {k: v for k, v in feeds.items() if k in input_names})[0]
            selected = hidden[0][mask[0] == 1]
            vectors.append(selected.mean(axis=0).tolist())
            token_ids.append(list(encoding.ids))

        result = {
            "texts": texts,
            "token_ids": token_ids,
            "token_counts": [len(ids) for ids in token_ids],
            "vectors": vectors,
            "input_names": input_names,
            "output_names": output_names,
            "versions": {
                "onnxruntime": onnxruntime.__version__,
                "tokenizers": tokenizers.__version__,
                "numpy": np.__version__,
            },
        }
    except Exception as exc:  # recorded in the output file, then the process exits non-zero
        with open(args.out, "w", encoding="utf-8") as f:
            json.dump({"texts": texts, "error": f"{type(exc).__name__}: {exc}"}, f, indent=2)
        raise

    with open(args.out, "w", encoding="utf-8") as f:
        json.dump(result, f)


if __name__ == "__main__":
    main()
