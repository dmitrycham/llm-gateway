"""Tests for the FastAPI schema export used by the drift check."""

import json
from pathlib import Path

import pytest

from ai_service.api.export_openapi import build_schema, main


def test_schema_is_openapi_31_with_health_paths() -> None:
    schema = build_schema()
    assert schema["openapi"].startswith("3.1")
    assert {"/internal/health/live", "/internal/health/ready"} <= set(schema["paths"])


def test_main_writes_file(tmp_path: Path) -> None:
    out = tmp_path / "schema.json"
    main(["export_openapi", str(out)])
    assert json.loads(out.read_text(encoding="utf-8")) == build_schema()


def test_main_prints_to_stdout(capsys: pytest.CaptureFixture[str]) -> None:
    main(["export_openapi"])
    assert json.loads(capsys.readouterr().out) == build_schema()


UPLOAD_PATH = "/internal/v1/workspaces/{workspace_id}/documents"


def test_schema_has_the_upload_operation_with_the_service_token() -> None:
    operation = build_schema()["paths"][UPLOAD_PATH]["post"]

    assert operation["operationId"] == "uploadDocument"
    assert operation["tags"] == ["documents"]
    assert operation["security"] == [{"serviceToken": []}]
    assert set(operation["requestBody"]["content"]) == {"multipart/form-data"}
    assert set(operation["responses"]) == {
        "202",
        "400",
        "401",
        "404",
        "413",
        "422",
        "429",
        "500",
        "503",
        "504",
    }
    parameters = {(p["in"], p["name"]): p for p in operation["parameters"]}
    assert ("path", "workspace_id") in parameters
    assert parameters[("header", "X-Request-ID")]["required"] is True
    assert parameters[("header", "X-Request-Deadline-Ms")]["required"] is True
    assert parameters[("header", "traceparent")].get("required", False) is False


def test_the_service_token_is_a_bearer_scheme_and_health_stays_open() -> None:
    schema = build_schema()

    assert schema["components"]["securitySchemes"]["serviceToken"]["scheme"] == "bearer"
    for path in ("/internal/health/live", "/internal/health/ready"):
        assert "security" not in schema["paths"][path]["get"]


def test_the_document_codes_are_in_a_schema_of_their_own() -> None:
    schemas = build_schema()["components"]["schemas"]

    document_codes = set(schemas["DocumentError"]["properties"]["code"]["enum"])
    shared_codes = set(schemas["Error"]["properties"]["code"]["enum"])
    assert document_codes == {
        "not_found",
        "file_too_large",
        "unsupported_file_type",
        "validation_failed",
        "too_many_jobs",
    }
    # A new code in the shared enum would break the clients of the other operations.
    assert not (document_codes - {"validation_failed"}) & shared_codes
