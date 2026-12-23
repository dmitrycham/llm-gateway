"""What Ollama says about its models, for the recordings: the gateway only knows their names."""

from typing import Final

from pydantic import BaseModel, ValidationError

MOCK_PROVIDER: Final = "mock"
OLLAMA_PROVIDER: Final = "ollama"


class OllamaError(Exception):
    """The digest of a model is not known. The message says why."""


class _Model(BaseModel):
    name: str
    digest: str


class OllamaTags(BaseModel):
    """The answer of Ollama's ``GET /api/tags``, without the fields that are not needed."""

    models: list[_Model]

    def digest(self, model: str) -> str:
        """Raises ``OllamaError`` for a model that Ollama does not have."""
        digests = {entry.name: entry.digest for entry in self.models}
        for name in (model, f"{model}:latest"):
            if name in digests:
                return digests[name]
        raise OllamaError(f"Ollama does not have the model {model}, so its digest is unknown")


def parse_tags(tags_json: str) -> OllamaTags:
    """Raises ``OllamaError`` for a text that is not the answer of ``/api/tags``."""
    try:
        return OllamaTags.model_validate_json(tags_json)
    except ValidationError:
        raise OllamaError("stdin is not the answer of Ollama's GET /api/tags") from None
