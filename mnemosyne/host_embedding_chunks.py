"""Split API documents within the active input limits and return one vector per note."""
from __future__ import annotations

from typing import List

from mnemosyne.core import embeddings


def _document_chunks(text: str, prefix: str, char_limit: int, byte_limit: int) -> List[str]:
    if not text:
        return [prefix]
    chars = char_limit - len(prefix)
    octets = byte_limit - len(prefix.encode("utf-8"))
    if (char_limit > 0 and chars < 1) or (byte_limit > 0 and octets < 1):
        raise embeddings.EmbeddingPolicyError("embedding limits leave no room after the document prefix")
    chunks = []
    start = 0
    while start < len(text):
        end = start + chars if char_limit > 0 else len(text)
        # A UTF-8 code point occupies at least one byte. Limiting the slice
        # before encoding avoids repeatedly copying the rest of a long note.
        if byte_limit > 0:
            end = min(end, start + octets)
        chunk = text[start:end]
        if byte_limit > 0:
            chunk = chunk.encode("utf-8")[:octets].decode("utf-8", "ignore")
        if not chunk:
            raise embeddings.EmbeddingPolicyError("embedding byte limit cannot fit the next document character")
        chunks.append(prefix + chunk)
        start += len(chunk)
    return chunks


def embed_api_documents(texts: List[str], prefix: str, caps: tuple) -> embeddings.np.ndarray:
    batches = [_document_chunks(text, prefix, *caps) for text in texts]
    for text, chunks in zip(texts, batches):
        if len(chunks) > 1:
            embeddings.logger.info(
                "embedding document split: model=%s bytes=%d chunks=%d",
                embeddings._DEFAULT_MODEL, len(text.encode("utf-8")), len(chunks),
            )
    inputs = [chunk for chunks in batches for chunk in chunks]
    # Bound the aggregate payload too. At the deployed 8191-byte cap, even
    # high-token-density inputs stay below the API's total request budget.
    vectors = []
    base_url = embeddings._effective_base_url()
    for start in range(0, len(inputs), 16):
        batch = inputs[start:start + 16]
        result = embeddings._embed_api(batch, base_url)
        vectors.extend(embeddings._ensure_api_vectors(result, base_url, len(batch)))

    # The API call can bind NumPy lazily after an earlier failed import.
    np = embeddings.np
    documents = []
    start = 0
    for chunks in batches:
        end = start + len(chunks)
        if len(chunks) == 1:
            documents.append(vectors[start])
        else:
            # Retain a single vector per note in both existing indexes.
            # Give every section a vote so a short final section is represented.
            parts = np.stack(vectors[start:end])
            norms = np.linalg.norm(parts, axis=1, keepdims=True)
            if not np.isfinite(norms).all() or (norms == 0).any():
                raise RuntimeError("embedding API returned an invalid document chunk norm")
            centroid = np.mean(parts / norms, axis=0)
            norm = np.linalg.norm(centroid)
            if not np.isfinite(norm) or norm == 0:
                raise RuntimeError("document chunk vectors did not produce a valid centroid")
            documents.append(centroid / norm)
        start = end
    return np.stack(documents).astype(np.float32, copy=False)
