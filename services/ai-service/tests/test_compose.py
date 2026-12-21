"""The tracing settings of ai-worker in compose.yaml (LGW-76).

ai-worker writes the shared OpenTelemetry settings out instead of merging the anchor
(deploy/k8s/llm-gateway.test.rb parses its lines alone), so nothing else keeps them equal.
"""

from pathlib import Path
from typing import Any

import pytest
import yaml

COMPOSE = Path(__file__).resolve().parents[3] / "compose.yaml"


def otel_environment(service: str) -> dict[str, Any]:
    environment = yaml.safe_load(COMPOSE.read_text())["services"][service]["environment"]
    return {name: value for name, value in environment.items() if name.startswith("OTEL_")}


@pytest.mark.parametrize("service", ["ai-service", "ai-worker"])
def test_a_service_names_itself_in_its_traces(service: str) -> None:
    assert otel_environment(service)["OTEL_SERVICE_NAME"] == service


def test_the_worker_has_the_tracing_settings_of_ai_service() -> None:
    api, worker = otel_environment("ai-service"), otel_environment("ai-worker")
    del api["OTEL_SERVICE_NAME"], worker["OTEL_SERVICE_NAME"]

    # Not empty, so two services without any setting do not pass.
    assert "OTEL_EXPORTER_OTLP_ENDPOINT" in worker
    assert worker == api
